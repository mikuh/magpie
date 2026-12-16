package billing

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/appdir"
)

func TestMigrateRequiresExplicitDestination(t *testing.T) {
	fixture(t)
	if _, err := Migrate(); err == nil {
		t.Fatal("attempted migration without a PostgreSQL destination")
	}
	t.Setenv(postgresEnv, "bad://user:sensitive-password@host/db")
	if _, err := Migrate(); err == nil || strings.Contains(err.Error(), "sensitive-password") {
		t.Fatal("accepted invalid destination or exposed credentials")
	}
}

func TestPostgresMigrate(t *testing.T) {
	org, key, secret := fixture(t)
	admin, err := RotateAdmin(org.ID)
	check(t, err)
	disabled, oldSecret, err := IssueKey(org.ID, "old")
	check(t, err)
	check(t, SetKeyOff(disabled.ID, true))
	check(t, Credit(org.ID, "10", "receipt", "入账"))
	charged, err := Reserve(key.ID, "acme/chat", 100, 50)
	check(t, err)
	check(t, SettleUsage(charged, 90, 10, 30, 3))
	released, err := Reserve(key.ID, "acme/chat", 100, 50)
	check(t, err)
	check(t, Release(released))
	held, err := Reserve(key.ID, "acme/chat", 100, 50)
	check(t, err)
	check(t, SetPrice(Price{Model: "acme/chat", Alias: "fast", Input: "10", Output: "20", CachedInput: "0", Reasoning: "6000.000001", Off: true}))
	check(t, UpdateOrg(org.ID, org.Name, "2", false))
	want := overview(t)
	path := filepath.Join(appdir.Config(), "billing.db")
	before, err := os.ReadFile(path)
	check(t, err)

	postgresTest(t)
	m, err := Migrate()
	check(t, err)
	if m != (Migration{Currency: "CNY", Orgs: 1, Keys: 2, Admins: 1, Prices: 1, Entries: 4, Holds: 1}) {
		t.Fatalf("migration counts: %+v", m)
	}
	if _, err := Migrate(); !errors.Is(err, errNotEmpty) {
		t.Fatalf("migrated over an existing ledger: %v", err)
	}
	check(t, Credit(org.ID, "10", "receipt", "入账"))
	check(t, SettleUsage(charged, 90, 10, 30, 3))
	check(t, Release(released))
	want.Backend = "postgres"
	if got := overview(t); !reflect.DeepEqual(got, want) {
		t.Fatalf("balances, prices or history changed after cutover and replay: %+v, want %+v", got, want)
	}
	copied, err := AdminRevealKey(admin, key.ID)
	check(t, err)
	if copied != secret {
		t.Fatal("migrated key could not be copied with the original key file")
	}
	k, err := Authenticate(secret)
	check(t, err)
	if k.ID != key.ID {
		t.Fatal("key identity changed")
	}
	if _, err := Authenticate(oldSecret); !errors.Is(err, ErrDenied) {
		t.Fatalf("disabled key became usable: %v", err)
	}
	view, err := AdminOverview(admin)
	check(t, err)
	if view.Org.ID != org.ID {
		t.Fatal("administrator lost access to the original organization")
	}
	check(t, Settle(held, 80, 20))
	check(t, Credit(org.ID, "1", "new-payment", ""))
	if o := overview(t).Orgs[0]; o.Balance != "10.9998" || o.Calls != 2 || o.Held != "0" {
		t.Fatalf("new credit or old price snapshot lost: %+v", o)
	}
	after, err := os.ReadFile(path)
	check(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("migration rewrote the SQLite source")
	}
}

func TestPostgresMigrateLegacy(t *testing.T) {
	path := home(t)
	check(t, os.MkdirAll(filepath.Dir(path), 0700))
	db, err := sql.Open("sqlite", path)
	check(t, err)
	// An unmarked dollar ledger predating organization administrators.
	// Include tied timestamps, a gap in sequence numbers and enough
	// receipts to span several inserts.
	_, err = db.Exec(schema + `
		PRAGMA user_version=1;
		INSERT INTO orgs(id,name,factor,credited) VALUES('old','Team',10000,257000000);
		WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<257)
		INSERT INTO ledger(seq,id,at,org_id,kind,amount,request_id)
		SELECT i+100,'id-'||i,1,'old','credit',1000000,'receipt-'||i FROM n;`)
	check(t, db.Close())
	check(t, err)
	postgresTest(t)
	m, err := Migrate()
	check(t, err)
	if m.Currency != "USD" || m.Entries != 257 || m.Admins != 0 {
		t.Fatalf("legacy migration: %+v", m)
	}
	page, err := HistoryPage("old", "id-157")
	check(t, err)
	if page.Currency != "USD" || len(page.Entries) != 100 || page.Entries[0].ID != "id-156" {
		t.Fatal("lost USD denomination or history ordering")
	}
	check(t, CreditIn("USD", "old", "1", "new", ""))
	if v := overview(t); v.Currency != "USD" || v.Orgs[0].Balance != "258" {
		t.Fatalf("legacy balance: %+v", v)
	}
	var seq int64
	check(t, postgresLedger(read, func(tx *sql.Tx, _ string) error {
		return tx.QueryRow("SELECT seq FROM ledger WHERE request_id='new'").Scan(&seq)
	}))
	if seq != 358 {
		t.Fatalf("first new sequence number = %d, want 358", seq)
	}
}

func TestPostgresMigrateRollsBackTotalsMismatch(t *testing.T) {
	org, _, _ := fixture(t)
	check(t, Credit(org.ID, "1", "paid", ""))
	setCalls := func(n int) {
		t.Helper()
		check(t, sqliteLedger(write, func(tx *sql.Tx, _ string) error {
			return updateOne(tx, "UPDATE keys SET calls=?", n)
		}))
	}
	setCalls(1)
	postgresTest(t)
	if _, err := Migrate(); !errors.Is(err, errTotals) {
		t.Fatalf("inconsistent key totals: %v", err)
	}
	if got := overview(t); len(got.Orgs)+len(got.Prices)+len(got.Keys)+len(got.Entries) != 0 {
		t.Fatal("rollback left partially imported data")
	}
	setCalls(0)
	_, err := Migrate()
	check(t, err)
}
