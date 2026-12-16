package billing

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDetailedTokenPrices(t *testing.T) {
	org, key, _ := fixture(t)
	p := Price{Model: "acme/chat", Alias: "fast", Input: "1", Output: "2", CachedInput: "3", Reasoning: "5", Factor: "0.5"}
	check(t, SetPrice(p))
	// The upper bound uses the more expensive price in each pair:
	// (10 × 3 + 4 × 5) × 0.5 = 25 millionths.
	check(t, Credit(org.ID, "0.000024", "partial", ""))
	if _, err := Reserve(key.ID, p.Alias, 10, 4); !errors.Is(err, ErrFunds) {
		t.Fatalf("reserved below the higher rates: %v", err)
	}
	check(t, Credit(org.ID, "0.000001", "rest", ""))
	id, product, err := ReserveModel(key.ID, p.Alias, 10, 4)
	check(t, err)
	if v := overview(t); product != p.Model || v.Orgs[0].Held != "0.000025" || v.Orgs[0].Balance != "0" {
		t.Fatalf("wrong product or reservation: %q %+v", product, v.Holds)
	}
	// The four quoted rates and the factor must survive repricing.
	check(t, SetPrice(Price{Model: p.Model, Input: "100", Output: "200", CachedInput: "300", Reasoning: "500"}))
	for _, bad := range [][2]int64{{-1, 1}, {11, 1}, {1, -1}, {1, 5}} {
		if err := SettleUsage(id, 10, 4, bad[0], bad[1]); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted invalid subsets %v: %v", bad, err)
		}
	}
	// (6 × 1 + 4 × 3 + 3 × 2 + 1 × 5) × 0.5 = 14.5, rounded up once.
	check(t, SettleUsage(id, 10, 4, 4, 1))
	check(t, SettleUsage(id, 10, 4, 4, 1))
	if err := SettleUsage(id, 10, 4, 3, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("settled the same totals with a different breakdown: %v", err)
	}
	v := overview(t)
	if len(v.Holds) != 0 || v.Orgs[0].Balance != "0.00001" || v.Keys[0].Spent != "0.000015" || v.Keys[0].Calls != 1 {
		t.Fatalf("wrong final charge: %+v", v)
	}
	if e := v.Entries[0]; e.CachedTokens != 4 || e.ReasoningTokens != 1 || e.CachedInputRate != "3" || e.ReasoningRate != "5" {
		t.Fatalf("missing original usage or price breakdown: %+v", e)
	}
	// If each category were rounded separately these four tiny charges
	// would add up to four millionths instead of one.
	p.Input, p.Output, p.CachedInput, p.Reasoning = "0.01", "0.02", "0.03", "0.04"
	check(t, SetPrice(p))
	id, err = Reserve(key.ID, p.Model, 2, 2)
	check(t, err)
	check(t, SettleUsage(id, 2, 2, 1, 1))
	if got := overview(t).Keys[0].Spent; got != "0.000016" {
		t.Fatalf("rounded individual categories: total %s", got)
	}
	// Explicit zero is a free subset, different from following base rates.
	p.Input, p.Output, p.CachedInput, p.Reasoning = "1", "2", "0", "0"
	check(t, SetPrice(p))
	id, err = Reserve(key.ID, p.Model, 5, 3)
	check(t, err)
	check(t, SettleUsage(id, 5, 3, 5, 3))
	v = overview(t)
	if len(v.Holds) != 0 || v.Keys[0].Calls != 3 || v.Keys[0].Input != 17 || v.Keys[0].Output != 9 ||
		v.Keys[0].Spent != "0.000016" || v.Entries[0].Kind != "charge" || v.Entries[0].Amount != "0" ||
		v.Entries[0].CachedInputRate != "0" || v.Entries[0].ReasoningRate != "0" {
		t.Fatalf("free tokens must still count: %+v", v)
	}
}

func TestPostgresDetailedTokenPrices(t *testing.T) {
	postgresTest(t)
	TestDetailedTokenPrices(t)
}

func TestOldPriceHoldUsesItsOwnBaseRates(t *testing.T) {
	path := home(t)
	check(t, os.MkdirAll(filepath.Dir(path), 0700))
	db, err := sql.Open("sqlite", path)
	check(t, err)
	_, err = db.Exec(schema + cnySchema + `INSERT INTO prices VALUES('acme/chat',1000000,2000000,10000,0);`)
	check(t, err)
	check(t, db.Close())
	org, err := CreateOrg("Team", "1")
	check(t, err)
	key, _, err := IssueKey(org.ID, "service")
	check(t, err)
	check(t, Credit(org.ID, "1", "deposit", ""))
	var first string
	for _, upgrade := range []bool{false, true} {
		id, err := Reserve(key.ID, "acme/chat", 4, 2)
		check(t, err)
		if upgrade {
			check(t, SetPrice(Price{Model: "acme/chat", Input: "10", Output: "20", CachedInput: "0", Reasoning: "0"}))
			check(t, SettleUsage(first, 4, 2, 4, 2))
		} else {
			first = id
		}
		check(t, SettleUsage(id, 4, 2, 4, 2))
		check(t, SettleUsage(id, 4, 2, 4, 2))
		if got := overview(t).Entries[0].Amount; got != "0.000008" {
			t.Fatalf("upgraded=%t: old charge = %s", upgrade, got)
		}
	}
}
