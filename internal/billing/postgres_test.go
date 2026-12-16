package billing

import (
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
)

func TestPostgresUnavailableNeverFallsBack(t *testing.T) {
	org, k, secret := fixture(t)
	check(t, Credit(org.ID, "10", "paid", ""))
	for _, value := range []string{"", "bad://user:test-secret@host/bad"} {
		t.Setenv("MAGPIE_BILLING_DATABASE_URL", value)
		if _, err := Snapshot(); err == nil || strings.Contains(err.Error(), "test-secret") {
			t.Fatal("configured invalid Postgres URL used SQLite or leaked credentials")
		}
		if _, err := Authenticate(secret); err == nil {
			t.Fatal("used local key on Postgres failure")
		}
		if _, err := Reserve(k.ID, "acme/chat", 1, 1); err == nil {
			t.Fatal("used local funds on Postgres failure")
		}
	}
	os.Unsetenv("MAGPIE_BILLING_DATABASE_URL")
	t.Setenv("MAGPIE_BILLING_DATABASE_URL_FILE", t.TempDir()+"/missing")
	if _, err := Snapshot(); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatal("ignored unavailable Postgres secret file")
	}
}

// Only a dedicated test URL opts in. Never drop an operator's schema:
// each invocation gets a fresh random one even in the disposable database.
func postgresTest(t *testing.T) {
	t.Helper()
	raw := os.Getenv("MAGPIE_TEST_POSTGRES_URL")
	if raw == "" {
		t.Skip("set MAGPIE_TEST_POSTGRES_URL to a disposable local database")
	}
	t.Setenv(postgresEnv, raw)
	old := pgNamespace
	name := "magpie_test_" + randomID("", 10)
	pgNamespace = name
	t.Cleanup(func() {
		defer func() { pgNamespace = old }()
		s, err := postgresPool()
		if err != nil {
			t.Error(err)
			return
		}
		if _, err = s.db.Exec("DROP SCHEMA IF EXISTS " + name + " CASCADE"); err != nil {
			t.Error(pgError(err))
		}
		s.db.Close()
		pgCache.Lock()
		if pgCache.store == s {
			pgCache.store = nil
		}
		pgCache.Unlock()
	})
}

func TestPostgresLedger(t *testing.T) {
	postgresTest(t)
	TestPrepaidUsage(t)
	if s := overview(t); s.Backend != "postgres" || s.Currency != "CNY" {
		t.Fatalf("backend %+v", s)
	}
}
func TestPostgresConcurrent(t *testing.T) {
	postgresTest(t)
	TestConcurrentBilling(t)
}
func TestPostgresMoney(t *testing.T) {
	postgresTest(t)
	TestMoneyBoundaries(t)
}

// With different lock orders these writes can deadlock, stranding a
// reservation after the provider has already returned a successful call.
func TestPostgresSettleDuringKeyEdits(t *testing.T) {
	postgresTest(t)
	o, k, _ := fixture(t)
	admin, err := RotateAdmin(o.ID)
	check(t, err)
	check(t, Credit(o.ID, "20", "credit", ""))
	var ids []string
	for range 20 {
		id, err := Reserve(k.ID, "acme/chat", 500_000, 500_000)
		check(t, err)
		ids = append(ids, id)
	}
	var group sync.WaitGroup
	for i, id := range ids {
		group.Go(func() {
			if err := Settle(id, 500_000, 500_000); err != nil {
				t.Error(err)
			}
		})
		group.Go(func() {
			if err := AdminSetKeyOff(admin, k.ID, i%2 != 0); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	s := overview(t)
	if len(s.Holds) > 0 || s.Orgs[0].Balance != "0" || s.Orgs[0].Spent != "20" || s.Keys[0].Calls != 20 || s.Keys[0].Spent != "20" {
		t.Fatal("key edits disrupted settlement")
	}
}
