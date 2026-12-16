package billing

import (
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"errors"
	"strings"
	"testing"
)

func TestArchivedUsage(t *testing.T) {
	o, _, _ := fixture(t)
	admin, err := RotateAdmin(o.ID)
	check(t, err)
	const id = "archive_history"
	secret := Prefix + strings.Repeat("a", 64)
	digest := sha256.Sum256([]byte(secret))
	check(t, transact(write, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO keys(id,org_id,name,masked,digest,off,calls,spent,input,output)
			VALUES ($1,$2,'history',$3,$4,true,1,17,12,4)`, id, o.ID, Prefix+"history", digest[:])
		if err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE orgs SET spent=17 WHERE id=$1", o.ID); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO ledger(id,at,org_id,key_id,kind,amount,model,input,output,cached_tokens,reasoning_tokens)
			VALUES ('old',10,$1,$2,'charge',17,'acme/chat',12,4,8,1)`, o.ID, id)
		return err
	}))
	view, err := AdminOverview(admin)
	check(t, err)
	if view.Org.Debt != "0.000017" || view.Org.Balance != "0" {
		t.Fatalf("unexpected debt: %+v", view.Org)
	}
	var found bool
	for _, k := range view.Keys {
		if k.ID == id {
			found = k.Archived && !k.Copyable && k.Off
		}
	}
	if !found {
		t.Fatal("missing read-only history")
	}
	for _, err := range []error{SetKeyOff(id, false), AdminSetKeyOff(admin, id, false)} {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("enabled archive: %v", err)
		}
	}
	_, err = RevealKey(id)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("revealed archive: %v", err)
	}
	_, err = AdminRevealKey(admin, id)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("revealed organization archive: %v", err)
	}
	if _, err = Authenticate(secret); !errors.Is(err, ErrDenied) {
		t.Fatalf("authenticated archive: %v", err)
	}
	if _, err = Reserve(id, "acme/chat", 1, 1); !errors.Is(err, ErrDenied) {
		t.Fatalf("reserved on archive: %v", err)
	}

	if err := Resolve("old", 12, 4); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unpriced history treated as a resolvable reservation: %v", err)
	}

	f := Filter{Kind: "charge", KeyID: id}
	r, err := AdminReport(admin, f, false)
	check(t, err)
	if r.Totals.Calls != 1 || r.Totals.Spent != "0.000017" || len(r.Entries) != 1 {
		t.Fatalf("unexpected totals: %+v", r.Totals)
	}
	e := r.Entries[0]
	if e.CachedTokens != 8 || e.ReasoningTokens != 1 || e.InputRate != "" || e.OutputRate != "" || e.OrgFactor != "" || e.ModelFactor != "" {
		t.Fatalf("incorrect historical rates: %+v", e)
	}
	r, err = PlatformReport(o.ID, f, true)
	check(t, err)
	var b strings.Builder
	r.WriteCSV(&b, true)
	rows, err := csv.NewReader(strings.NewReader(b.String())).ReadAll()
	check(t, err)
	if len(rows) != 2 || len(rows[1]) != 23 || strings.Join(rows[1][14:], ",") != ",,,,,8,1,," {
		t.Fatalf("unexpected export: %v", rows)
	}
}
