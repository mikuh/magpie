package gateway

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/yetone/magpie/internal/billing"
	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/provider"
)

// Only a gateway dedicated to organization billing shares its built-in
// Codex sign-ins. A desktop gateway keeps its owner's subscriptions private.
func organizationCodex(p provider.Provider) bool {
	return p.ID == "codex" && p.Account != nil && p.Account.Agent == "codex" && !p.IsPlugin() && billingOnly()
}

type codexReservationKey struct{}

// One synchronous upstream attempt. A local refusal must not be treated
// as a failed provider, retried, or charged.
type codexReservation struct {
	hold string
	err  error
}

// Codex removes max_output_tokens and can add instructions. Reserve for
// the actual wire body and the model's catalog limit before signing. A
// lower user override cannot limit what the subscription may generate.
func prepareOrganizationCodex(ctx context.Context, p provider.Provider, body []byte) ([]byte, error) {
	budget, _ := ctx.Value(codexReservationKey{}).(*codexReservation)
	if budget == nil || budget.hold == "" || !organizationCodex(p) {
		return nil, billing.ErrDenied
	}
	model := modelOf(body)
	limit := catalog.OutputOf(model)
	for _, m := range catalog.LiveByIDShared(p.ID, model) {
		limit = max(limit, m.Output)
	}
	if limit <= 0 {
		budget.err = errors.New("no known output limit for this Codex model")
		return nil, budget.err
	}

	// A translated tool id can carry sealed reasoning. Customers provide
	// their own inline history, never an item from the host's stored turns.
	if bodyHas(body, `"encrypted_content"`) {
		if stripped, ok := withoutSeals(body); ok {
			body = stripped
		}
	}
	var fields map[string]json.RawMessage
	if decodeJSONView(body, &fields) != nil || fields == nil {
		budget.err = billing.ErrInvalid
		return nil, budget.err
	}
	for _, name := range []string{"previous_response_id", "conversation", "client_metadata", "metadata", "include"} {
		delete(fields, name)
	}
	fields["store"] = json.RawMessage("false")
	fields["prompt_cache_key"], _ = json.Marshal(newUUID())
	wire, err := marshalJSON(fields)
	if err == nil {
		err = billing.ExtendReservation(budget.hold, int64(len(wire)), int64(limit))
	}
	if err != nil {
		budget.err = err
		return nil, err
	}
	return wire, nil
}
