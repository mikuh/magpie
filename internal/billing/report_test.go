package billing

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"
)

func TestAdminReports(t *testing.T) { adminReports(t, false) }

func TestPostgresAdminReports(t *testing.T) { adminReports(t, true) }

func adminReports(t *testing.T, postgres bool) {
	for _, test := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"Access", adminAccess},
		{"DatesAndFilters", reportFilters},
		{"PaginationAndExport", reportPages},
	} {
		t.Run(test.name, func(t *testing.T) {
			if postgres {
				postgresTest(t)
			}
			test.run(t)
		})
	}
}

func excludesSecrets(t *testing.T, value any, forbidden ...string) {
	t.Helper()
	b, err := json.Marshal(value)
	check(t, err)
	for _, text := range forbidden {
		if bytes.Contains(b, []byte(text)) {
			t.Fatalf("%T disclosed private data", value)
		}
	}
}

func adminAccess(t *testing.T) {
	org, key, apiKey := fixture(t)
	other, err := CreateOrg("another team", "1")
	check(t, err)
	token, err := RotateAdmin(org.ID)
	check(t, err)
	otherToken, err := RotateAdmin(other.ID)
	check(t, err)
	foreign, otherKey, err := AdminIssueKey(otherToken, "service")
	check(t, err)
	if foreign.OrgID != other.ID {
		t.Fatal("issued a key outside the administrator's organization")
	}
	check(t, Credit(other.ID, "50", "private-receipt", ""))
	view, err := AdminOverview(token)
	check(t, err)
	if view.Currency != "CNY" || view.Org.ID != org.ID || !view.Org.AdminEnabled || view.Org.Balance != "0" ||
		!slices.Equal(view.Keys, []Key{key}) {
		t.Fatal("the administrator saw the wrong organization, keys or balance")
	}
	excludesSecrets(t, view, token, otherToken, apiKey, otherKey, other.ID, foreign.ID, "private-receipt", "digest")
	excludesSecrets(t, overview(t), token, otherToken, apiKey, otherKey, "digest")
	if _, err = Authenticate(token); !errors.Is(err, ErrDenied) {
		t.Fatalf("admin token used as API key: %v", err)
	}
	if err = AdminSetKeyOff(token, foreign.ID, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-organization key change: %v", err)
	}
	if got, err := Authenticate(otherKey); err != nil || got != foreign {
		t.Fatalf("other organization's key changed: %v", err)
	}
	check(t, AdminSetKeyOff(token, key.ID, true))
	if _, err = Authenticate(apiKey); !errors.Is(err, ErrDenied) {
		t.Fatalf("disabled key still works: %v", err)
	}
	check(t, AdminSetKeyOff(token, key.ID, false))

	denied := func(secret string) {
		t.Helper()
		if _, err := AdminOverview(secret); !errors.Is(err, ErrDenied) {
			t.Fatalf("unauthorized overview: %v", err)
		}
		for _, export := range []bool{false, true} {
			if _, err := AdminReport(secret, Filter{}, export); !errors.Is(err, ErrDenied) {
				t.Fatalf("unauthorized report (export=%t): %v", export, err)
			}
		}
		if _, issued, err := AdminIssueKey(secret, "denied"); !errors.Is(err, ErrDenied) || issued != "" {
			t.Fatalf("unauthorized key creation: %v", err)
		}
		if err := AdminSetKeyOff(secret, key.ID, true); !errors.Is(err, ErrDenied) {
			t.Fatalf("unauthorized key change: %v", err)
		}
	}
	denied("")
	denied(apiKey)
	next, err := RotateAdmin(org.ID)
	check(t, err)
	denied(token)
	check(t, UpdateOrg(org.ID, org.Name, org.Factor, true))
	denied(next)
	check(t, UpdateOrg(org.ID, org.Name, org.Factor, false))
	if _, err := AdminOverview(next); err != nil {
		t.Fatalf("re-enabled organization cannot sign in: %v", err)
	}
	check(t, RevokeAdmin(org.ID))
	denied(next)
	if got, err := Authenticate(apiKey); err != nil || got != key {
		t.Fatalf("revoking portal access changed a metered key: %v", err)
	}
	if got, err := AdminOverview(otherToken); err != nil || got.Org.ID != other.ID || got.Org.Balance != "50" {
		t.Fatalf("another organization lost access: %v", err)
	}
}

func reportFilters(t *testing.T) {
	org, a, _ := fixture(t)
	token, err := RotateAdmin(org.ID)
	check(t, err)
	b, _, err := AdminIssueKey(token, "operator")
	check(t, err)
	check(t, Credit(org.ID, "2.5", "receipt-private", "deposit"))
	credit := overview(t).Entries[0].ID
	other, err := CreateOrg("other", "1")
	check(t, err)
	foreign, _, err := IssueKey(other.ID, "service")
	check(t, err)
	check(t, Credit(other.ID, "100", "other-payment", ""))
	charge := func(k Key, input, output int64) string {
		t.Helper()
		id, err := Reserve(k.ID, "acme/chat", input, output)
		check(t, err)
		check(t, Settle(id, input, output))
		return id
	}
	before, first := charge(a, 3, 2), charge(a, 10, 5)
	last, after := charge(b, 40, 7), charge(a, 4, 3)
	outside := charge(foreign, 80, 100)
	pending, err := Reserve(a.ID, "acme/chat", 20, 30)
	check(t, err)
	released, err := Reserve(a.ID, "acme/chat", 90, 60)
	check(t, err)
	check(t, Release(released))
	check(t, AdminSetKeyOff(token, b.ID, true))

	// Midnight on Shanghai's leap day is 16:00 UTC the previous day.
	// Set UTC timestamps independently of the report's time zone.
	start := time.Date(2024, 2, 28, 16, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	check(t, transact(write, func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE ledger SET at=$1", start.Add(time.Hour).UnixMicro()); err != nil {
			return err
		}
		for id, at := range map[string]time.Time{
			before: start.Add(-time.Microsecond), first: start, last: end.Add(-time.Microsecond), after: end,
		} {
			if err := updateOne(tx, "UPDATE ledger SET at=$1 WHERE id=$2", at.UnixMicro(), id); err != nil {
				return err
			}
		}
		return nil
	}))
	const date = "2024-02-29"
	day := Filter{From: date, To: date}
	want := Totals{Calls: 2, Input: 50, Output: 12, Spent: "0.000062", Credited: "2.5"}
	report, err := AdminReport(token, day, false)
	check(t, err)
	if report.Currency != "CNY" || report.More || report.Totals != want || len(report.Entries) != 3 {
		t.Fatalf("leap day totals = %+v, entries = %d", report.Totals, len(report.Entries))
	}
	latest, deposit, earliest := report.Entries[0], report.Entries[1], report.Entries[2]
	if latest.ID != last || latest.KeyName != b.Name || latest.Masked != b.Masked || latest.Amount != "0.000047" ||
		deposit.ID != credit || deposit.Note != "deposit" || deposit.RequestID != "" || deposit.Masked != "" ||
		earliest.ID != first || earliest.KeyName != a.Name || earliest.Masked != a.Masked || earliest.Amount != "0.000015" {
		t.Fatal("wrong order, key labels, amounts or credit receipt exposure")
	}
	exported, err := AdminReport(token, day, true)
	check(t, err)
	if exported.Currency != "CNY" || !slices.Equal(exported.Entries, report.Entries) {
		t.Fatal("date-filtered export differs from posted transactions")
	}
	excludesSecrets(t, exported, "receipt-private", "requestID", other.ID, foreign.ID, outside)
	for _, tc := range []struct {
		filter Filter
		want   Totals
	}{
		{Filter{Kind: "charge", KeyID: a.ID, From: date, To: date}, Totals{Calls: 1, Input: 10, Output: 5, Spent: "0.000015", Credited: "0"}},
		{Filter{Kind: "credit"}, Totals{Spent: "0", Credited: "2.5"}},
		{Filter{KeyID: a.ID, From: date}, Totals{Calls: 2, Input: 14, Output: 8, Spent: "0.000022", Credited: "0"}},
		{Filter{KeyID: a.ID, To: date}, Totals{Calls: 2, Input: 13, Output: 7, Spent: "0.00002", Credited: "0"}},
		{Filter{KeyID: foreign.ID}, Totals{Spent: "0", Credited: "0"}},
	} {
		got, err := AdminReport(token, tc.filter, false)
		check(t, err)
		if got.Totals != tc.want || got.Entries == nil || tc.filter.KeyID == foreign.ID && len(got.Entries) != 0 {
			t.Fatalf("filter %+v: totals %+v, entries %d", tc.filter, got.Totals, len(got.Entries))
		}
	}
	for _, bad := range []Filter{
		{Kind: "hold"}, {Kind: "credit", KeyID: a.ID}, {From: "2023-02-29"}, {To: "2024-2-29"}, {From: "2024-03-01", To: date},
	} {
		if _, err := AdminReport(token, bad, false); !errors.Is(err, ErrInvalid) {
			t.Errorf("bad filter %+v: %v", bad, err)
		}
	}
	for _, cursor := range []string{outside, pending, released, before, after, "missing"} {
		if _, err := AdminReport(token, Filter{From: date, To: date, BeforeID: cursor}, false); !errors.Is(err, ErrNotFound) {
			t.Errorf("accepted a cursor outside this report: %v", err)
		}
	}
}

func reportPages(t *testing.T) {
	org, _, _ := fixture(t)
	token, err := RotateAdmin(org.ID)
	check(t, err)
	// Give 101 credits the exact same timestamp. Another day's credits
	// take an unfiltered export one row over the limit. Use one insert
	// to avoid 50,001 individual durable commits in each database.
	check(t, transact(write, func(tx *sql.Tx) error {
		_, err := tx.Exec(`WITH RECURSIVE batch(n) AS (
				VALUES (1) UNION ALL SELECT n+1 FROM batch WHERE n<50001
			) INSERT INTO ledger(id,at,org_id,kind,amount,request_id)
			SELECT 'row-'||CAST(n AS TEXT),CASE WHEN n<=101 THEN 0 ELSE 86400000000 END,
				$1,'credit',1,'receipt-'||CAST(n AS TEXT) FROM batch ORDER BY n`, org.ID)
		if err != nil {
			return err
		}
		return updateOne(tx, "UPDATE orgs SET credited=50001 WHERE id=$1", org.ID)
	}))
	filter := Filter{Kind: "credit", From: "1970-01-01", To: "1970-01-01"}
	first, err := AdminReport(token, filter, false)
	check(t, err)
	if !first.More || len(first.Entries) != 100 || first.Totals != (Totals{Spent: "0", Credited: "0.000101"}) {
		t.Fatalf("first page: %d entries, totals %+v", len(first.Entries), first.Totals)
	}
	next := filter
	next.BeforeID = first.Entries[99].ID
	second, err := AdminReport(token, next, false)
	check(t, err)
	if second.More || len(second.Entries) != 1 || second.Totals != first.Totals {
		t.Fatalf("cursor changed totals or lost entries: %d, %+v", len(second.Entries), second.Totals)
	}
	all, err := AdminReport(token, filter, true)
	check(t, err)
	if all.More || !slices.Equal(all.Entries, slices.Concat(first.Entries, second.Entries)) {
		t.Fatal("export did not cover all matching pages in order")
	}
	for i, e := range all.Entries {
		if e.ID != "row-"+strconv.Itoa(101-i) || e.RequestID != "" || e.Amount != "0.000001" {
			t.Fatalf("incorrect or unredacted row at position %d", i)
		}
	}
	if _, err := AdminReport(token, next, true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("export accepted a pagination cursor: %v", err)
	}
	if partial, err := AdminReport(token, Filter{}, true); !errors.Is(err, ErrExportSize) || len(partial.Entries) != 0 {
		t.Fatalf("oversized export returned %d rows, error %v", len(partial.Entries), err)
	}
}
