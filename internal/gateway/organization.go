package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/billing"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/usage"
)

// A dedicated deployment can require organization keys even on loopback,
// where a local reverse proxy otherwise looks like a trusted desktop client.
func billingOnly() bool {
	v := os.Getenv("MAGPIE_BILLING_ONLY")
	return v != "" && v != "0"
}

func organizationCaller(r *http.Request) bool {
	return access.Caller(r.Context()).OrganizationID != ""
}

func orgSecret(r *http.Request) string {
	for _, k := range callerKeys(r) {
		if billing.HasKeyPrefix(k) {
			return k
		}
	}
	return ""
}

// enabledClientKey is for the origin and Host checks only. Ordinary keys
// and organization credentials have disjoint privileges.
func enabledClientKey(secret string) bool {
	if billing.HasKeyPrefix(secret) {
		_, err := billing.Authenticate(secret)
		return err == nil
	}
	_, ok := access.Authenticate(secret)
	return ok
}

func identifyOrganization(w http.ResponseWriter, r *http.Request, secret string) (*http.Request, bool) {
	k, err := billing.Authenticate(secret)
	if err != nil {
		if errors.Is(err, billing.ErrDenied) && !local(r) {
			if over, retry := tooManyAuthFails(); over {
				w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
				writeError(w, provider.Chat, 429, "too many failed authentications")
				return r, false
			}
		}
		orgError(w, protoOfPath(r.URL.Path), err)
		return r, false
	}

	// Do not forward the key, a local agent identity, session, routing
	// overrides or another magpie's metadata to a shared upstream.
	ctx := access.WithIdentity(r.Context(), access.Identity{KeyID: k.ID, KeyName: k.Name, OrganizationID: k.OrgID, MCP: []string{access.NoMCP}})
	u := *r.URL
	u.RawQuery = ""
	r = r.WithContext(ctx)
	r.URL, r.RequestURI = &u, u.RequestURI()
	headers := make(http.Header)
	// Keep browser headers for corsGuard. Organization calls are always
	// external, even after discarding forwarding headers.
	for _, name := range []string{"Content-Type", "Content-Encoding", "Accept", "Anthropic-Version", "Origin", "Sec-Fetch-Site", "Sec-Fetch-Mode"} {
		if value := r.Header.Get(name); value != "" {
			headers.Set(name, value)
		}
	}
	headers.Set("User-Agent", "organization-client")
	headers.Set("Authorization", "Bearer "+Token)
	r.Header = headers
	return r, true
}

func organizationGuard(mux *routeMux, next http.Handler) http.Handler {
	only := billingOnly()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !organizationCaller(r) {
			// The local health probe and ServedBy use the root route.
			if only && !(r.Method == http.MethodGet && r.URL.Path == "/" && local(r)) {
				orgError(w, protoOfPath(r.URL.Path), billing.ErrDenied)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		_, pattern := mux.Handler(r)
		switch pattern {
		case "GET /v1/models", "GET /models":
			models, err := billing.ActiveModels()
			if err != nil {
				orgError(w, provider.Chat, err)
				return
			}
			data := make([]map[string]string, 0, len(models))
			for _, id := range models {
				data = append(data, map[string]string{"id": id, "object": "model", "owned_by": "magpie"})
			}
			writeJSON(w, 200, map[string]any{"object": "list", "data": data})
		case "POST /v1/chat/completions", "POST /chat/completions",
			"POST /v1/messages", "POST /messages", "POST /v1/responses", "POST /responses":
			if pathAgent(r) != "" {
				writeError(w, provider.Chat, 403, "organization keys cannot select a local agent")
				return
			}
			next.ServeHTTP(w, r)
		default:
			writeError(w, provider.Chat, 403, "this endpoint is unavailable to organization keys")
		}
	})
}

func orgError(w http.ResponseWriter, from provider.Protocol, err error) int {
	w.Header().Set("X-Should-Retry", "false")
	switch {
	case errors.Is(err, billing.ErrDenied):
		return writeErrorSaid(w, from, 401, "an active organization API key is required", "invalid_api_key", nil)
	case errors.Is(err, billing.ErrFunds):
		return writeErrorSaid(w, from, 402, "insufficient organization balance for this request and its output limit", "insufficient_balance", nil)
	case errors.Is(err, billing.ErrUnpriced):
		return writeErrorSaid(w, from, 403, "no active price for the requested model", "model_not_priced", nil)
	case errors.Is(err, billing.ErrInvalid):
		return writeError(w, from, 400, "this request is outside the billing limits")
	default:
		log.Printf("organization billing unavailable: %v", err)
		return writeError(w, from, 503, "organization billing is temporarily unavailable")
	}
}

// Use the decompressed request size as a conservative prompt allowance.
// Keep the output cap sent upstream in step with the amount reserved.
const orgDefaultOutput = 4096

func (s *Server) organizationTurn(w http.ResponseWriter, r *http.Request, from provider.Protocol) {
	body, ok := s.readRequestBody(w, r, from, min(s.bodyLimitOf(), 16<<20))
	if !ok {
		return
	}
	if from == provider.Anthropic && namesThread(body) {
		refuseThread(w)
		return
	}
	body, model, output, err := organizationBody(from, body)
	if err != nil {
		writeError(w, from, 400, err.Error())
		return
	}
	noteAsked(r.Context(), model)
	id, product, err := billing.ReserveModel(access.Caller(r.Context()).KeyID, model, int64(len(body)), output)
	if err != nil {
		orgError(w, from, err)
		return
	}
	w.Header().Set("X-Magpie-Billing-ID", id)
	charge := orgCharge{hold: id, limit: int(output)}
	if product != model {
		// The alias belongs to the price schedule. Apply the same gateway
		// normalization as a direct request for its target before routing.
		real, err := validateModel(product)
		if err != nil {
			if err := billing.Release(id); err != nil {
				log.Printf("organization reservation %s needs reconciliation: %v", id, err)
			}
			orgError(w, from, billing.ErrUnpriced)
			return
		}
		charge.alias = model
		body = rewriteModel(body, real)
	}
	// Intentionally leave the hold open on panic. Never release money
	// when we don't know how much the upstream already generated.
	s.serveWithMiddleware(w, agentTurn(r), from, body, body, &charge)
	if err := charge.finish(id); err != nil {
		log.Printf("organization reservation %s needs reconciliation: %v", id, err)
	}
}

// Decode and re-encode once to prevent duplicate JSON fields from telling
// the billing check and the upstream different models or token limits.
func organizationBody(from provider.Protocol, body []byte) ([]byte, string, int64, error) {
	bad := func(msg string) ([]byte, string, int64, error) { return nil, "", 0, errors.New(msg) }
	var fields map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if dec.Decode(&fields) != nil || fields == nil || dec.Decode(new(any)) != io.EOF {
		return bad("expected a JSON object")
	}
	// Never send a vendor-specific routing override, session reference
	// or hosted tool to another tenant's shared provider account.
	for k := range fields {
		switch k {
		case "model", "messages", "system", "input", "instructions", "tools", "tool_choice", "functions",
			"function_call", "parallel_tool_calls", "stream", "stream_options", "n", "store",
			"max_tokens", "max_output_tokens", "max_completion_tokens", "temperature", "top_p", "top_k",
			"stop", "stop_sequences", "frequency_penalty", "presence_penalty", "logprobs", "top_logprobs",
			"logit_bias", "seed", "response_format", "text", "reasoning", "reasoning_effort", "thinking",
			"output_config", "output_format", "cache_control", "verbosity":
		case "user", "metadata", "prompt_cache_key", "prompt_cache_retention", "safety_identifier":
			delete(fields, k)
		default:
			if fields[k] != nil && fields[k] != false {
				return bad("unsupported field for stateless organization calls: " + k)
			}
			delete(fields, k)
		}
	}
	for _, name := range []string{"messages", "input", "system", "instructions"} {
		if !orgText(fields[name], 0) {
			return bad("organization calls support inline text and client-side functions only")
		}
	}
	product, _ := fields["model"].(string)
	product = strings.TrimSpace(product)
	model, err := validateModel(product)
	if err != nil {
		return nil, "", 0, err
	}
	fields["model"] = model
	if n := fields["n"]; n != nil && n != json.Number("1") {
		return bad("organization calls require a single completion")
	}
	if v := fields["tools"]; v != nil {
		tools, ok := v.([]any)
		if !ok {
			return bad("invalid tools")
		}
		for _, val := range tools {
			t, ok := val.(map[string]any)
			if !ok || t["type"] != "function" && !(from == provider.Anthropic && (t["type"] == nil || t["type"] == "custom")) {
				return bad("organization calls support client-side function tools only")
			}
		}
	}
	key := "max_tokens"
	switch from {
	case provider.Responses:
		key = "max_output_tokens"
		fields["store"] = false
	case provider.Chat:
		if fields["max_completion_tokens"] != nil {
			key = "max_completion_tokens"
		}
		if fields["stream"] == true {
			opts, _ := fields["stream_options"].(map[string]any)
			if opts == nil {
				opts = map[string]any{}
			}
			opts["include_usage"] = true
			fields["stream_options"] = opts
		}
		if fields["store"] != nil {
			fields["store"] = false
		}
	}
	for _, other := range []string{"max_tokens", "max_output_tokens", "max_completion_tokens"} {
		if other == key {
			continue
		}
		if fields[other] != nil {
			return bad("use only " + key + " for the output limit")
		}
		// A vendor can rename the token field. A competing JSON null
		// must not replace the limit when it does (WithTokenField).
		delete(fields, other)
	}
	output := int64(orgDefaultOutput)
	if v := fields[key]; v != nil {
		n, _ := v.(json.Number)
		output, err = n.Int64()
		if err != nil || output <= 0 || output > math.MaxInt32 {
			return bad("invalid " + key)
		}
	}
	fields[key] = output
	out, err := json.Marshal(fields)
	return out, product, output, err
}

// orgText checks only protocol content, leaving client tool arguments and
// schemas alone. Tool results can themselves contain content blocks.
func orgText(v any, depth int) bool {
	if depth > 12 {
		return false
	}
	switch x := v.(type) {
	case nil, string:
		return true
	case []any:
		for _, item := range x {
			if !orgText(item, depth+1) {
				return false
			}
		}
		return true
	case map[string]any:
		switch x["type"] {
		case nil, "message", "text", "input_text", "output_text", "tool_use", "tool_result", "function_call", "function_call_output", "thinking":
		default:
			return false
		}
		for _, k := range []string{"file", "file_id", "image_url", "audio", "input_audio", "source", "attachments", "encrypted_content"} {
			if x[k] != nil {
				return false
			}
		}
		return orgText(x["content"], depth+1) && orgText(x["output"], depth+1)
	}
	return false
}

type orgCharge struct {
	hold                  string
	alias                 string
	limit                 int
	usage                 Usage
	answered, interrupted bool
}

func (c *orgCharge) record(call *Call) {
	if call.To == "" {
		return
	}
	c.interrupted = c.interrupted || call.Status == usage.StatusCanceled
	c.answered = call.Status >= 200 && call.Status < 300
	if c.answered {
		c.usage = call.Usage.billed()
	}
}

func (c *orgCharge) finish(id string) error {
	if c.interrupted {
		return errors.New("interrupted response, final usage unknown")
	}
	if !c.answered {
		return billing.Release(id)
	}
	u := c.usage
	// OpenAI reasoning is already part of output. Cache reads and writes
	// are separate from regular input in the gateway's normalized usage.
	var in int64
	for _, n := range []int{u.Input, u.CacheRead, u.CacheWrite} {
		if n < 0 || math.MaxInt64-in < int64(n) {
			return errors.New("invalid upstream token counts")
		}
		in += int64(n)
	}
	if in == 0 && u.Output == 0 {
		return errors.New("upstream reported no usage")
	}
	return billing.SettleUsage(id, in, int64(u.Output), int64(u.CacheRead), int64(u.Reasoning))
}
