package billing

import (
	"errors"
	"math"
	"sync"
	"testing"
)

func TestExtendReservation(t *testing.T) {
	org, key, _ := fixture(t)
	check(t, UpdateOrg(org.ID, org.Name, "1.25", false))
	p := Price{Model: "acme/chat", Input: "1", Output: "2", CachedInput: "3", Reasoning: "5", Factor: "0.5"}
	check(t, SetPrice(p))
	check(t, Credit(org.ID, "0.000022", "paid", ""))
	id, err := Reserve(key.ID, p.Model, 4, 2)
	check(t, err)
	start := overview(t).Holds[0].At
	check(t, UpdateOrg(org.ID, org.Name, "2", false))
	check(t, SetPrice(Price{Model: p.Model, Input: "100", Output: "200", Off: true}))

	// Each retry can require a bigger prompt or reply, never a smaller
	// reservation. (5 × 3 + 4 × 5) × 1.25 × 0.5 rounds up to 22.
	check(t, ExtendReservation(id, 5, 1))
	check(t, ExtendReservation(id, 1, 4))
	check(t, ExtendReservation(id, 5, 4))
	check(t, ExtendReservation(id, 1, 1))
	if s := overview(t); len(s.Holds) != 1 || s.Holds[0].Input != 5 || s.Holds[0].Output != 4 ||
		!s.Holds[0].At.Equal(start) || s.Holds[0].Amount != "0.000022" || s.Orgs[0].Held != "0.000022" || s.Orgs[0].Balance != "0" {
		t.Fatalf("extension lost the original quote or limits: %+v", s)
	}
	for _, bad := range [][2]int64{{-1, 10}, {5, -1}, {math.MaxInt64, 1}} {
		if err := ExtendReservation(id, bad[0], bad[1]); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid extension %v: %v", bad, err)
		}
	}
	if err := ExtendReservation(id, 6, 4); !errors.Is(err, ErrFunds) {
		t.Fatalf("extended beyond balance: %v", err)
	}
	if s := overview(t); len(s.Holds) != 1 || s.Holds[0].Input != 5 || s.Holds[0].Output != 4 ||
		s.Holds[0].Amount != "0.000022" || s.Orgs[0].Held != "0.000022" {
		t.Fatalf("failed extension changed the hold: %+v", s)
	}
	check(t, SettleUsage(id, 4, 3, 1, 2))
	if err := ExtendReservation(id, 1, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("extended a charge: %v", err)
	}
	if s := overview(t); len(s.Holds) != 0 || s.Orgs[0].Held != "0" || s.Orgs[0].Balance != "0.00001" ||
		s.Keys[0].Calls != 1 || s.Keys[0].Spent != "0.000012" {
		t.Fatalf("incorrect settlement after extension: %+v", s)
	}

	// The input estimate must grow even when the rounded cost is unchanged.
	check(t, SetPrice(Price{Model: p.Model, Input: "0.1", Output: "0.1"}))
	id, err = Reserve(key.ID, p.Model, 1, 1)
	check(t, err)
	check(t, ExtendReservation(id, 4, 1))
	if s := overview(t); len(s.Holds) != 1 || s.Holds[0].Input != 4 || s.Orgs[0].Held != "0.000001" {
		t.Fatalf("rounded extension: %+v", s)
	}
	check(t, Release(id))
	if err := ExtendReservation(id, 8, 8); !errors.Is(err, ErrConflict) {
		t.Fatalf("reopened a released hold: %v", err)
	}
	if err := ExtendReservation("missing", 1, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("extended a missing hold: %v", err)
	}
}

func TestConcurrentExtensions(t *testing.T) {
	org, key, _ := fixture(t)
	check(t, Credit(org.ID, "0.000009", "paid", ""))
	first, err := Reserve(key.ID, "acme/chat", 1, 1)
	check(t, err)
	second, err := Reserve(key.ID, "acme/chat", 1, 1)
	check(t, err)
	// Only one hold can grow by five. Concurrent retries for that same
	// hold must all succeed without each taking another five.
	var group sync.WaitGroup
	const tries = 4
	accepted := make(chan string, 2*tries)
	for _, id := range []string{first, second} {
		for range tries {
			group.Go(func() {
				if err := ExtendReservation(id, 5, 2); err == nil {
					accepted <- id
				} else if !errors.Is(err, ErrFunds) {
					t.Error(err)
				}
			})
		}
	}
	group.Wait()
	close(accepted)
	if len(accepted) != tries {
		t.Fatalf("accepted %d extensions, expected %d", len(accepted), tries)
	}
	winner := <-accepted
	for id := range accepted {
		if id != winner {
			t.Fatal("accepted extensions for both holds")
		}
	}
	s := overview(t)
	if len(s.Holds) != 2 || s.Holds[0].Input+s.Holds[1].Input != 6 || s.Orgs[0].Held != "0.000009" || s.Orgs[0].Balance != "0" {
		t.Fatalf("concurrent holds overspent or lost funds: %+v", s)
	}
	check(t, Release(first))
	check(t, Release(second))
	if s := overview(t); s.Orgs[0].Held != "0" || s.Orgs[0].Balance != "0.000009" {
		t.Fatalf("release left an unmatched hold: %+v", s)
	}

	// Either the settlement frees the extended amount or an extension
	// that sees the posted charge must fail without reserving anything.
	id, err := Reserve(key.ID, "acme/chat", 1, 1)
	check(t, err)
	group.Go(func() {
		if err := ExtendReservation(id, 4, 5); err != nil && !errors.Is(err, ErrConflict) {
			t.Error(err)
		}
	})
	group.Go(func() {
		if err := Settle(id, 1, 1); err != nil {
			t.Error(err)
		}
	})
	group.Wait()
	if s := overview(t); len(s.Holds) != 0 || s.Orgs[0].Held != "0" || s.Orgs[0].Balance != "0.000007" || s.Keys[0].Calls != 1 {
		t.Fatalf("settlement raced an extension: %+v", s)
	}
}

func TestPostgresExtendReservation(t *testing.T) {
	postgresTest(t)
	TestExtendReservation(t)
}

func TestPostgresConcurrentExtensions(t *testing.T) {
	postgresTest(t)
	TestConcurrentExtensions(t)
}
