package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yetone/magpie/internal/billing"
	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/provider"
)

func TestOrganizationCodexWire(t *testing.T) {
	fresh(t)
	t.Setenv("MAGPIE_BILLING_ONLY", "1")
	p := provider.Provider{ID: "codex", Account: &provider.Account{Agent: "codex"}}
	ctx := t.Context()
	if _, err := prepareOrganizationCodex(ctx, p, nil); !errors.Is(err, billing.ErrDenied) {
		t.Fatal("no reservation on a Codex call")
	}
	const model = "unit-test-model-with-no-inferred-limit"
	key := fundedOrganization(t, model)
	k, err := billing.Authenticate(key)
	if err != nil {
		t.Fatal(err)
	}
	id, err := billing.Reserve(k.ID, model, 100, 100)
	if err != nil {
		t.Fatal(err)
	}
	withHold := func() context.Context {
		return context.WithValue(ctx, codexReservationKey{}, &codexReservation{hold: id})
	}
	body := []byte(`{"model":"unit-test-model-with-no-inferred-limit","store":true,
		"previous_response_id":"private","conversation":"private","client_metadata":{"key":"private"},
		"include":["reasoning.encrypted_content"],"prompt_cache_key":"private",
		"input":[{"type":"reasoning","encrypted_content":"private"},{"role":"user","content":"hello"}]}`)
	if out, err := prepareOrganizationCodex(withHold(), p, body); err == nil || out != nil {
		t.Fatal("unknown subscription output limit reached the wire")
	}
	if err := catalog.SaveLive(p.ID, provider.CodexBase, []catalog.Model{{ID: model, Output: 1000}}); err != nil {
		t.Fatal(err)
	}
	wire, err := prepareOrganizationCodex(withHold(), p, body)
	if err != nil || strings.Contains(string(wire), "private") || strings.Contains(string(wire), "encrypted_content") ||
		topGet(wire, "store").Raw != "false" || topGet(wire, "prompt_cache_key").String() == "" ||
		topGet(wire, "input").Get("0.content").String() != "hello" {
		t.Fatalf("Codex did not isolate the customer request: %v %s", err, wire)
	}
	if err := billing.Release(id); err != nil {
		t.Fatal(err)
	}
}

// Codex answers even a non-streaming Chat client with a Responses stream.
// The client sees its alias and the ledger bills the final event's usage.
func TestOrganizationCodexBilling(t *testing.T) {
	const model = "gpt-example"
	const alias = "team/fast"
	const output = 128_000
	var calls atomic.Int32
	var refuse atomic.Bool
	var sessions sync.Map
	codexUpstreamAt(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/backend-api/codex/responses" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil || modelOf(body) != model || !streamOf(body) || topGet(body, "store").Raw != "false" {
			t.Error("expected a stateless stream for the resolved Codex model")
		}
		if r.Header.Get("ChatGPT-Account-Id") != "acct-1" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer h.") {
			t.Error("Codex did not use its own synthetic sign-in")
		}
		session := topGet(body, "prompt_cache_key").String()
		if _, reused := sessions.LoadOrStore(session, true); reused || session == "" || strings.Contains(session, "client-session") ||
			r.Header.Get("Session-Id") != session || r.Header.Get("Thread-Id") != session {
			t.Error("Codex did not get a private session for this request")
		}
		// The subscription drops max_output_tokens. The actual prompt
		// and model's output ceiling must be covered before transmission.
		v, err := billing.Snapshot()
		if err != nil || len(v.Holds) != 1 || v.Holds[0].Input < int64(len(body)) || v.Holds[0].Output < output {
			t.Errorf("Codex request preceded its full reservation: %v, holds %+v", err, v.Holds)
		}
		if refuse.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"private account details for acct-1"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sse(
			`data: {"type":"response.created","response":{"id":"r1","model":"gpt-example","status":"in_progress","output":[]}}`,
			`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}`,
			`data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"pong"}`,
			`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"pong"}]}}`,
			`data: {"type":"response.completed","response":{"id":"r1","model":"gpt-example","status":"completed","output":[],"usage":{"input_tokens":30,"input_tokens_details":{"cached_tokens":12},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":2}}}}`))
	})
	t.Setenv("MAGPIE_ADDR", "0.0.0.0:3425")
	t.Setenv("MAGPIE_BILLING_ONLY", "1")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(catalog.SaveLive("codex", provider.CodexBase, []catalog.Model{{ID: model, Output: output}}))
	check(provider.Save(provider.Provider{ID: "codex", Models: []string{model}}))
	org, err := billing.CreateOrg("Team", "0.5")
	check(err)
	key, secret, err := billing.IssueKey(org.ID, "client")
	check(err)
	check(billing.SetPrice(billing.Price{Model: model, Alias: alias, Input: "2", CachedInput: "0.5", Output: "4", Reasoning: "6", Factor: "3"}))
	h := New().Front()
	const chat = "/v1/chat/completions"
	const prompt = `{"model":"team/fast","messages":[{"role":"user","content":"ping"}],"max_tokens":100,"prompt_cache_key":"client-session"}`
	if w := keyDo(h, secret, "POST", chat, prompt); w.Code != 402 || calls.Load() != 0 {
		t.Fatalf("unfunded request: HTTP %d, upstream calls %d", w.Code, calls.Load())
	}
	// Enough for the client's 100 tokens, too little for Codex's limit.
	check(billing.Credit(org.ID, "0.01", "small", ""))
	low := keyDo(h, secret, "POST", chat, prompt)
	if low.Code != 402 || !strings.Contains(low.Body.String(), "insufficient_balance") ||
		low.Header().Get("X-Magpie-Billing-ID") == "" || calls.Load() != 0 {
		t.Fatalf("insufficient extension: HTTP %d, upstream calls %d, %s", low.Code, calls.Load(), low.Body)
	}
	before, err := billing.Snapshot()
	check(err)
	if len(before.Holds) != 0 || len(before.Entries) != 1 || before.Orgs[0].Balance != "0.01" {
		t.Fatal("failed Codex extension did not release the initial hold")
	}
	check(billing.Credit(org.ID, "99.99", "fund", ""))
	t.Setenv("MAGPIE_BILLING_ONLY", "0")
	if w := keyDo(New().Front(), secret, "POST", chat, prompt); w.Code != 403 || calls.Load() != 0 {
		t.Fatalf("personal gateway shared Codex: HTTP %d, upstream calls %d", w.Code, calls.Load())
	}
	t.Setenv("MAGPIE_BILLING_ONLY", "1")
	for i, tc := range []struct {
		path, body string
		stream     bool
	}{
		{chat, prompt, false},
		{"/v1/responses", `{"model":"team/fast","input":"ping","stream":true,"max_output_tokens":100,"prompt_cache_key":"client-session"}`, true},
	} {
		w := keyDo(h, secret, "POST", tc.path, tc.body)
		names := modelsNamed(w.Body.String(), tc.stream)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "pong") || len(names) == 0 {
			t.Fatalf("%s: HTTP %d %s", tc.path, w.Code, w.Body)
		}
		for _, name := range names {
			if name != alias {
				t.Fatalf("%s exposed %q instead of the alias", tc.path, name)
			}
		}
		if tc.stream {
			if u := completedUsage(t, w.Body.String()); u["input_tokens"] != float64(30) || u["output_tokens"] != float64(5) {
				t.Fatalf("Responses client got wrong usage: %v", u)
			}
		} else if u := topGet(w.Body.Bytes(), "usage"); u.Get("prompt_tokens").Int() != 30 || u.Get("completion_tokens").Int() != 5 {
			t.Fatalf("Chat client got wrong usage: %s", u.Raw)
		}
		v, err := billing.Snapshot()
		check(err)
		if len(v.Holds) != 0 || len(v.Entries) != i+3 || int(calls.Load()) != i+1 {
			t.Fatalf("after %s: %d holds, %d entries, %d upstream calls", tc.path, len(v.Holds), len(v.Entries), calls.Load())
		}
		// (18*2 + 12*0.5 + 3*4 + 2*6) * 3 * 0.5 = 99 millionths.
		e := v.Entries[0]
		if e.Kind != "charge" || e.ID != w.Header().Get("X-Magpie-Billing-ID") || e.Model != model ||
			e.KeyID != key.ID || e.OrgID != org.ID || e.Input != 30 || e.Output != 5 ||
			e.CachedTokens != 12 || e.ReasoningTokens != 2 || e.Amount != "0.000099" {
			t.Fatalf("wrong %s charge: %+v", tc.path, e)
		}
	}
	// Repeat the identical Chat request: the upstream cache key must
	// still change, and a rejection before generation releases the hold.
	refuse.Store(true)
	w := keyDo(h, secret, "POST", chat, prompt)
	if w.Code != 400 || calls.Load() != 3 || strings.Contains(w.Body.String(), "acct-1") {
		t.Fatalf("Codex refusal: HTTP %d, upstream calls %d", w.Code, calls.Load())
	}
	v, err := billing.Snapshot()
	check(err)
	if len(v.Holds) != 0 || len(v.Entries) != 4 || v.Orgs[0].Balance != "99.999802" ||
		v.Keys[0].Calls != 2 || v.Keys[0].Spent != "0.000198" || v.Keys[0].Input != 60 || v.Keys[0].Output != 10 {
		t.Fatal("expected two posted Codex calls and no charge or open hold for the refusal")
	}
}
