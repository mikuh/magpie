package gui

import (
	"database/sql"
	"encoding/csv"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tidwall/gjson"
	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/billing"
	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/provider"
)

func TestOrganizationBillingTrendAssets(t *testing.T) {
	sandboxHome(t)
	app := webPageHandler(t, webHost{}, nil)
	for file, typ := range map[string]string{"trend.js": "text/javascript", "trend.css": "text/css"} {
		for _, method := range []string{"GET", "HEAD"} {
			w := httptest.NewRecorder()
			app.ServeHTTP(w, httptest.NewRequest(method, "/plugins/gateway/"+file, nil))
			if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), typ) || (w.Body.Len() > 0) != (method == "GET") {
				t.Fatalf("%s %s: status %d type %q length %d", method, file, w.Code, w.Header().Get("Content-Type"), w.Body.Len())
			}
		}
	}
}

func TestOrganizationBillingAdminOnly(t *testing.T) {
	sandboxHome(t)
	page := webPageHandler(t, webHost{}, nil)
	web := webServed("3430", onePortWebKey, "", nil, page)
	admin := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "magpie_web_3430", Value: onePortWebKey})
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		web.ServeHTTP(w, r)
	})
	org := billingRequest(t, admin, "org", `{"name":"Acme","factor":"1"}`, 200).Get("org.id").String()
	secret := billingRequest(t, admin, "key", `{"orgID":"`+org+`","name":"Sales"}`, 200).Get("secret").String()
	token := billingRequest(t, admin, "admin-rotate", `{"orgID":"`+org+`"}`, 200).Get("secret").String()
	key := onePortKey(t)
	for _, route := range []struct{ method, path string }{
		{"GET", "/billing"},
		{"GET", "/billing/history?orgID=team"},
		{"GET", "/billing/report?kind=charge"},
		{"GET", "/billing/export.csv?kind=credit"},
		{"POST", "/billing/credit"},
		{"POST", "/billing/resolve"},
		{"POST", "/billing/price"},
		{"POST", "/billing/key"},
		{"POST", "/billing/key-reveal"},
		{"POST", "/billing/admin-rotate"},
		{"POST", "/billing/admin-revoke"},
	} {
		call := func(cookie string, want int, headers ...string) {
			t.Helper()
			w := onePortCall(t, web, route.method, "/api"+route.path, "127.0.0.1:50001", "127.0.0.1:3430", cookie, headers...)
			if w.Code != want {
				t.Errorf("%s: got %d, want %d", route.path, w.Code, want)
			}
		}
		call("", 401, "Authorization", "Bearer "+key)
		call("", 401, "Authorization", "Bearer "+secret)
		call("", 401, "Authorization", "Bearer "+token)
		call(onePortWebKey, 403, "Sec-Fetch-Site", "same-site")
		call(onePortWebKey, 403, "Sec-Fetch-Dest", "iframe")
		call(onePortWebKey, 403, "Origin", "null")
		if w := adminDo(t, route.method, route.path, "{}"); w.Code != http.StatusNotFound {
			t.Errorf("gateway management API exposes %s", route.path)
		}
	}
	w := onePortCall(t, web, "GET", "/api/billing", "127.0.0.1:50001", "127.0.0.1:3430", onePortWebKey)
	if w.Code != 200 || !gjson.GetBytes(w.Body.Bytes(), "orgs").IsArray() {
		t.Fatalf("signed-in admin could not open billing: %d %s", w.Code, w.Body)
	}
}

func TestOrganizationBillingAdminToken(t *testing.T) {
	sandboxHome(t)
	h := Handler(nil, nil)
	post := func(action, body string) gjson.Result {
		t.Helper()
		return billingRequest(t, h, action, body, 200)
	}
	id := post("org", `{"name":"Acme","factor":"1"}`).Get("org.id").String()
	body := `{"orgID":"` + id + `"}`
	key := post("key", `{"orgID":"`+id+`","name":"Sales"}`).Get("secret").String()
	state := func(enabled bool, secrets ...string) {
		t.Helper()
		view := post("", "")
		if flag := view.Get("orgs.0.adminEnabled"); !flag.Exists() || flag.Bool() != enabled || view.Get("keys.#").Int() != 1 {
			t.Fatalf("expected adminEnabled=%t and one metered key", enabled)
		}
		for _, secret := range secrets {
			if strings.Contains(view.Raw, secret) {
				t.Fatal("billing overview exposed a secret")
			}
		}
	}
	state(false, key)
	rotate := func() string {
		t.Helper()
		issued := post("admin-rotate", body)
		token := issued.Get("secret").String()
		if token == "" || len(issued.Map()) != 1 {
			t.Fatal("expected only a new administrator token")
		}
		if overview, err := billing.AdminOverview(token); err != nil || overview.Org.ID != id {
			t.Fatalf("wrong administrator scope: %v", err)
		}
		if _, err := billing.Authenticate(token); !errors.Is(err, billing.ErrDenied) {
			t.Fatal("administrator token authenticated as a metered key")
		}
		return token
	}
	first := rotate()
	state(true, key, first)
	for _, action := range []string{"admin-rotate", "admin-revoke"} {
		for _, invalid := range []string{`{}`, `{"orgID":null}`, `{"orgID":""}`, `{"orgID":"` + id + `","orgID":"other"}`, `{"orgID":"` + id + `","secret":"chosen"}`} {
			billingRequest(t, h, action, invalid, 400)
		}
		billingRequest(t, h, action, `{"orgID":"missing"}`, 404)
	}
	if _, err := billing.AdminOverview(first); err != nil {
		t.Fatalf("invalid request changed the administrator token: %v", err)
	}
	second := rotate()
	if _, err := billing.AdminOverview(first); !errors.Is(err, billing.ErrDenied) {
		t.Fatal("old token still allowed sign-in after rotation")
	}
	state(true, key, first, second)
	if revoked := post("admin-revoke", body); !revoked.Get("ok").Bool() || len(revoked.Map()) != 1 {
		t.Fatal("expected a revocation acknowledgement only")
	}
	if _, err := billing.AdminOverview(second); !errors.Is(err, billing.ErrDenied) {
		t.Fatal("revoked token still allowed sign-in")
	}
	if _, err := billing.Authenticate(key); err != nil {
		t.Fatalf("administrator token changes affected a metered key: %v", err)
	}
	state(false, key, first, second)
}

func billingRequest(t *testing.T, h http.Handler, action, body string, want int) gjson.Result {
	t.Helper()
	method, path := "GET", "/api/billing"
	if action != "" {
		path += "/" + action
	}
	if body != "" {
		method = "POST"
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != want || !gjson.ValidBytes(w.Body.Bytes()) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%s %s: got %d, want %d and uncached JSON", method, path, w.Code, want)
	}
	return gjson.Parse(w.Body.String())
}

func TestOrganizationBillingKeyReveal(t *testing.T) {
	sandboxHome(t)
	path := filepath.Join(t.TempDir(), "billing.key")
	if err := os.WriteFile(path, []byte(strings.Repeat("ab", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAGPIE_BILLING_KEY_FILE", path)
	h := Handler(nil, nil)
	post := func(action, body string) gjson.Result {
		t.Helper()
		return billingRequest(t, h, action, body, 200)
	}
	for _, name := range []string{"Sales", "Development"} {
		org := post("org", `{"name":"`+name+`","factor":"1"}`).Get("org.id").String()
		issued := post("key", `{"orgID":"`+org+`","name":"Build"}`)
		id, secret := issued.Get("key.id").String(), issued.Get("secret").String()
		body := `{"id":"` + id + `"}`
		revealed := post("key-reveal", body)
		if secret == "" || len(revealed.Map()) != 1 || revealed.Get("secret").String() != secret {
			t.Fatal("platform reveal did not return exactly the issued secret")
		}
		view := post("", "")
		key := view.Get(`keys.#(id=="` + id + `")`)
		if strings.Contains(view.Raw, secret) || key.Get("secret").Exists() || !key.Get("copyable").Bool() || key.Get("masked").String() == "" {
			t.Fatal("platform key list must show only the mask and copy availability")
		}
		billingRequest(t, h, "key-reveal?orgID="+org, body, 400)
		for _, bad := range []string{`{}`, `{"id":null}`, `{"id":""}`, `{"id":42}`, body + body, `{"id":"` + id + `","id":"other"}`, `{"id":"` + id + `","orgID":"` + org + `"}`} {
			billingRequest(t, h, "key-reveal", bad, 400)
		}
		r := httptest.NewRequest("POST", "/api/billing/key-reveal", strings.NewReader(body))
		r.Header.Set("Content-Type", "text/plain")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 400 || strings.Contains(w.Body.String(), secret) {
			t.Fatal("accepted a non-JSON key reveal")
		}
	}
	if got := billingRequest(t, h, "key-reveal", `{"id":"missing"}`, 404); got.Get("code").String() != "billing_not_found" || got.Get("secret").Exists() {
		t.Fatal("missing key returned an unexpected error")
	}
}

func TestOrganizationBillingHistory(t *testing.T) {
	sandboxHome(t)
	h := Handler(nil, nil)
	add := func(name string) string {
		t.Helper()
		r := billingRequest(t, h, "org", `{"name":"`+name+`","factor":"1"}`, 200)
		return r.Get("org.id").String()
	}
	credit := func(org, request string) {
		t.Helper()
		billingRequest(t, h, "credit", `{"currency":"CNY","orgID":"`+org+`","amount":"3","requestID":"`+request+`"}`, 200)
	}
	first, other := add("Acme"), add("Example")
	credit(first, "first")
	credit(other, "second")
	credit(first, "third")
	history := "history?orgID=" + first
	page := billingRequest(t, h, history, "", 200)
	if page.Get("currency").String() != "CNY" || page.Get("entries.#").Int() != 2 || page.Get("entries.0.requestID").String() != "third" {
		t.Fatalf("wrong organization history: %v", page)
	}
	cursor := "&beforeID=" + page.Get("entries.0.id").String()
	page = billingRequest(t, h, history+cursor, "", 200)
	if page.Get("currency").String() != "CNY" || page.Get("entries.#").Int() != 1 || page.Get("entries.0.requestID").String() != "first" {
		t.Fatalf("history cursor repeated or skipped a credit: %v", page)
	}
	billingRequest(t, h, "history?orgID="+other+cursor, "", 404)
	billingRequest(t, h, history+"&orgID="+other, "", 400)
	billingRequest(t, h, "history", "", 400)
}

func TestOrganizationBillingRoutes(t *testing.T) {
	sandboxHome(t)
	h := Handler(nil, nil)
	post := func(action, body string, want int) gjson.Result {
		t.Helper()
		return billingRequest(t, h, action, body, want)
	}
	org := post("org", `{"name":"Acme","factor":"0.8","off":false}`, 200).Get("org.id").String()
	post("org", `{"name":"Acme","factor":"2"}`, 409)
	post("price", `{"currency":"CNY","model":"relay/m","input":"1.2","output":"2.5","factor":"1.25","off":false}`, 200)
	credit := `{"currency":"CNY","orgID":"` + org + `","amount":"12.000005","requestID":"receipt-01","note":"Bank transfer"}`
	post("credit", credit, 200)
	post("credit", credit, 200)
	post("credit", strings.Replace(credit, "12.000005", "13", 1), 409)
	issue := post("key", `{"orgID":"`+org+`","name":"Finance"}`, 200)
	id, secret := issue.Get("key.id").String(), issue.Get("secret").String()
	if k, err := billing.Authenticate(secret); err != nil || id == "" || k.ID != id || k.OrgID != org {
		t.Fatalf("issued key did not authenticate for its organization: %v", err)
	}
	hold, err := billing.Reserve(id, "relay/m", 1_000_000, 200_000)
	if err != nil {
		t.Fatal(err)
	}
	post("resolve", `{"id":"`+hold+`","input":0,"output":0}`, 409)
	post("key-state", `{"id":"`+id+`","off":true}`, 200)
	if _, err := billing.Authenticate(secret); !errors.Is(err, billing.ErrDenied) {
		t.Fatal("disabled key still works")
	}
	post("key-state", `{"id":"`+id+`","off":false}`, 200)
	if _, err := billing.Authenticate(secret); err != nil {
		t.Fatal(err)
	}
	post("org", `{"id":"`+org+`","name":"Acme Ltd","factor":"1","off":true}`, 200)
	if _, err := billing.Authenticate(secret); !errors.Is(err, billing.ErrDenied) {
		t.Fatal("disabled organization still works")
	}
	if err := billing.Settle(hold, 1_000_000, 200_000); err != nil {
		t.Fatal(err)
	}
	view := billingRequest(t, h, "", "", 200)
	if strings.Contains(view.Raw, secret) || view.Get("keys.0.secret").Exists() {
		t.Fatal("billing overview leaked a secret")
	}
	for path, want := range map[string]string{
		"currency": "CNY",
		"orgs.#":   "1", "orgs.0.name": "Acme Ltd", "orgs.0.off": "true", "orgs.0.balance": "10.300005",
		"orgs.0.input": "1000000", "orgs.0.output": "200000", "orgs.0.spent": "1.7", "orgs.0.calls": "1",
		"keys.0.orgID": org, "keys.0.id": id, "keys.0.input": "1000000", "keys.0.output": "200000",
		"keys.0.spent": "1.7", "keys.0.calls": "1", "prices.0.model": "relay/m", "prices.0.factor": "1.25",
		"entries.#": "2", `entries.#(kind=="credit").note`: "Bank transfer", "holds.#": "0",
	} {
		if got := view.Get(path).String(); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
}

func TestOrganizationBillingCurrency(t *testing.T) {
	sandboxHome(t)
	h := Handler(nil, nil)
	initial := billingRequest(t, h, "", "", 200)
	if got := initial.Get("currency").String(); got != "CNY" {
		t.Fatalf("new ledger currency = %q, want CNY", got)
	}
	if got := initial.Get("backend").String(); got != "sqlite" {
		t.Fatalf("new local ledger backend = %q, want sqlite", got)
	}
	org := billingRequest(t, h, "org", `{"name":"Acme","factor":"1"}`, 200).Get("org.id").String()
	billingRequest(t, h, "price", `{"currency":"CNY","model":"relay/m","input":"1","output":"2","factor":"1","off":false}`, 200)
	// An old form can omit the currency or still show a different ledger's
	// currency. Neither may change the balance or overwrite the CNY price.
	for action, fields := range map[string]string{
		"credit": `"orgID":"` + org + `","amount":"7.000001","requestID":"receipt"`,
		"price":  `"model":"relay/m","input":"7","output":"14","factor":"1","off":false`,
	} {
		for _, prefix := range []string{"", `"currency":null,`, `"currency":"",`, `"currency":"EUR",`, `"currency":"cny",`, `"currency":"CNY","currency":"CNY",`} {
			billingRequest(t, h, action, "{"+prefix+fields+"}", 400)
		}
		reply := billingRequest(t, h, action, `{"currency":"USD",`+fields+"}", 409)
		if reply.Get("code").String() != "billing_conflict" {
			t.Fatalf("%s currency mismatch: %s", action, reply.Raw)
		}
	}
	view := billingRequest(t, h, "", "", 200)
	if view.Get("currency").String() != "CNY" || view.Get("orgs.0.balance").String() != "0" || view.Get("entries.#").Int() != 0 ||
		view.Get("prices.0.input").String() != "1" || view.Get("prices.0.output").String() != "2" {
		t.Fatalf("rejected currency changed ledger: %s", view.Raw)
	}
}

func TestOrganizationBillingRejectsAmbiguousWrites(t *testing.T) {
	sandboxHome(t)
	h := Handler(nil, nil)
	org := billingRequest(t, h, "org", `{"name":"Acme","factor":"1"}`, 200).Get("org.id").String()
	for _, fields := range []string{
		`"amount":"5"`, `"amount":5,"requestID":"a"`, `"amount":"-1","requestID":"b"`,
		`"amount":"0.0000001","requestID":"c"`, `"amount":"1","amount":"2","requestID":"d"`,
		`"amount":"1","requestID":"e","amountUSD":"1"`, `"amount":"1","requestID":"f"}{`,
		`"amount":"1","requestID":"g","note":"` + strings.Repeat("x", 8192) + `"`,
	} {
		billingRequest(t, h, "credit", `{"currency":"CNY","orgID":"`+org+`",`+fields+`}`, 400)
	}
	billingRequest(t, h, "key-state", `{"id":"key"}`, 400)
	billingRequest(t, h, "price", `{"currency":"CNY","model":"relay/m","input":"1","output":"2","factor":"1","off":null}`, 400)
	billingRequest(t, h, "resolve", `{"id":"tx","input":0}`, 400)
	billingRequest(t, h, "resolve", `{"id":"tx","input":0,"output":null}`, 400)
	billingRequest(t, h, "resolve", `{"id":"tx","input":0,"output":0}`, 404)
	billingRequest(t, h, "org", `{"id":null,"name":"Duplicate","factor":"1"}`, 400)
	view := billingRequest(t, h, "", "", 200)
	if view.Get("orgs.#").Int() != 1 || view.Get("orgs.0.balance").String() != "0" || view.Get("entries.#").Int() != 0 {
		t.Fatal("a rejected write changed the ledger")
	}
}

func TestOrganizationBillingUnreadable(t *testing.T) {
	sandboxHome(t)
	if err := os.MkdirAll(filepath.Join(appdir.Config(), "billing.db"), 0700); err != nil {
		t.Fatal(err)
	}
	h := Handler(nil, nil)
	for action, body := range map[string]string{"": "", "org": `{"name":"Private","factor":"1"}`} {
		reply := billingRequest(t, h, action, body, 503)
		if reply.Get("code").String() != "billing_unavailable" || strings.Contains(reply.Raw, "billing.db") || strings.Contains(reply.Raw, "Private") {
			t.Fatal("database failure leaked internal details or returned an empty ledger")
		}
	}
}

// Exercise the browser admin and the metered gateway served on one port.
// Keep the first call in flight while a second key tries to spend its hold.
func TestOrganizationBillingWebToGateway(t *testing.T) {
	onePortHome(t)
	t.Setenv("MAGPIE_BILLING_ONLY", "1")
	t.Setenv("MAGPIE_ADDR", "0.0.0.0:3425")
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":30,"completion_tokens":10}}`)
	}))
	t.Cleanup(up.Close)
	if err := provider.Save(provider.Provider{ID: "billrelay", Name: "Relay", Chat: up.URL + "/v1", Key: "upstream", Models: []string{"m"}}); err != nil {
		t.Fatal(err)
	}
	g := gateway.New()
	old := served.Swap(g)
	t.Cleanup(func() { served.Store(old) })
	h := webServed("3430", onePortWebKey, "", nil, webPageHandler(t, webHost{}, g))
	admin := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "magpie_web_3430", Value: onePortWebKey})
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		h.ServeHTTP(w, r)
	})
	post := func(action, body string) gjson.Result { return billingRequest(t, admin, action, body, 200) }
	id := post("org", `{"name":"Engineering","factor":"1"}`).Get("org.id").String()
	post("price", `{"currency":"CNY","model":"billrelay/m","input":"1","output":"1","factor":"1","off":false}`)
	post("credit", `{"currency":"CNY","orgID":"`+id+`","amount":"0.00025","requestID":"deposit-1"}`)
	token := post("admin-rotate", `{"orgID":"`+id+`"}`).Get("secret").String()
	portal := func(method, endpoint, body string) gjson.Result {
		t.Helper()
		r := httptest.NewRequest(method, "/organization/api/"+endpoint, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("portal %s: %d", endpoint, w.Code)
		}
		return gjson.ParseBytes(w.Body.Bytes())
	}
	// The shared web port forwards the portal to the gateway. Even
	// the platform's signed-in session needs a portal credential.
	for _, route := range []struct {
		path string
		want int
	}{{"/organization/", 200}, {"/organization/api/overview", 401}} {
		r := httptest.NewRequest("GET", route.path, nil)
		w := httptest.NewRecorder()
		admin.ServeHTTP(w, r)
		if w.Code != route.want {
			t.Fatalf("%s with platform session: %d", route.path, w.Code)
		}
	}
	a := post("key", `{"orgID":"`+id+`","name":"A"}`).Get("secret").String()
	b := portal("POST", "key", `{"name":"B"}`).Get("secret").String()
	ask := func(secret string) int {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"billrelay/m","messages":[{"role":"user","content":"Hi"}],"max_tokens":100}`))
		r.Header.Set("Authorization", "Bearer "+secret)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	done := make(chan int, 1)
	go func() { done <- ask(a); close(done) }()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
		<-done
	}()
	select {
	case <-started:
	case code := <-done:
		t.Fatalf("first call returned %d before reaching upstream", code)
	case <-time.After(30 * time.Second):
		t.Fatal("upstream not reached")
	}
	if code := ask(b); code != 402 {
		t.Fatalf("second key spent reserved balance: %d", code)
	}
	if n := post("", "").Get("holds.#").Int(); n != 1 {
		t.Fatalf("holds in flight: %d", n)
	}
	close(release)
	if code := <-done; code != 200 {
		t.Fatalf("first call: %d", code)
	}
	if code := ask(b); code != 200 {
		t.Fatalf("second key after settlement: %d", code)
	}
	report := portal("GET", "history", "")
	if report.Get("totals.credited").String() != "0.00025" || report.Get("totals.spent").String() != "0.00008" || report.Get("totals.input").Int() != 60 || report.Get("entries.#").Int() != 3 {
		t.Fatalf("organization report: %s", report.Raw)
	}
	view := post("", "")
	if view.Get("currency").String() != "CNY" || calls.Load() != 2 || view.Get("holds.#").Int() != 0 || view.Get("orgs.0.balance").String() != "0.00017" || view.Get("orgs.0.input").Int() != 60 || view.Get("keys.0.output").Int() != 10 || view.Get("keys.1.spent").String() != "0.00004" {
		t.Fatalf("after two calls: %s", view.Raw)
	}
}

func TestOrganizationBillingReports(t *testing.T) {
	sandboxHome(t)
	h := Handler(nil, nil)
	get := func(path string, status int) gjson.Result {
		t.Helper()
		return billingRequest(t, h, path, "", status)
	}
	for _, path := range []string{"report", "export.csv"} {
		for _, q := range []string{"", "kind=hold", "kind=charge&kind=credit", "kind=credit&keyID=x", "kind=charge&orgID=x&orgID=", "kind=credit&other=1", "kind=charge&to=", "kind=credit&from=2023-02-29", "kind=charge&keyID=%zz"} {
			if get(path+"?"+q, 400).Get("code").String() != "billing_invalid" {
				t.Errorf("accepted bad filter %s?%s", path, q)
			}
		}
	}
	get("export.csv?kind=charge&beforeID=cursor", 400)
	empty := get("report?kind=charge", 200)
	if empty.Get("daily").Raw != "[]" || empty.Get("monthly").Raw != "[]" {
		t.Fatalf("missing empty trends: %s", empty.Raw)
	}
	if empty.Get("entries").Raw != "[]" || empty.Get("currency").String() != "CNY" || empty.Get("totals.count").Raw != "0" || empty.Get("totals.spent").String() != "0" || empty.Get("totals.credited").String() != "0" || empty.Get("more").Raw != "false" {
		t.Fatalf("empty report: %s", empty.Raw)
	}
	first := billingRequest(t, h, "org", `{"name":"@团队","factor":"1"}`, 200).Get("org.id").String()
	other := billingRequest(t, h, "org", `{"name":"Other","factor":"1"}`, 200).Get("org.id").String()
	for _, id := range []string{first, other} {
		billingRequest(t, h, "credit", `{"currency":"CNY","orgID":"`+id+`","amount":"1.5","requestID":"private-`+id+`","note":" =1+2"}`, 200)
	}
	page := get("report?kind=credit&orgID=", 200)
	if page.Get("daily").Exists() || page.Get("monthly").Exists() {
		t.Fatal("credit report included usage trends")
	}
	if page.Get("totals.count").Int() != 2 || page.Get("totals.credited").String() != "3" || page.Get("entries.#").Int() != 2 || strings.Contains(page.Raw, "private-") {
		t.Fatalf("wrong platform report: %s", page.Raw)
	}
	scoped := get("report?kind=credit&orgID="+first, 200)
	if scoped.Get("entries.0.orgName").String() != "@团队" || scoped.Get("totals.count").Int() != 1 || scoped.Get("totals.credited").String() != "1.5" {
		t.Fatalf("wrong organization report: %s", scoped.Raw)
	}
	get("report?kind=credit&orgID="+other+"&beforeID="+scoped.Get("entries.0.id").String(), 404)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/billing/export.csv?kind=credit&orgID="+first, nil))
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/csv; charset=utf-8" || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment;") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("download: %d %v", w.Code, w.Header())
	}
	raw := w.Body.String()
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(raw, "\ufeff"))).ReadAll()
	if err != nil || len(rows) != 2 || !strings.HasPrefix(raw, "\ufeff") || strings.Contains(raw, "private-") || strings.Contains(raw, other) {
		t.Fatalf("unexpected CSV contents: %v, %d rows", err, len(rows))
	}
	row := map[string]string{}
	for i, key := range rows[0] {
		row[key] = rows[1][i]
	}
	if row["组织 ID"] != first || row["组织名称"] != "'@团队" || row["充值金额"] != "1.5" || row["备注"] != "' =1+2" {
		t.Fatalf("wrong or unsafe CSV fields: %v", row)
	}
}

func TestOrganizationBillingPriceAlias(t *testing.T) {
	sandboxHome(t)
	h := Handler(nil, nil)
	save := func(model, extra string, want int) {
		t.Helper()
		body := `{"currency":"CNY","model":"` + model + `","input":"1","output":"2","factor":"1","off":false` + extra + `}`
		billingRequest(t, h, "price", body, want)
	}
	alias := func(want string) {
		t.Helper()
		got := billingRequest(t, h, "", "", 200).Get("prices.0.alias")
		if !got.Exists() || got.String() != want {
			t.Fatalf("listed alias = %q, want %q", got.Raw, want)
		}
	}
	save("relay/m", `,"alias":"short:v1"`, 200)
	alias("short:v1")
	save("relay/m", "", 200)
	alias("short:v1")
	save("short:v1", "", 409)
	save("relay/n", `,"alias":"short:v1"`, 409)
	for _, bad := range []string{`null`, `true`, `"bad alias"`, `"a","alias":"b"`} {
		save("relay/m", `,"alias":`+bad, 400)
	}
	alias("short:v1")
	save("relay/m", `,"alias":""`, 200)
	alias("")
	save("short:v1", "", 200)
	save("relay/m", `,"alias":"short:v1"`, 409)
}

func TestOrganizationBillingOptionalRates(t *testing.T) {
	sandboxHome(t)
	h := Handler(nil, nil)
	save := func(extra string, want int) {
		t.Helper()
		body := `{"currency":"CNY","model":"relay/m","input":"1","output":"2","factor":"1","off":false` + extra + `}`
		billingRequest(t, h, "price", body, want)
	}
	wantRates := func(cached, reasoning string) {
		t.Helper()
		price := billingRequest(t, h, "", "", 200).Get("prices.0")
		for field, want := range map[string]string{"cachedInput": cached, "reasoning": reasoning, "alias": "short"} {
			if got := price.Get(field); got.Type != gjson.String || got.String() != want {
				t.Fatalf("%s = %q, want %q", field, got.Raw, want)
			}
		}
	}
	save(`,"alias":"short"`, 200)
	wantRates("", "")
	save(`,"cachedInput":"0","reasoning":"0.000001"`, 200)
	save("", 200)
	wantRates("0", "0.000001")
	save(`,"reasoning":"0.000000"`, 200)
	wantRates("0", "0")
	save(`,"cachedInput":"0.25"`, 200)
	save(`,"reasoning":""`, 200)
	wantRates("0.25", "")
	for _, field := range []string{"cachedInput", "reasoning"} {
		for _, bad := range []string{`null`, `0`, `"-1"`, `"0.0000001"`, `" "`, `"1e3"`, `"0","` + field + `":"1"`} {
			save(`,"`+field+`":`+bad, 400)
		}
	}
	wantRates("0.25", "")
	save(`,"cachedInput":""`, 200)
	wantRates("", "")
}

func TestOrganizationBillingResolveUsage(t *testing.T) {
	sandboxHome(t)
	h := Handler(nil, nil)
	post := func(action, body string) gjson.Result {
		t.Helper()
		return billingRequest(t, h, action, body, 200)
	}
	org := post("org", `{"name":"Team","factor":"1"}`).Get("org.id").String()
	key := post("key", `{"orgID":"`+org+`","name":"Build"}`).Get("key.id").String()
	post("credit", `{"orgID":"`+org+`","amount":"1","currency":"CNY","requestID":"first"}`)
	post("price", `{"model":"plan/m","factor":"1","currency":"CNY","input":"1","output":"2","cachedInput":"0","reasoning":"4","off":false}`)
	id, err := billing.Reserve(key, "plan/m", 10, 4)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(appdir.Config(), "billing.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE ledger SET at=1 WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	body := `{"id":"` + id + `","input":10,"output":4`
	for _, extra := range []string{"", `,"cachedTokens":0`, `,"reasoningTokens":0`, `,"cachedTokens":null,"reasoningTokens":1`, `,"cachedTokens":2,"reasoningTokens":"1"`, `,"cachedTokens":2,"cachedTokens":3,"reasoningTokens":1`, `,"cachedTokens":11,"reasoningTokens":1`, `,"cachedTokens":2,"reasoningTokens":5`} {
		billingRequest(t, h, "resolve", body+extra+"}", 400)
	}
	post("resolve", body+`,"cachedTokens":6,"reasoningTokens":1}`)
	view := post("", "")
	// Four regular input, six free cache hits, three output and one reasoning.
	if view.Get("orgs.0.spent").String() != "0.000014" || view.Get("holds.#").Int() != 0 || view.Get("entries.0.cachedTokens").Int() != 6 || view.Get("entries.0.reasoningTokens").Int() != 1 {
		t.Fatal("reconciliation lost the token breakdown or charged the wrong amount")
	}
}
