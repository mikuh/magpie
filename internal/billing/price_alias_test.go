package billing

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPriceAliases(t *testing.T) {
	org, k, _ := fixture(t)
	check(t, Credit(org.ID, "20", "deposit", ""))
	p := Price{Model: "acme/chat", Alias: "Fast:v1.0-a_b/1", Input: "2", Output: "4"}
	check(t, SetPrice(p))
	check(t, SetPrice(p))
	models := func(want ...string) {
		t.Helper()
		got, err := ActiveModels()
		check(t, err)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("active IDs = %q, want %q", got, want)
		}
	}
	models(p.Model, p.Alias)
	other := Price{Model: "acme/other", Alias: strings.ToLower(p.Alias), Input: "8", Output: "9"}
	check(t, SetPrice(other))
	models(p.Model, p.Alias, other.Model, other.Alias)
	for _, alias := range []string{" short", "short ", "bad alias", "a\nb", "a?b", "/m", "abc/", "-first", "中文", strings.Repeat("a", 129)} {
		bad := p
		bad.Alias = alias
		if err := SetPrice(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("invalid alias %q returned %v", alias, err)
		}
	}
	// A disabled name stays reserved, so enabling it cannot introduce
	// another possible price for a previously unambiguous ID.
	other.Off = true
	check(t, SetPrice(other))
	models(p.Model, p.Alias)
	for _, bad := range []Price{
		{Model: p.Model, Alias: p.Model, Input: "100", Output: "1"},
		{Model: p.Model, Alias: other.Model, Input: "100", Output: "1"},
		{Model: p.Model, Alias: other.Alias, Input: "100", Output: "1"},
		{Model: other.Alias, Input: "100", Output: "1"},
	} {
		if err := SetPrice(bad); !errors.Is(err, ErrConflict) {
			t.Fatalf("name conflict %+v returned %v", bad, err)
		}
	}
	for _, id := range []string{other.Model, other.Alias} {
		if _, err := Reserve(k.ID, id, 1, 1); !errors.Is(err, ErrUnpriced) {
			t.Fatalf("disabled ID %q reserved: %v", id, err)
		}
	}
	// Reassign the alias while a request is in flight. Settlement must
	// preserve both the original model and its price.
	hold, err := Reserve(k.ID, p.Alias, 1_000_000, 500_000)
	check(t, err)
	if s := overview(t); len(s.Holds) != 1 || s.Holds[0].Model != p.Model || s.Holds[0].Amount != "4" {
		t.Fatalf("wrong alias reservation: %+v", s.Holds)
	}
	other.Alias, other.Off = p.Alias, false
	p.Alias, p.Input = "", "10"
	check(t, SetPrice(p))
	check(t, SetPrice(other))
	models(p.Model, other.Model, other.Alias)
	check(t, Settle(hold, 1_000_000, 500_000))
	next, err := Reserve(k.ID, other.Alias, 1_000_000, 0)
	check(t, err)
	s := overview(t)
	if s.Entries[0].Model != p.Model || s.Entries[0].Amount != "4" || len(s.Holds) != 1 || s.Holds[0].Model != other.Model || s.Holds[0].Amount != "8" {
		t.Fatal("reassigned alias changed the old charge or failed to use the new rate")
	}
	check(t, Release(next))
}

func TestPostgresPriceAliases(t *testing.T) {
	postgresTest(t)
	TestPriceAliases(t)
}

func TestConcurrentPriceAliasAndModel(t *testing.T) {
	home(t)
	errs := make(chan error, 2)
	start := make(chan struct{})
	for _, p := range []Price{
		{Model: "acme/chat", Alias: "short", Input: "2", Output: "3"},
		{Model: "short", Input: "4", Output: "5"},
	} {
		go func() { <-start; errs <- SetPrice(p) }()
	}
	close(start)
	first, second := <-errs, <-errs
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrConflict) || len(overview(t).Prices) != 1 {
		t.Fatalf("expected exactly one successful price edit: %v, %v", first, second)
	}
}

func TestPostgresConcurrentPriceAliasAndModel(t *testing.T) {
	postgresTest(t)
	TestConcurrentPriceAliasAndModel(t)
}

func TestSQLitePriceAliasUpgrade(t *testing.T) {
	path := home(t)
	check(t, os.MkdirAll(filepath.Dir(path), 0700))
	db, err := sql.Open("sqlite", path)
	check(t, err)
	_, err = db.Exec(schema + cnySchema + `INSERT INTO prices VALUES('acme/chat',1000000,2000000,10000,0);`)
	check(t, err)
	check(t, db.Close())
	if got := overview(t).Prices[0]; got.Model != "acme/chat" || got.Alias != "" {
		t.Fatalf("old SQLite price: %+v", got)
	}
	models, err := ActiveModels()
	check(t, err)
	if !slices.Equal(models, []string{"acme/chat"}) {
		t.Fatalf("old model list: %v", models)
	}
	check(t, transact(read, func(tx *sql.Tx) error {
		changed, rates, err := priceColumns(tx)
		if changed || rates {
			return errors.New("a read changed the SQLite schema")
		}
		return err
	}))
	p := Price{Model: "acme/chat", Alias: strings.Repeat("a", 128), Input: "1", Output: "2", Factor: "1", CachedInput: "0", Reasoning: "0.000001"}
	check(t, SetPrice(p))
	check(t, SetPrice(p))
	if got := overview(t).Prices[0]; got != p {
		t.Fatalf("upgraded SQLite ledger lost price fields: %+v", got)
	}
}

func TestPostgresPriceAliasUpgrade(t *testing.T) {
	postgresTest(t)
	s, err := postgresPool()
	check(t, err)
	// Create a pre-alias schema under the isolated test namespace.
	_, err = s.db.Exec("CREATE SCHEMA " + pgNamespace)
	check(t, err)
	_, err = s.db.Exec(postgresSchema + `INSERT INTO prices VALUES('acme/chat',1000000,2000000,10000,false);`)
	check(t, err)
	p := overview(t).Prices[0]
	if p.Model != "acme/chat" || p.Alias != "" || p.Input != "1" {
		t.Fatalf("old PostgreSQL price: %+v", p)
	}
	p.Alias, p.CachedInput, p.Reasoning = "short", "0", "6000.000001"
	check(t, SetPrice(p))
	s.ready.Store(false)
	if got := overview(t).Prices[0]; got != p {
		t.Fatalf("repeated PostgreSQL initialization changed the price: %+v", got)
	}
}
