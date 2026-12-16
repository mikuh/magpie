package billing

import (
	"database/sql"
	"encoding/json"
	"math"
	"slices"
	"testing"
	"time"
)

func TestChargeTrendShape(t *testing.T) {
	home(t)
	checkFields := func(report Report, want string) {
		t.Helper()
		body, err := json.Marshal(report)
		check(t, err)
		var fields map[string]json.RawMessage
		check(t, json.Unmarshal(body, &fields))
		for _, field := range []string{"daily", "monthly"} {
			if got := string(fields[field]); got != want {
				t.Fatalf("report.%s = %q, want %q", field, got, want)
			}
		}
	}
	// A new installation has no database. An empty chart is still an array.
	charge := Filter{Kind: "charge"}
	empty, err := PlatformReport("", charge, false)
	check(t, err)
	checkFields(empty, "[]")
	org, _, _ := fixture(t)
	admin, err := RotateAdmin(org.ID)
	check(t, err)
	check(t, Credit(org.ID, "1", "fund", ""))
	for _, tc := range []struct {
		filter Filter
		export bool
		want   string
	}{
		{charge, false, "[]"},
		{charge, true, ""},
		{Filter{Kind: "credit"}, false, ""},
		{Filter{}, false, ""},
	} {
		got, err := AdminReport(admin, tc.filter, tc.export)
		check(t, err)
		checkFields(got, tc.want)
		if tc.filter.Kind != "" {
			got, err = PlatformReport("", tc.filter, tc.export)
			check(t, err)
			checkFields(got, tc.want)
		}
	}
}

// Seed tied postings on the first day and isolated rows around local
// midnight. Reading only the 100 most recent entries cannot recover the
// full first day. No product prices are required for historical charges.
func trendFixture(t *testing.T) (string, Key, Key) {
	t.Helper()
	org, a, _ := fixture(t)
	b, _, err := IssueKey(org.ID, "second")
	check(t, err)
	admin, err := RotateAdmin(org.ID)
	check(t, err)
	other, err := CreateOrg("other", "1")
	check(t, err)
	foreign, _, err := IssueKey(other.ID, "private")
	check(t, err)
	// 2026-12-01 00:00:00 in Beijing.
	midnight := time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)
	first := midnight.Add(-72 * time.Hour)
	end := midnight.Add(48 * time.Hour)
	check(t, transact(write, func(tx *sql.Tx) error {
		_, err := tx.Exec(`WITH RECURSIVE batch(n) AS (
			VALUES (1) UNION ALL SELECT n+1 FROM batch WHERE n<101
		) INSERT INTO ledger(id,at,org_id,key_id,kind,amount,input,output)
		SELECT 'batch-'||CAST(n AS TEXT),$1,$2,$3,'charge',1,2,1 FROM batch`, first.UnixMicro(), org.ID, a.ID)
		if err != nil {
			return err
		}
		for _, row := range []struct {
			id                    string
			at                    time.Time
			key                   Key
			amount, input, output int64
		}{
			{"before", first.Add(-time.Microsecond), a, 99, 10, 10},
			{"free", midnight.Add(-time.Microsecond), a, 0, 3, 2},
			{"boundary", midnight, a, 1_000_001, 5, 4},
			{"last", end.Add(-time.Microsecond), b, 2, 7, 1},
			{"after", end, b, 99, 11, 11},
			{"foreign", midnight, foreign, 5_000_000, 100, 200},
		} {
			if _, err := tx.Exec(`INSERT INTO ledger(id,at,org_id,key_id,kind,amount,input,output)
				VALUES ($1,$2,$3,$4,'charge',$5,$6,$7)`, row.id, row.at.UnixMicro(), row.key.OrgID, row.key.ID, row.amount, row.input, row.output); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`INSERT INTO ledger(id,at,org_id,key_id,kind,amount)
			VALUES ('reserved',$1,$2,$3,'hold',99),('cancelled',$1,$2,$3,'released',99),('deposit',$1,$2,NULL,'credit',99)`,
			midnight.UnixMicro(), org.ID, a.ID)
		return err
	}))
	return admin, a, foreign
}

func TestChargeTrends(t *testing.T) {
	admin, a, foreign := trendFixture(t)
	f := Filter{Kind: "charge", From: "2026-11-28", To: "2026-12-02"}
	daily := []TrendPoint{
		{Date: "2026-11-28", Spent: "0.000101", Calls: 101, Input: 202, Output: 101},
		{Date: "2026-11-30", Spent: "0", Calls: 1, Input: 3, Output: 2},
		{Date: "2026-12-01", Spent: "1.000001", Calls: 1, Input: 5, Output: 4},
		{Date: "2026-12-02", Spent: "0.000002", Calls: 1, Input: 7, Output: 1},
	}
	monthly := []TrendPoint{
		{Date: "2026-11", Spent: "0.000101", Calls: 102, Input: 205, Output: 103},
		{Date: "2026-12", Spent: "1.000003", Calls: 2, Input: 12, Output: 5},
	}
	want := Totals{Count: 104, Calls: 104, Spent: "1.000104", Credited: "0", Input: 217, Output: 108}
	for _, query := range []func(Filter) (Report, error){
		func(f Filter) (Report, error) { return AdminReport(admin, f, false) },
		func(f Filter) (Report, error) { return PlatformReport(a.OrgID, f, false) },
	} {
		page := f
		for _, size := range []int{100, 4} {
			got, err := query(page)
			check(t, err)
			if len(got.Entries) != size || got.More != (size == 100) || got.Totals != want ||
				!slices.Equal(got.Daily, daily) || !slices.Equal(got.Monthly, monthly) {
				t.Fatalf("page %d, entries %d, totals %+v, daily %+v, monthly %+v", size, len(got.Entries), got.Totals, got.Daily, got.Monthly)
			}
			page.BeforeID = got.Entries[size-1].ID
		}
		key := f
		key.KeyID = a.ID
		got, err := query(key)
		check(t, err)
		if !slices.Equal(got.Daily, daily[:3]) || len(got.Monthly) != 2 ||
			got.Monthly[1] != (TrendPoint{Date: "2026-12", Spent: "1.000001", Calls: 1, Input: 5, Output: 4}) ||
			got.Totals.Spent != "1.000102" || got.Totals.Calls != 103 {
			t.Fatal("key selection changed the wrong buckets")
		}
		key.KeyID = foreign.ID
		got, err = query(key)
		check(t, err)
		if got.Daily == nil || len(got.Daily) != 0 || got.Monthly == nil || len(got.Monthly) != 0 || got.Totals.Calls != 0 {
			t.Fatal("tenant report included another organization's key")
		}
	}
	all, err := PlatformReport("", f, false)
	check(t, err)
	if len(all.Daily) != 4 || len(all.Monthly) != 2 ||
		all.Daily[2] != (TrendPoint{Date: "2026-12-01", Spent: "6.000001", Calls: 2, Input: 105, Output: 204}) ||
		all.Monthly[1] != (TrendPoint{Date: "2026-12", Spent: "6.000003", Calls: 3, Input: 112, Output: 205}) ||
		all.Totals != (Totals{Count: 105, Calls: 105, Input: 317, Output: 308, Spent: "6.000104", Credited: "0"}) {
		t.Fatal("platform totals or trends omitted a matching organization")
	}
}

func TestPostgresChargeTrends(t *testing.T) {
	postgresTest(t)
	TestChargeTrends(t)
}

func TestChargeTrendOverflow(t *testing.T) {
	org, a, _ := fixture(t)
	check(t, transact(write, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO ledger(id,at,org_id,key_id,kind,amount,input,output)
			VALUES ('one',-28800000001,$1,$2,'charge',$3,1,2),('two',-28800000000,$1,$2,'charge',1,3,4)`, org.ID, a.ID, int64(math.MaxInt64))
		return err
	}))
	// A single microsecond straddles local midnight at the Unix epoch.
	// Each day's amount fits in an int64, but their total does not.
	first, err := PlatformReport("", Filter{Kind: "charge", To: "1969-12-31"}, false)
	check(t, err)
	if len(first.Daily) != 1 || first.Daily[0].Date != "1969-12-31" || first.Daily[0].Spent != "9223372036854.775807" {
		t.Fatal("changed the date or lost precision in the largest supported daily amount")
	}
	got, err := PlatformReport("", Filter{Kind: "charge"}, false)
	if err == nil || len(got.Daily)+len(got.Monthly)+len(got.Entries) != 0 {
		t.Fatal("overflowing trend returned a partial report")
	}
}
