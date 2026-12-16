package gui

import (
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/yetone/magpie/internal/billing"
	"github.com/yetone/magpie/internal/billing/chart"
)

// Only the app and its signed-in web page manage prepaid accounts. Keep
// these routes out of callerKeyRoutes, which the gateway admin API shares.
func billingRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /plugins/gateway/trend.js", chart.Script)
	mux.HandleFunc("GET /plugins/gateway/trend.css", chart.Style)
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
	mux.HandleFunc("GET /api/billing/report", billingReport)
	mux.HandleFunc("GET /api/billing/export.csv", billingReport)
	mux.HandleFunc("POST /api/billing/{action}", func(w http.ResponseWriter, r *http.Request) {
		result, err := billingAction(w, r)
		billingReply(w, result, err)
	})
}

func billingReport(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["orgID"]) > 1 {
		billingReply(w, nil, billing.ErrInvalid)
		return
	}
	orgID := q.Get("orgID")
	q.Del("orgID")
	filter, err := billing.ParseFilter(q)
	if err != nil {
		billingReply(w, nil, err)
		return
	}
	export := strings.HasSuffix(r.URL.Path, "/export.csv")
	report, err := billing.PlatformReport(orgID, filter, export)
	if err != nil || !export {
		billingReply(w, report, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="billing-`+filter.Kind+`.csv"`)
	report.WriteCSV(w, true)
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
	case "key-reveal":
		typ, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || typ != "application/json" || len(r.Header.Values("Content-Type")) != 1 || r.URL.RawQuery != "" {
			return nil, billing.ErrInvalid
		}
		if !billing.DecodeFields(w, r, map[string]any{"id": &id}) || strings.TrimSpace(id) == "" {
			return nil, billing.ErrInvalid
		}
		secret, err := billing.RevealKey(id)
		return map[string]string{"secret": secret}, err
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
		var p billing.PriceUpdate
		if !billing.DecodeFields(w, r, map[string]any{
			"currency": &currency, "model": &p.Model, "input": &p.Input, "output": &p.Output, "factor": &p.Factor, "off": &p.Off,
			"alias": &p.Alias, "cachedInput": &p.CachedInput, "reasoning": &p.Reasoning,
		}, "alias", "cachedInput", "reasoning") || p.Factor == "" {
			return nil, billing.ErrInvalid
		}
		return nil, billing.UpdatePriceIn(currency, p)
	case "resolve":
		var input, output int64
		var cachedTokens, reasoningTokens *int64
		if !billing.DecodeFields(w, r, map[string]any{
			"id": &id, "input": &input, "output": &output,
			"cachedTokens": &cachedTokens, "reasoningTokens": &reasoningTokens,
		}, "cachedTokens", "reasoningTokens") {
			return nil, billing.ErrInvalid
		}
		return nil, billing.ResolveUsage(id, input, output, cachedTokens, reasoningTokens)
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
	case errors.Is(err, billing.ErrExportSize):
		status, code, said = http.StatusRequestEntityTooLarge, "billing_export_size", "More than 50,000 entries match. Narrow the date range and try again."
	case errors.Is(err, billing.ErrDenied):
		status, code, said = http.StatusForbidden, "billing_denied", "Billing access denied"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": said, "said": said, "code": code})
}
