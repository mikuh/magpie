package billing

import (
	"database/sql"
	"errors"
	"testing"
)

func TestResolveRequiresBreakdown(t *testing.T) {
	org, key, _ := fixture(t)
	check(t, Credit(org.ID, "1", "initial", ""))
	check(t, SetPrice(Price{Model: "acme/chat", Input: "1", Output: "2", CachedInput: "0", Reasoning: "4"}))
	id, err := Reserve(key.ID, "acme/chat", 10, 4)
	check(t, err)
	zero := int64(0)
	if err := ResolveUsage(id, 10, 4, &zero, &zero); !errors.Is(err, ErrConflict) {
		t.Fatalf("reconciled an active hold: %v", err)
	}
	// A new schedule must not affect what needs reconciling.
	check(t, SetPrice(Price{Model: "acme/chat", Input: "1", Output: "2"}))
	check(t, transact(write, func(tx *sql.Tx) error {
		return updateOne(tx, "UPDATE ledger SET at=1 WHERE id=$1", id)
	}))
	if err := Resolve(id, 10, 4); !errors.Is(err, ErrInvalid) {
		t.Fatalf("reconciled a four-rate hold from totals alone: %v", err)
	}
	if s := overview(t); len(s.Holds) != 1 || s.Orgs[0].Spent != "0" || s.Orgs[0].Held != "0.000026" {
		t.Fatalf("incomplete reconciliation changed the balance: %+v", s.Orgs)
	}
	for _, subsets := range [][2]*int64{{nil, &zero}, {&zero, nil}} {
		if err := ResolveUsage(id, 10, 4, subsets[0], subsets[1]); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted an incomplete breakdown: %v", err)
		}
	}
	check(t, ResolveUsage(id, 10, 4, &zero, &zero))
	check(t, ResolveUsage(id, 10, 4, &zero, &zero))
	one := int64(1)
	if err := ResolveUsage(id, 10, 4, &one, &zero); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed a posted breakdown: %v", err)
	}
	if s := overview(t); s.Orgs[0].Spent != "0.000018" || s.Orgs[0].Calls != 1 || len(s.Holds) != 0 {
		t.Fatalf("incorrect resolution with explicit zeros: %+v", s.Orgs)
	}
}

func TestResolveOptionalBreakdown(t *testing.T) {
	org, key, _ := fixture(t)
	check(t, Credit(org.ID, "1", "initial", ""))
	reserve := func(cached, reasoning string) string {
		t.Helper()
		check(t, SetPrice(Price{Model: "acme/chat", Input: "1", Output: "2", CachedInput: cached, Reasoning: reasoning}))
		id, err := Reserve(key.ID, "acme/chat", 10, 4)
		check(t, err)
		check(t, transact(write, func(tx *sql.Tx) error {
			return updateOne(tx, "UPDATE ledger SET at=1 WHERE id=$1", id)
		}))
		return id
	}
	check(t, Resolve(reserve("0", "4"), 0, 0))
	check(t, Resolve(reserve("1", "2"), 10, 4))
	cache, thinking := int64(10), int64(4)
	check(t, ResolveUsage(reserve("0", ""), 10, 4, &cache, nil))
	check(t, ResolveUsage(reserve("", "4"), 10, 4, nil, &thinking))
	check(t, ResolveUsage(reserve("0", "4"), 10, 0, &cache, nil))
	if s := overview(t); len(s.Holds) != 0 || s.Orgs[0].Spent != "0.000052" || s.Orgs[0].Calls != 4 {
		t.Fatalf("unexpected manual charges: %+v", s.Orgs)
	}
}

func TestPostgresResolveRequiresBreakdown(t *testing.T) {
	postgresTest(t)
	TestResolveRequiresBreakdown(t)
}
