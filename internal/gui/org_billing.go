package gui

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/yetone/magpie/internal/billing"
)

// Only the app and its signed-in web page manage prepaid accounts. Keep
// these routes out of callerKeyRoutes, which the gateway admin API shares.
func billingRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/billing", func(w http.ResponseWriter, r *http.Request) {
		view, err := billing.Snapshot()
		billingReply(w, view, err)
	})
	mux.HandleFunc("GET /api/billing/history", func(w http.ResponseWriter, r *http.Request) {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || q.Get("orgID") == "" || len(q["orgID"]) != 1 || len(q["beforeID"]) > 1 {
			billingReply(w, nil, billing.ErrInvalid)
			return
		}
		page, err := billing.HistoryPage(q.Get("orgID"), q.Get("beforeID"))
		billingReply(w, page, err)
	})
	mux.HandleFunc("POST /api/billing/{action}", func(w http.ResponseWriter, r *http.Request) {
		result, err := billingAction(w, r)
		billingReply(w, result, err)
	})
}

func billingAction(w http.ResponseWriter, r *http.Request) (any, error) {
	var name, orgID, id, currency string
	switch r.PathValue("action") {
	case "org":
		var target *string
		var factor string
		var off *bool
		if !billing.DecodeFields(w, r, map[string]any{"id": &target, "name": &name, "factor": &factor, "off": &off}, "id", "off") || factor == "" {
			return nil, billing.ErrInvalid
		}
		if target != nil {
			if *target == "" || off == nil {
				return nil, billing.ErrInvalid
			}
			return nil, billing.UpdateOrg(*target, name, factor, *off)
		}
		if off != nil && *off {
			return nil, billing.ErrInvalid
		}
		org, err := billing.CreateOrg(name, factor)
		return map[string]any{"org": org}, err
	case "admin-rotate", "admin-revoke":
		if !billing.DecodeFields(w, r, map[string]any{"orgID": &orgID}) || strings.TrimSpace(orgID) == "" {
			return nil, billing.ErrInvalid
		}
		if r.PathValue("action") == "admin-revoke" {
			return nil, billing.RevokeAdmin(orgID)
		}
		secret, err := billing.RotateAdmin(orgID)
		return map[string]string{"secret": secret}, err
	case "key":
		if !billing.DecodeFields(w, r, map[string]any{"orgID": &orgID, "name": &name}) {
			return nil, billing.ErrInvalid
		}
		key, secret, err := billing.IssueKey(orgID, name)
		return map[string]any{"key": key, "secret": secret}, err
	case "key-state":
		var off bool
		if !billing.DecodeFields(w, r, map[string]any{"id": &id, "off": &off}) {
			return nil, billing.ErrInvalid
		}
		return nil, billing.SetKeyOff(id, off)
	case "credit":
		var amount, requestID, note string
		if !billing.DecodeFields(w, r, map[string]any{
			"currency": &currency, "orgID": &orgID, "amount": &amount, "requestID": &requestID, "note": &note,
		}, "note") {
			return nil, billing.ErrInvalid
		}
		return nil, billing.CreditIn(currency, orgID, amount, requestID, note)
	case "price":
		var p billing.Price
		if !billing.DecodeFields(w, r, map[string]any{
			"currency": &currency, "model": &p.Model, "input": &p.Input, "output": &p.Output, "factor": &p.Factor, "off": &p.Off,
		}) || p.Factor == "" {
			return nil, billing.ErrInvalid
		}
		return nil, billing.SetPriceIn(currency, p)
	case "resolve":
		var input, output int64
		if !billing.DecodeFields(w, r, map[string]any{"id": &id, "input": &input, "output": &output}) {
			return nil, billing.ErrInvalid
		}
		return nil, billing.Resolve(id, input, output)
	default:
		return nil, billing.ErrNotFound
	}
}

func billingReply(w http.ResponseWriter, result any, err error) {
	w.Header().Set("Cache-Control", "no-store")
	if err == nil {
		if result == nil {
			result = map[string]bool{"ok": true}
		}
		writeJSON(w, result)
		return
	}
	// Keep local database paths and submitted values out of error replies.
	status, code, said := http.StatusServiceUnavailable, "billing_unavailable", "Billing is unavailable. Try again later."
	switch {
	case errors.Is(err, billing.ErrInvalid):
		status, code, said = http.StatusBadRequest, "billing_invalid", "Check the billing details and try again"
	case errors.Is(err, billing.ErrConflict):
		status, code, said = http.StatusConflict, "billing_conflict", "This billing change conflicts with an existing record. Refresh and check the details."
	case errors.Is(err, billing.ErrNotFound):
		status, code, said = http.StatusNotFound, "billing_not_found", "Billing record not found"
	case errors.Is(err, billing.ErrDenied):
		status, code, said = http.StatusForbidden, "billing_denied", "Billing access denied"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": said, "said": said, "code": code})
}
