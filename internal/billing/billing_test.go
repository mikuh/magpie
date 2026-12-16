package billing

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/testenv"
)

func TestMain(m *testing.M) { testenv.Main(m) }

func home(t testing.TB) string {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "nested path #1"))
	return filepath.Join(appdir.Config(), "billing.db")
}

func check(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func overview(t testing.TB) Overview {
	t.Helper()
	s, err := Snapshot()
	check(t, err)
	return s
}

func TestLedgerCurrency(t *testing.T) {
	path := home(t)
	wantCurrency := func(want string) {
		t.Helper()
		raw, err := json.Marshal(overview(t))
		check(t, err)
		var response struct {
			Currency string `json:"currency"`
		}
		check(t, json.Unmarshal(raw, &response))
		if response.Currency != want {
			t.Fatalf("billing overview reports %q, want %s", response.Currency, want)
		}
	}
	wantCurrency("CNY")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("viewing a new ledger touched disk: %v", err)
	}
	org, err := CreateOrg("研发", "0.8")
	check(t, err)
	wantCurrency("CNY")
	k, _, err := IssueKey(org.ID, "项目一")
	check(t, err)
	check(t, SetPrice(Price{Model: "relay/chat", Input: "2", Output: "8", Factor: "1.25"}))
	check(t, Credit(org.ID, "10", "receipt", ""))
	hold, err := Reserve(k.ID, "relay/chat", 1000, 250)
	check(t, err)
	check(t, Settle(hold, 1000, 250))
	v := overview(t)
	if v.Orgs[0].Balance != "9.996" || v.Orgs[0].Spent != "0.004" || v.Keys[0].Spent != "0.004" {
		t.Fatalf("incorrect CNY amounts: %+v", v)
	}
}

func TestLegacyDollarsStayDollars(t *testing.T) {
	path := home(t)
	check(t, os.MkdirAll(filepath.Dir(path), 0700))
	// The first release had no currency field. Seed an existing dollar
	// balance and price without opening the file through the new store.
	db, err := sql.Open("sqlite", path)
	check(t, err)
	defer db.Close()
	_, err = db.Exec(schema + `
		PRAGMA user_version=1;
		INSERT INTO orgs(id,name,factor,credited) VALUES('old','Team',10000,10000000);
		INSERT INTO ledger(id,at,org_id,kind,amount,request_id) VALUES('deposit',1,'old','credit',10000000,'old-receipt');
		INSERT INTO prices VALUES('relay/chat',2000000,8000000,10000,0);`)
	check(t, err)
	v := overview(t)
	if v.Currency != "USD" || v.Orgs[0].Balance != "10" || v.Prices[0].Input != "2" || v.Entries[0].Amount != "10" {
		t.Fatalf("dollar amounts changed: %+v", v)
	}
	if err := CreditIn("CNY", "old", "10", "old-receipt", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("currency not checked on replay: %v", err)
	}
	p := Price{Model: "relay/chat", Input: "1", Output: "4"}
	if err := SetPriceIn("CNY", p); !errors.Is(err, ErrConflict) {
		t.Fatalf("accepted CNY price in USD ledger: %v", err)
	}
	k, _, err := IssueKey("old", "test")
	check(t, err)
	id, err := Reserve(k.ID, p.Model, 1_000_000, 500_000)
	check(t, err)
	check(t, SetPriceIn("USD", p))
	check(t, CreditIn("USD", "old", "1", "more", ""))
	check(t, Settle(id, 1_000_000, 500_000))
	page, err := HistoryPage("old", "")
	check(t, err)
	v = overview(t)
	if page.Currency != "USD" || len(page.Entries) != 3 || page.Entries[0].Amount != "6" ||
		v.Currency != "USD" || v.Orgs[0].Balance != "5" || v.Prices[0].Input != "1" {
		t.Fatalf("legacy posting: %+v, %+v", page, v)
	}
	var version int
	check(t, db.QueryRow("PRAGMA user_version").Scan(&version))
	if version != 1 {
		t.Fatalf("legacy ledger was rewritten to version %d", version)
	}
}

func TestCurrencyMismatchAndMissingMarker(t *testing.T) {
	path := home(t)
	p := Price{Model: "relay/chat", Input: "1", Output: "2"}
	if err := SetPriceIn("USD", p); !errors.Is(err, ErrConflict) {
		t.Fatalf("USD created a new ledger: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale form left a database: %v", err)
	}
	check(t, SetPriceIn("CNY", p))
	org, err := CreateOrg("Team", "1")
	check(t, err)
	k, key, err := IssueKey(org.ID, "client")
	check(t, err)
	check(t, CreditIn("CNY", org.ID, "5", "first", ""))
	check(t, transact(write, func(tx *sql.Tx) error {
		_, err := tx.Exec("DELETE FROM ledger_currency")
		return err
	}))
	if _, err := Snapshot(); err == nil {
		t.Fatal("showed ledger with missing currency")
	}
	if _, err := Authenticate(key); err == nil {
		t.Fatal("authenticated with missing currency")
	}
	if _, err := Reserve(k.ID, p.Model, 1, 1); err == nil {
		t.Fatal("reserved with missing currency")
	}
	if err := SetPriceIn("CNY", p); err == nil {
		t.Fatal("replaced missing currency")
	}
}

func TestSecretAndRevocation(t *testing.T) {
	path := home(t)
	s := overview(t)
	if s.Orgs == nil || s.Keys == nil || s.Prices == nil || s.Entries == nil || s.Holds == nil {
		t.Fatalf("empty overview has null lists: %#v", s)
	}
	if _, err := Authenticate(Prefix + strings.Repeat("a", 64)); !errors.Is(err, ErrDenied) {
		t.Fatalf("unknown key: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read created a database: %v", err)
	}
	o, err := CreateOrg("  研发  ", "")
	check(t, err)
	if o.Factor != "1" || o.Name != "研发" {
		t.Fatalf("new org: %+v", o)
	}
	if _, err := CreateOrg(o.Name, "1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate org: %v", err)
	}
	k, secret, err := IssueKey(o.ID, "build server")
	check(t, err)
	got, err := Authenticate(secret)
	check(t, err)
	if k != got || k.OrgID != o.ID || !strings.HasPrefix(secret, Prefix) || k.Masked == "" {
		t.Fatalf("wrong identity: %+v", got)
	}
	b, err := os.ReadFile(path)
	check(t, err)
	view, err := json.Marshal(overview(t))
	check(t, err)
	if bytes.Contains(b, []byte(secret)) || bytes.Contains(view, []byte(secret)) {
		t.Error("secret present in database or overview")
	}
	check(t, SetKeyOff(k.ID, true))
	refused := func() {
		t.Helper()
		if _, err := Authenticate(secret); !errors.Is(err, ErrDenied) {
			t.Errorf("authenticated after revocation: %v", err)
		}
		if _, err := Reserve(k.ID, "acme/chat", 1, 1); !errors.Is(err, ErrDenied) {
			t.Errorf("reserved after revocation: %v", err)
		}
	}
	refused()
	check(t, SetKeyOff(k.ID, false))
	check(t, UpdateOrg(o.ID, o.Name, "2", true))
	refused()
	check(t, UpdateOrg(o.ID, o.Name, "2", false))
	_, err = Authenticate(secret)
	check(t, err)
	check(t, os.WriteFile(path, []byte("corrupted"), 0600))
	if _, err := Authenticate(secret); err == nil {
		t.Fatal("accepted on corrupt store")
	}
	if _, err := Snapshot(); err == nil {
		t.Fatal("treated unreadable database as empty")
	}
	if _, err := CreateOrg("new", ""); err == nil {
		t.Fatal("replaced corrupt store")
	}
}

func TestPrepaidUsage(t *testing.T) {
	home(t)
	o, err := CreateOrg("A", "0.8")
	check(t, err)
	other, err := CreateOrg("B", "")
	check(t, err)
	a, _, err := IssueKey(o.ID, "first")
	check(t, err)
	b, _, err := IssueKey(o.ID, "second")
	check(t, err)
	c, _, err := IssueKey(other.ID, "third")
	check(t, err)
	p := Price{Model: "acme/chat", Input: "2", Output: "8", Factor: "1.5"}
	check(t, SetPrice(p))
	check(t, Credit(o.ID, "12", "payment-1", "initial"))
	check(t, Credit(o.ID, "12.00", "payment-1", "initial"))
	if err := Credit(other.ID, "12", "payment-1", "initial"); !errors.Is(err, ErrConflict) {
		t.Fatalf("credit replayed for another org: %v", err)
	}
	if err := Credit(o.ID, "13", "payment-1", "initial"); !errors.Is(err, ErrConflict) {
		t.Fatalf("credit replayed with a new amount: %v", err)
	}
	if _, err := Reserve(c.ID, p.Model, 1, 0); !errors.Is(err, ErrFunds) {
		t.Fatalf("spent another org's funds: %v", err)
	}
	if _, err := Reserve(b.ID, "chat", 1, 0); !errors.Is(err, ErrUnpriced) {
		t.Fatalf("used inexact model name: %v", err)
	}
	id, err := Reserve(a.ID, p.Model, 1_000_000, 1_000_000)
	check(t, err)
	s := overview(t)
	if len(s.Holds) != 1 || s.Holds[0].Amount != "12" || s.Orgs[0].Balance != "0" || s.Orgs[0].Held != "12" || len(s.Entries) != 1 {
		t.Fatalf("reserved: %+v", s)
	}
	if _, err := Reserve(b.ID, p.Model, 1, 0); !errors.Is(err, ErrFunds) {
		t.Fatalf("reused pending funds: %v", err)
	}
	p.Output = "10"
	p.Factor = "1"
	p.Off = true
	check(t, SetPrice(p))
	check(t, UpdateOrg(o.ID, o.Name, "1", false))
	check(t, SetKeyOff(a.ID, true))
	check(t, Settle(id, 500_000, 250_000))
	check(t, Settle(id, 500_000, 250_000))
	if err := Settle(id, 1, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("re-settled with changed token count: %v", err)
	}
	if err := Release(id); !errors.Is(err, ErrConflict) {
		t.Fatalf("released posted charge: %v", err)
	}
	s = overview(t)
	e := s.Entries[0]
	if e.Kind != "charge" || e.InputRate != "2" || e.OutputRate != "8" || e.ModelFactor != "1.5" || e.OrgFactor != "0.8" ||
		e.Amount != "3.6" || e.OrgID != o.ID || e.KeyID != a.ID || s.Orgs[0].Balance != "8.4" || s.Orgs[0].Held != "0" {
		t.Fatalf("changed price applied to open call: %+v", s)
	}
	if _, err := Reserve(b.ID, p.Model, 1, 1); !errors.Is(err, ErrUnpriced) {
		t.Fatalf("used a disabled price: %v", err)
	}
	models, err := ActiveModels()
	check(t, err)
	if len(models) > 0 {
		t.Fatalf("disabled model listed: %v", models)
	}
	p.Off = false
	check(t, SetPrice(p))
	models, err = ActiveModels()
	check(t, err)
	if !slices.Equal(models, []string{p.Model}) {
		t.Fatalf("active model list: %v", models)
	}
	id, err = Reserve(b.ID, p.Model, 200_000, 800_000)
	check(t, err)
	check(t, Settle(id, 200_000, 800_000))
	s = overview(t)
	if x := s.Orgs[0]; x.Balance != "0" || x.Spent != "12" || x.Input != 700_000 || x.Output != 1_050_000 || x.Calls != 2 ||
		s.Orgs[1].Spent != "0" || s.Orgs[1].Calls != 0 || len(s.Entries) != 3 || len(s.Holds) != 0 ||
		s.Keys[0].Input != 500_000 || s.Keys[0].Spent != "3.6" || s.Keys[1].Output != 800_000 || s.Keys[1].Spent != "8.4" {
		t.Fatalf("totals: %+v", s)
	}
}

func fixture(t testing.TB) (Org, Key, string) {
	t.Helper()
	home(t)
	o, err := CreateOrg("team", "1")
	check(t, err)
	k, secret, err := IssueKey(o.ID, "service")
	check(t, err)
	check(t, SetPrice(Price{Model: "acme/chat", Input: "1", Output: "1"}))
	return o, k, secret
}

func TestOpenHoldsAndShortfalls(t *testing.T) {
	o, k, _ := fixture(t)
	check(t, Credit(o.ID, "0.000010", "initial", ""))
	id, err := Reserve(k.ID, "acme/chat", 1, 2)
	check(t, err)
	if err := Resolve(id, 0, 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("released active hold: %v", err)
	}
	check(t, Release(id))
	check(t, Release(id))
	if err := Settle(id, 1, 2); !errors.Is(err, ErrConflict) {
		t.Fatalf("charged released hold: %v", err)
	}
	id, err = Reserve(k.ID, "acme/chat", 1, 2)
	check(t, err)
	cancel, err := Reserve(k.ID, "acme/chat", 1, 2)
	check(t, err)
	check(t, transact(write, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE ledger SET at=? WHERE kind='hold'", time.Now().Add(-25*time.Hour).UnixMicro())
		return err
	}))
	check(t, Resolve(cancel, 0, 0))
	check(t, Resolve(id, 6, 7))
	s := overview(t)
	if x := s.Orgs[0]; x.Balance != "0" || x.Held != "0" || x.Debt != "0.000003" || x.Calls != 1 || x.Spent != "0.000013" || len(s.Holds) != 0 || len(s.Entries) != 2 {
		t.Fatalf("shortfall: %+v", s)
	}
	check(t, Credit(o.ID, "0.000003", "second", ""))
	if _, err := Reserve(k.ID, "acme/chat", 1, 0); !errors.Is(err, ErrFunds) {
		t.Fatalf("spent before clearing debt: %v", err)
	}
	check(t, Credit(o.ID, "0.000001", "third", ""))
	id, err = Reserve(k.ID, "acme/chat", 1, 0)
	check(t, err)
	check(t, Settle(id, 1, 0))
	if x := overview(t).Orgs[0]; x.Debt != "0" || x.Balance != "0" {
		t.Fatalf("after recovery: %+v", x)
	}
}

func TestConcurrentBilling(t *testing.T) {
	o, k, _ := fixture(t)
	k2, _, err := IssueKey(o.ID, "other")
	check(t, err)
	var group sync.WaitGroup
	concurrent := func(f func(int)) {
		for i := range 12 {
			group.Go(func() { f(i) })
		}
		group.Wait()
	}
	concurrent(func(int) {
		if err := Credit(o.ID, "1", "order", ""); err != nil {
			t.Error(err)
		}
	})
	holds := make(chan string, 12)
	concurrent(func(i int) {
		key := []string{k.ID, k2.ID}[i%2]
		id, err := Reserve(key, "acme/chat", 500_000, 500_000)
		if err == nil {
			holds <- id
		} else if !errors.Is(err, ErrFunds) {
			t.Error(err)
		}
	})
	if len(holds) != 1 {
		t.Fatalf("%d holds accepted with funds for one", len(holds))
	}
	id := <-holds
	concurrent(func(int) {
		if err := Settle(id, 500_000, 500_000); err != nil {
			t.Error(err)
		}
	})
	s := overview(t)
	if x := s.Orgs[0]; x.Balance != "0" || x.Spent != "1" || x.Calls != 1 || len(s.Entries) != 2 {
		t.Fatalf("concurrent settlement: %+v", s)
	}
}

func TestMoneyBoundaries(t *testing.T) {
	o, k, _ := fixture(t)
	for _, s := range []string{"", "0", "-1", "+1", " 1", "1.", "1e-6", "0.0000001", "1.0.1", "9223372036854.775808", "NaN"} {
		if err := Credit(o.ID, s, "order", ""); !errors.Is(err, ErrInvalid) {
			t.Errorf("credit %q: %v", s, err)
		}
	}
	for _, s := range []string{"0", "-1", "0.00001", "inf"} {
		if err := UpdateOrg(o.ID, o.Name, s, false); !errors.Is(err, ErrInvalid) {
			t.Errorf("factor %q: %v", s, err)
		}
	}
	if err := SetPrice(Price{Model: "acme/chat", Input: "0", Output: "1"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("zero price: %v", err)
	}
	if err := Credit(o.ID, "1", "", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing credit request ID: %v", err)
	}
	check(t, Credit(o.ID, "9223372036854.775807", "order", ""))
	if err := Credit(o.ID, "0.000001", "overflow", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("credit overflow: %v", err)
	}
	if _, err := Reserve(k.ID, "acme/chat", math.MaxInt64, 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cost overflow: %v", err)
	}
	check(t, SetPrice(Price{Model: "acme/chat", Input: "0.1", Output: "0.2", Factor: "0.0001"}))
	id, err := Reserve(k.ID, "acme/chat", 1, 1)
	check(t, err)
	if err := Settle(id, 0, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty charge: %v", err)
	}
	if err := Settle(id, 1, -1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("negative usage: %v", err)
	}
	check(t, Settle(id, 1, 1))
	if x := overview(t).Orgs[0]; x.Spent != "0.000001" || x.Balance != "9223372036854.775806" {
		t.Fatalf("rounding below 0.000001 CNY: %+v", x)
	}
}

func TestHistory(t *testing.T) {
	o, k, _ := fixture(t)
	other, err := CreateOrg("other", "")
	check(t, err)
	empty, err := HistoryPage(o.ID, "")
	check(t, err)
	if empty.Currency != "CNY" || empty.Entries == nil || len(empty.Entries) > 0 {
		t.Fatalf("empty page: %#v", empty)
	}
	for i := range 102 {
		check(t, Credit(o.ID, "1", "payment-"+strconv.Itoa(i), ""))
	}
	// Force matching timestamps at the page boundary.
	check(t, transact(write, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE ledger SET at=?", time.Now().Add(-time.Hour).UnixMicro())
		return err
	}))
	check(t, Credit(other.ID, "1", "other", ""))
	id, err := Reserve(k.ID, "acme/chat", 1, 1)
	check(t, err)
	check(t, Settle(id, 1, 1))
	hold, err := Reserve(k.ID, "acme/chat", 1, 1)
	check(t, err)
	page, err := HistoryPage(o.ID, "")
	check(t, err)
	if len(page.Entries) != 100 || page.Entries[0].ID != id || page.Entries[0].Amount != "0.000002" || page.Entries[0].OrgFactor != "1" || page.Entries[99].RequestID != "payment-3" {
		t.Fatalf("first page of %d: %v", len(page.Entries), page)
	}
	check(t, Credit(o.ID, "1", "between-pages", ""))
	next, err := HistoryPage(o.ID, page.Entries[99].ID)
	check(t, err)
	if len(next.Entries) != 3 || next.Entries[0].RequestID != "payment-2" || next.Entries[2].RequestID != "payment-0" {
		t.Fatalf("second page: %v", next)
	}
	for _, tc := range [][2]string{{"missing", ""}, {other.ID, id}, {o.ID, hold}, {o.ID, "missing"}} {
		if _, err := HistoryPage(tc[0], tc[1]); !errors.Is(err, ErrNotFound) {
			t.Errorf("unexpected cursor accepted %q: %v", tc, err)
		}
	}
}

func TestHoldAcrossProcesses(t *testing.T) {
	const childHold = "MAGPIE_BILLING_TEST_HOLD"
	if id := os.Getenv(childHold); id != "" {
		s := overview(t)
		if len(s.Holds) != 1 || s.Holds[0].ID != id {
			t.Fatal("pending reservation was not durable")
		}
		check(t, Credit(s.Holds[0].OrgID, "1", "order", ""))
		if _, err := Reserve(s.Holds[0].KeyID, "acme/chat", 1, 0); !errors.Is(err, ErrFunds) {
			t.Fatalf("second process spent held funds: %v", err)
		}
		check(t, Settle(id, 200_000, 300_000))
		return
	}
	o, k, _ := fixture(t)
	check(t, Credit(o.ID, "1", "order", ""))
	id, err := Reserve(k.ID, "acme/chat", 500_000, 500_000)
	check(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHoldAcrossProcesses$", "-test.count=1")
	child.Env = append(os.Environ(), childHold+"="+id)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("second process: %v\n%s", err, out)
	}
	s := overview(t)
	if x := s.Orgs[0]; x.Balance != "0.5" || x.Held != "0" || x.Calls != 1 || len(s.Entries) != 2 {
		t.Fatalf("second process did not settle the original hold: %+v", s)
	}
}

func TestSettlementRollback(t *testing.T) {
	o, k, _ := fixture(t)
	check(t, Credit(o.ID, "1", "order", ""))
	id, err := Reserve(k.ID, "acme/chat", 500_000, 500_000)
	check(t, err)
	// Fail the final ledger write after the org and key totals changed.
	check(t, transact(write, func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TRIGGER fail_post BEFORE UPDATE ON ledger
			BEGIN SELECT RAISE(ABORT,'simulated posting failure'); END`)
		return err
	}))
	if err := Settle(id, 1, 1); err == nil {
		t.Fatal("settled despite posting failure")
	}
	s := overview(t)
	if x := s.Orgs[0]; x.Held != "1" || x.Spent != "0" || s.Keys[0].Calls != 0 || len(s.Holds) != 1 || len(s.Entries) != 1 {
		t.Fatalf("partial settlement persisted: %+v", s)
	}
	check(t, transact(write, func(tx *sql.Tx) error {
		_, err := tx.Exec("DROP TRIGGER fail_post")
		return err
	}))
	check(t, Settle(id, 1, 1))
}

func BenchmarkBillingCall(b *testing.B) {
	o, _, secret := fixture(b)
	check(b, Credit(o.ID, "100000", "order", ""))
	// A year of archived calls does not belong on the request path.
	check(b, transact(write, func(tx *sql.Tx) error {
		_, err := tx.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<10000)
			INSERT INTO ledger(id,at,org_id,kind,amount) SELECT 'old_'||i,i,?,'released',0 FROM n`, o.ID)
		return err
	}))
	for b.Loop() {
		k, err := Authenticate(secret)
		check(b, err)
		id, err := Reserve(k.ID, "acme/chat", 1000, 1000)
		check(b, err)
		check(b, Settle(id, 500, 500))
	}
}
