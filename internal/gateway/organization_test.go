package gateway

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/billing"
	"github.com/yetone/magpie/internal/provider"
)

const orgChat = `{"model":"plan/m1","messages":[{"role":"user","content":"Hi"}],"max_tokens":100}`
const orgReply = `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"Hi!"},"finish_reason":"stop"}],"usage":{"prompt_tokens":30,"prompt_tokens_details":{"cached_tokens":12},"completion_tokens":5,"completion_tokens_details":{"reasoning_tokens":2}}}`

func orgGateway(t *testing.T, respond http.HandlerFunc) (http.Handler, billing.Org, string) {
	t.Helper()
	fresh(t)
	t.Setenv("MAGPIE_ADDR", "0.0.0.0:3425")
	up := httptest.NewServer(respond)
	t.Cleanup(up.Close)
	if err := provider.Save(provider.Provider{ID: "plan", Name: "Plan", Key: "upstream-secret", Chat: up.URL + "/v1", Models: []string{"m1", "m2"}}); err != nil {
		t.Fatal(err)
	}
	o, err := billing.CreateOrg("Team", "0.5")
	if err != nil {
		t.Fatal(err)
	}
	if err := billing.SetPrice(billing.Price{Model: "plan/m1", Input: "1", Output: "2", Factor: "3"}); err != nil {
		t.Fatal(err)
	}
	_, secret, err := billing.IssueKey(o.ID, "build")
	if err != nil {
		t.Fatal(err)
	}
	return New().Front(), o, secret
}

func TestOrganizationBillingGateway(t *testing.T) {
	var calls atomic.Int64
	h, org, secret := orgGateway(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer upstream-secret" {
			t.Error("wrong upstream authorization")
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, orgReply)
	})
	ask := func(token, body string, want int) {
		t.Helper()
		w := keyDo(h, token, "POST", "/v1/chat/completions", body)
		if w.Code != want {
			t.Fatalf("got %d, want %d: %s", w.Code, want, w.Body)
		}
	}
	ask(secret, orgChat, 402)
	if err := billing.Credit(org.ID, "1", "fund-team", ""); err != nil {
		t.Fatal(err)
	}
	ask(secret, strings.Replace(orgChat, "plan/m1", "plan/m2", 1), 403)
	ask(secret, orgChat, 200)
	_, second, err := billing.IssueKey(org.ID, "chat")
	if err != nil {
		t.Fatal(err)
	}
	ask(second, orgChat, 200)
	v, err := billing.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Orgs) != 1 || v.Orgs[0].Balance != "0.99988" || v.Orgs[0].Input != 60 || v.Orgs[0].Output != 10 || v.Orgs[0].Calls != 2 || len(v.Holds) != 0 || len(v.Keys) != 2 {
		t.Fatalf("settlement: %+v", v)
	}
	for _, key := range v.Keys {
		if key.Input != 30 || key.Output != 5 || key.Spent != "0.00006" || key.Calls != 1 {
			t.Fatalf("per key: %+v", key)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d", calls.Load())
	}
}

// Exercise Chat directly and Responses and Messages translated through it.
// Only the client sees the alias. The vendor and the ledger use their own IDs.
func TestOrganizationModelAlias(t *testing.T) {
	const alias = "team/fast"
	reply := servedBy(provider.Chat, "m1-vendor")
	h, org, key := orgGateway(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if got := modelOf(body); got != "m1" {
			t.Errorf("upstream received %q instead of m1", got)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		reply(w, r)
	})
	price := billing.Price{Model: "plan/m1", Alias: alias, Input: "1", Output: "2", Factor: "3"}
	if err := billing.SetPrice(price); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/models", "/v1/models"} {
		if ids := keyListedIDs(t, h, key, path); !slices.Equal(ids, []string{price.Model, alias}) {
			t.Fatalf("%s: %v", path, ids)
		}
	}
	if w := keyDo(h, key, "POST", "/chat/completions", strings.Replace(orgChat, price.Model, alias, 1)); w.Code != 402 {
		t.Fatalf("alias without funds: %d %s", w.Code, w.Body)
	}
	if err := billing.Credit(org.ID, "1", "fund", ""); err != nil {
		t.Fatal(err)
	}
	for _, route := range agentRoutes[:3] {
		for _, stream := range []bool{false, true} {
			body := strings.Replace(route.body, "relay/m", alias, 1)
			if stream {
				body = strings.TrimSuffix(body, "}") + `,"stream":true}`
			}
			w := keyDo(h, key, "POST", route.path, body)
			names := modelsNamed(w.Body.String(), stream)
			if w.Code != 200 || !strings.Contains(w.Body.String(), "hi") || len(names) == 0 {
				t.Fatalf("%s stream=%t: %d %s", route.name, stream, w.Code, w.Body)
			}
			for _, name := range names {
				if name != alias {
					t.Fatalf("%s stream=%t: client received model %q", route.name, stream, name)
				}
			}
		}
	}
	v, err := billing.Snapshot()
	if err != nil || len(v.Holds) > 0 || len(v.Entries) != 7 || v.Orgs[0].Calls != 6 || v.Orgs[0].Spent != "0.000084" {
		t.Fatalf("settlement %v: %+v", err, v)
	}
	for _, entry := range v.Entries {
		if entry.Kind == "charge" && (entry.Model != price.Model || entry.Input != 5 || entry.Output != 2) {
			t.Fatalf("charged wrong product or usage: %+v", entry)
		}
	}
}

func TestOrganizationAliasScope(t *testing.T) {
	// The alias is also the real name of an unpriced model on the gateway.
	// An ordinary caller must still reach that model without prepaid billing.
	h, org, key := orgGateway(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, strings.Replace(orgReply, "Hi!", modelOf(body), 1))
	})
	if err := billing.Credit(org.ID, "1", "fund", ""); err != nil {
		t.Fatal(err)
	}
	_, ordinary := newCaller(t, "ordinary")
	price := billing.Price{Model: "plan/m1", Alias: "plan/m2", Input: "1", Output: "2"}
	ask := func(token, model string, want int, text string) {
		t.Helper()
		w := keyDo(h, token, "POST", "/v1/chat/completions", strings.Replace(orgChat, price.Model, model, 1))
		if w.Code != want || !strings.Contains(w.Body.String(), text) {
			t.Fatalf("%s: %d %s", model, w.Code, w.Body)
		}
	}
	if err := billing.SetPrice(price); err != nil {
		t.Fatal(err)
	}
	ask(key, price.Model, 200, `"content":"m1"`)
	ask(key, price.Alias, 200, `"content":"m1"`)
	ask(ordinary[0], price.Alias, 200, `"content":"m2"`)
	price.Off = true
	if err := billing.SetPrice(price); err != nil {
		t.Fatal(err)
	}
	if ids := keyListedIDs(t, h, key, "/v1/models"); len(ids) != 0 {
		t.Fatalf("disabled price still offered: %v", ids)
	}
	ask(key, price.Model, 403, "model_not_priced")
	ask(key, price.Alias, 403, "model_not_priced")
	ask(ordinary[0], price.Alias, 200, `"content":"m2"`)
	v, err := billing.Snapshot()
	if err != nil || len(v.Holds) != 0 || v.Orgs[0].Calls != 2 {
		t.Fatalf("unexpected billing activity: %v %+v", err, v)
	}
}

func TestOrganizationDetailedPrices(t *testing.T) {
	h, org, key := orgGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, orgReply)
	})
	if err := billing.Credit(org.ID, "1", "fund", ""); err != nil {
		t.Fatal(err)
	}
	// The provider reports 30 input including 12 cached, and 5 output
	// including 2 reasoning. The effective multiplier is 3 × 0.5.
	for _, tc := range []struct{ cached, reasoning, amount string }{
		{"0.25", "4", "0.000053"},
		{"0", "0", "0.000036"},
		{"", "", "0.00006"},
	} {
		price := billing.Price{Model: "plan/m1", Input: "1", Output: "2", CachedInput: tc.cached, Reasoning: tc.reasoning, Factor: "3"}
		if err := billing.SetPrice(price); err != nil {
			t.Fatal(err)
		}
		w := keyDo(h, key, "POST", "/v1/chat/completions", orgChat)
		v, err := billing.Snapshot()
		if w.Code != 200 || err != nil || len(v.Holds) > 0 || len(v.Entries) < 2 {
			t.Fatalf("price %+v: %d %s, %v %+v", price, w.Code, w.Body, err, v)
		}
		e := v.Entries[0]
		if e.Amount != tc.amount || e.Input != 30 || e.Output != 5 || e.CachedTokens != 12 || e.ReasoningTokens != 2 {
			t.Fatalf("charge at %+v = %+v, want %s", price, e, tc.amount)
		}
	}
}

func TestOrganizationRestrictions(t *testing.T) {
	h, org, secret := orgGateway(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("unauthorized request reached provider")
	})
	if ids := keyListedIDs(t, h, secret, "/v1/models"); len(ids) != 1 || ids[0] != "plan/m1" {
		t.Fatalf("models: %v", ids)
	}
	for _, path := range []string{"/v1/magpie/usage", "/v1/magpie/keys", "/v1/magpie/quotas", GoroutinesPath, "/v1/responses", "/v1/realtime", "/v1/magpie/admin/", "/api/billing"} {
		if w := keyDo(h, secret, "GET", path, ""); w.Code != 403 {
			t.Errorf("GET %s: %d", path, w.Code)
		}
	}
	for _, path := range []string{"/v1/images/generations", "/v1/messages/count_tokens", "/v1/embeddings", "/v1/magpie/usage/requests", "/mcp/memory", "/v1/responses/compact", "/agent/codex/v1/responses"} {
		if w := keyDo(h, secret, "POST", path, orgChat); w.Code != 403 {
			t.Errorf("POST %s: %d", path, w.Code)
		}
	}
	for _, path := range []string{"/messages", "/v1/messages", "/responses", "/v1/responses", "/chat/completions"} {
		if w := keyDo(h, secret, "POST", path, `{"model":"plan/m1"}`); w.Code != 402 {
			t.Errorf("POST %s: %d %s", path, w.Code, w.Body)
		}
	}
	for _, body := range []string{`{"model":"plan/m1","previous_response_id":"resp-1"}`, `{"model":"plan/m1","max_tokens":0}`, `{"model":"plan/m1","max_tokens":1,"max_completion_tokens":100}`, `{"model":"plan/m1","n":2}`, `{"model":"plan/m1","tools":[{"type":"web_search"}]}`} {
		if w := keyDo(h, secret, "POST", "/chat/completions", body); w.Code != 400 {
			t.Errorf("body %s: %d", body, w.Code)
		}
	}
	localAsk := func(h http.Handler, secret string, want int) {
		t.Helper()
		r := httptest.NewRequest("GET", "http://localhost/v1/models", nil)
		r.RemoteAddr = "127.0.0.1:43123"
		r.Header.Set("x-api-key", secret)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("loopback got %d, want %d: %s", w.Code, want, w.Body)
		}
	}
	localAsk(h, secret+"invalid", 401)
	for _, prefix := range []string{"sk-magpie-org-", "sk-org-", "sk-magpie-org-admin-"} {
		localAsk(h, prefix+strings.Repeat("a", 64), 401)
		localAsk(h, prefix+"invalid", 401)
	}
	localAsk(h, "", 200)
	_, legacy := newCaller(t, "Legacy")
	localAsk(h, legacy[0], 200)
	t.Setenv("MAGPIE_BILLING_ONLY", "1")
	only := New().Front()
	localAsk(only, "", 401)
	localAsk(only, legacy[0], 401)
	localAsk(only, secret, 200)
	if err := billing.UpdateOrg(org.ID, "Team", "1", true); err != nil {
		t.Fatal(err)
	}
	localAsk(h, secret, 401)
}

func TestOrganizationStream(t *testing.T) {
	h, o, key := orgGateway(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !topGet(b, "stream_options").Get("include_usage").Bool() || bodyOutput(provider.Chat, b) != 4096 {
			t.Errorf("expected capped stream with usage, got %s", b)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sse(
			`data: {"id":"chatcmpl-test","model":"m1","choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"}}]}`,
			`data: {"id":"chatcmpl-test","model":"m1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`data: {"id":"chatcmpl-test","model":"m1","choices":[],"usage":{"prompt_tokens":14,"completion_tokens":6}}`,
			"data: [DONE]",
		))
	})
	if err := billing.Credit(o.ID, "1", "fund", ""); err != nil {
		t.Fatal(err)
	}
	w := keyDo(h, key, "POST", "/v1/chat/completions", `{"model":"plan/m1","messages":[{"role":"user","content":"Hi"}],"stream":true,"stream_options":{"include_usage":false}}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Hi") {
		t.Fatalf("stream: %d %s", w.Code, w.Body)
	}
	v, err := billing.Snapshot()
	if err != nil || len(v.Holds) > 0 || v.Orgs[0].Input != 14 || v.Orgs[0].Output != 6 || v.Orgs[0].Spent != "0.000039" {
		t.Fatalf("settlement %v: %+v", err, v)
	}
}

func TestOrganizationFailureAndMissingUsage(t *testing.T) {
	var ok atomic.Bool
	h, o, key := orgGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !ok.Load() {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"test refusal"}}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Hi!"},"finish_reason":"stop"}]}`)
	})
	if err := billing.Credit(o.ID, "1", "fund", ""); err != nil {
		t.Fatal(err)
	}
	if w := keyDo(h, key, "POST", "/v1/chat/completions", orgChat); w.Code != 400 {
		t.Fatalf("upstream error: %d %s", w.Code, w.Body)
	}
	v, err := billing.Snapshot()
	if err != nil || len(v.Holds) != 0 || v.Orgs[0].Balance != "1" {
		t.Fatalf("should release: %v %+v", err, v)
	}
	ok.Store(true)
	w := keyDo(h, key, "POST", "/v1/chat/completions", orgChat)
	v, err = billing.Snapshot()
	if w.Code != 200 || err != nil || len(v.Holds) != 1 || v.Holds[0].ID != w.Header().Get("X-Magpie-Billing-ID") || v.Orgs[0].Spent != "0" {
		t.Fatalf("missing usage: %d %s %v %+v", w.Code, w.Body, err, v)
	}
}

// Start with an upstream key that refuses the request. All three protocols
// settle the delivered answer once at the requested product's price.
func TestOrganizationRoutesAndFallback(t *testing.T) {
	got, limited := agentRelay(t)
	t.Setenv("MAGPIE_ADDR", "0.0.0.0:3425")
	t.Setenv("MAGPIE_BILLING_ONLY", "1")
	limited["sk-0"] = true
	o, err := billing.CreateOrg("Team", "1")
	if err != nil {
		t.Fatal(err)
	}
	if err := billing.SetPrice(billing.Price{Model: "relay/m", Input: "1", Output: "4", Factor: "1"}); err != nil {
		t.Fatal(err)
	}
	if err := billing.Credit(o.ID, "1", "receipt", ""); err != nil {
		t.Fatal(err)
	}
	_, secret, err := billing.IssueKey(o.ID, "builder")
	if err != nil {
		t.Fatal(err)
	}
	h := New().Front()
	for _, route := range agentRoutes[:3] {
		r := httptest.NewRequest("POST", route.path, strings.NewReader(route.body))
		r.Header.Set("x-api-key", secret)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), route.want) {
			t.Fatalf("%s: %d %s", route.name, w.Code, w.Body)
		}
	}
	if keys := got(); len(keys) != 4 || keys[0] != "sk-0" {
		t.Fatalf("attempts: %v", keys)
	}
	v, err := billing.Snapshot()
	if err != nil || len(v.Holds) > 0 || v.Orgs[0].Input != 3 || v.Orgs[0].Output != 3 || v.Orgs[0].Calls != 3 || v.Orgs[0].Spent != "0.000015" {
		t.Fatalf("settlement %v: %+v", err, v)
	}
}

func TestOrganizationInterruptedStream(t *testing.T) {
	h, o, key := orgGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sse(
			`data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"Let me look"}}],"usage":{"prompt_tokens":20,"completion_tokens":1}}`,
			`data: {"error":{"message":"Unable to reach the model provider: We're having trouble connecting to the model provider."}}`,
		))
	})
	if err := billing.Credit(o.ID, "1", "fund", ""); err != nil {
		t.Fatal(err)
	}
	w := keyDo(h, key, "POST", "/v1/chat/completions", `{"model":"plan/m1","messages":[{"role":"user","content":"Hi"}],"stream":true}`)
	if !strings.Contains(w.Body.String(), "Let me look") {
		t.Fatalf("stream: %d %s", w.Code, w.Body)
	}
	v, err := billing.Snapshot()
	if err != nil || len(v.Holds) != 1 || v.Orgs[0].Spent != "0" {
		t.Fatalf("charged a partial count or lost the hold %v: %+v", err, v)
	}
}

func TestOrganizationIsolation(t *testing.T) {
	h, org, key := orgGateway(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("unfunded or stateful request reached upstream")
	})
	if err := billing.Credit(org.ID, "1", "receipt", ""); err != nil {
		t.Fatal(err)
	}
	o, err := billing.CreateOrg("Other", "1")
	if err != nil {
		t.Fatal(err)
	}
	_, other, err := billing.IssueKey(o.ID, "build")
	if err != nil {
		t.Fatal(err)
	}
	if w := keyDo(h, other, "POST", "/v1/chat/completions", orgChat); w.Code != 402 {
		t.Fatalf("second org borrowed first org's funds: %d", w.Code)
	}
	for _, p := range []struct{ path, fields string }{
		{"/v1/responses", `"input":[{"type":"item_reference","id":"msg_1"}]`},
		{"/v1/responses", `"input":[{"role":"user","content":[{"type":"input_file","file_id":"file_1"}]}]`},
		{"/v1/messages", `"thread":{"type":"continue","previous_message_id":"msg_1"}`},
		{"/v1/messages", `"messages":[{"role":"user","content":[{"type":"tool_result","content":[{"type":"image","source":{"type":"file","file_id":"x"}}]}]}]`},
		{"/v1/chat/completions", `"messages":[{"role":"assistant","audio":{"id":"abc"}}]`},
	} {
		w := keyDo(h, key, "POST", p.path, `{"model":"plan/m1",`+p.fields+"}")
		if w.Code != 400 {
			t.Errorf("%s: got %d", p.fields, w.Code)
		}
	}
	v, err := billing.Snapshot()
	if err != nil || len(v.Holds) != 0 || len(v.Entries) != 1 {
		t.Fatalf("unexpected billing activity: %v %+v", err, v)
	}
}

func TestOrganizationSkipsPersonalAccounts(t *testing.T) {
	t.Setenv("MAGPIE_BILLING_ONLY", "1")
	r := httptest.NewRequest("POST", "/v1/messages", nil)
	r = r.WithContext(access.WithIdentity(r.Context(), access.Identity{OrganizationID: "org", KeyID: "client"}))
	who, held := accountHolds(r)
	if !held {
		t.Fatal("an organization key did not restrict the upstream accounts")
	}
	personal := candidate{p: provider.Provider{ID: "personal", Account: &provider.Account{Agent: "claude", User: "owner"}}, model: "m"}
	shared := candidate{p: provider.Provider{ID: "relay", Key: "configured"}, model: "m"}
	plan := planned{
		held:      []candidate{personal},
		capped:    []candidate{personal},
		unlisted:  []candidate{personal, shared},
		unlistedW: make([]Weighed, 2),
	}
	members := map[string]bool{"personal/m": true, "relay/m": true}
	cs, pl, denied := allowedCandidates(who, []candidate{personal, shared}, plan, members)
	if denied || len(cs) != 1 || cs[0].p.ID != shared.p.ID || len(pl.held)+len(pl.capped) != 0 ||
		len(pl.unlisted) != 1 || pl.unlisted[0].p.ID != shared.p.ID {
		t.Fatal("a personal account survived in the group's routes or fallbacks, or a configured key was lost")
	}
	if _, _, denied := allowedCandidates(who, []candidate{personal}, planned{}, members); !denied {
		t.Fatal("a group containing only a personal subscription was allowed")
	}
	codex := candidate{p: provider.Provider{ID: "codex", Account: &provider.Account{Agent: "codex", User: "owner"}}, model: "m"}
	if !accountAllowed(who, codex) {
		t.Fatal("dedicated billing gateway rejected a Codex account")
	}
	if accountAllowed(who.HeldToGroup("other", []string{"codex/different-seat"}), codex) {
		t.Fatal("organization bypassed a group's account restriction")
	}
	fake := codex
	fake.p.ID = "other"
	if accountAllowed(who, fake) {
		t.Fatal("an unrelated account was allowed by agent name alone")
	}
	t.Setenv("MAGPIE_BILLING_ONLY", "")
	if accountAllowed(who, codex) || !accountAllowed(access.Identity{}, codex) {
		t.Fatal("a personal gateway shared or disabled its own sign-in")
	}
}

func fundedOrganization(t *testing.T, model string) string {
	t.Helper()
	org, err := billing.CreateOrg("Team", "1")
	if err != nil {
		t.Fatal(err)
	}
	if err := billing.SetPrice(billing.Price{Model: model, Input: "1", Output: "1"}); err != nil {
		t.Fatal(err)
	}
	if err := billing.Credit(org.ID, "1", "receipt", ""); err != nil {
		t.Fatal(err)
	}
	_, key, err := billing.IssueKey(org.ID, "build")
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestOrganizationOutputLimit(t *testing.T) {
	fresh(t)
	t.Setenv("MAGPIE_ADDR", "0.0.0.0:3425")
	if err := provider.Save(provider.Provider{ID: "relay", Name: "Relay", Key: "fixture",
		Chat: "https://tokenhub.tencentmaas.com/plan/v3", Models: []string{"deepseek-flash"}}); err != nil {
		t.Fatal(err)
	}
	key := fundedOrganization(t, "relay/deepseek-flash")
	s := New()
	var calls atomic.Int32
	s.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		for _, field := range []string{provider.CompletionTokField, provider.MaxTokensField} {
			b, _ := provider.WithTokenField(body, field)
			if topGet(b, field).Int() != 1 {
				t.Errorf("reserved one token but sent %s", b)
			}
		}
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		io.WriteString(w, `{"error":{"message":"max_tokens must be greater than or equal to 16","type":"invalid_request_error"}}`)
		return w.Result(), nil
	})}
	h := s.Front()
	for _, fields := range []string{`"max_tokens":1,"max_completion_tokens":null`, `"max_tokens":null,"max_completion_tokens":1`} {
		w := keyDo(h, key, "POST", "/v1/chat/completions",
			`{"model":"relay/deepseek-flash","messages":[{"role":"user","content":"hi"}],`+fields+"}")
		if w.Code != 400 {
			t.Errorf("expected refusal of small limit: %d %s", w.Code, w.Body)
		}
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("expected no retries above the reserved limit, saw %d attempts", n)
	}
}

func TestOrganizationStreamTimeout(t *testing.T) {
	for _, partial := range []bool{false, true} {
		name := "before content"
		if partial {
			name = "after content"
		}
		t.Run(name, func(t *testing.T) {
			fresh(t)
			quietFast(t)
			old := translatedQuietLongest
			translatedQuietLongest = 400 * time.Millisecond
			t.Cleanup(func() { translatedQuietLongest = old })
			t.Setenv("MAGPIE_ADDR", "0.0.0.0:3425")
			part, _, _ := strings.Cut(stuckRest, "event: content_block_stop")
			quietClaude(t, stuckStart+part, !partial, 5*time.Second)
			key := fundedOrganization(t, "relay/claude-fable-5-2")
			w := keyDo(New().Front(), key, "POST", "/v1/messages",
				`{"model":"relay/claude-fable-5-2","stream":true,"max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`)
			if !strings.Contains(w.Body.String(), "sent nothing for") || strings.Contains(w.Body.String(), "answered") != partial {
				t.Fatalf("expected timeout with partial=%v: %s", partial, w.Body)
			}
			v, err := billing.Snapshot()
			if err != nil || (len(v.Holds) == 1) != partial || v.Orgs[0].Spent != "0" {
				t.Fatalf("only an interrupted answer needs reconciliation: %v %+v", err, v)
			}
		})
	}
}
