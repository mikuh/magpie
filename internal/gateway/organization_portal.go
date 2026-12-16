package gateway

import (
	"embed"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/yetone/magpie/internal/billing"
	"github.com/yetone/magpie/internal/billing/chart"
)

//go:embed organization_portal/index.html organization_portal/portal.css organization_portal/portal.js
var portalFiles embed.FS

// Only the static shell is public. This branch of Front never passes a
// portal credential to a model, a plugin, the platform UI or a request log.
func serveOrganizationPortal(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
	if endpoint, ok := strings.CutPrefix(r.URL.Path, "/organization/api/"); ok {
		portalAPI(w, r, endpoint)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var name, typ string
	switch r.URL.Path {
	case "/organization":
		http.Redirect(w, r, "/organization/", http.StatusPermanentRedirect)
		return
	case "/organization/":
		name, typ = "index.html", "text/html"
	case "/organization/trend.js":
		chart.Script(w, r)
		return
	case "/organization/trend.css":
		chart.Style(w, r)
		return
	case "/organization/portal.css":
		name, typ = "portal.css", "text/css"
	case "/organization/portal.js":
		name, typ = "portal.js", "text/javascript"
	default:
		http.NotFound(w, r)
		return
	}
	data, err := portalFiles.ReadFile("organization_portal/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h.Set("Content-Type", typ+"; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

// Advertise only the explicit, validated MAGPIE_PUBLIC_URL. The client
// appends /v1 to the proxy prefix and otherwise uses its own origin.
func portalAPIRoot() string {
	base := namedPublicURL()
	if base == "" {
		return ""
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") || strings.ContainsAny(base, "?#") ||
		u.RawPath != "" || u.Path != "" && path.Clean(u.Path) != u.Path {
		return ""
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return ""
		}
	}
	u.Path = strings.TrimSuffix(u.Path, "/v1")
	return u.String()
}

func portalAPI(w http.ResponseWriter, r *http.Request, endpoint string) {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		writeJSON(w, 403, map[string]string{"error": "请从组织控制台访问。"})
		return
	}
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") {
		portalError(w, r, billing.ErrDenied)
		return
	}
	secret := strings.TrimPrefix(auth[0], "Bearer ")
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || (len(q) > 0 && endpoint != "history" && endpoint != "export.csv") {
		portalError(w, r, billing.ErrInvalid)
		return
	}
	var result any
	switch r.Method + " " + endpoint {
	case "GET overview":
		var view struct {
			billing.AdminView
			APIRoot string `json:"apiRoot,omitempty"`
		}
		view.AdminView, err = billing.AdminOverview(secret)
		if err == nil {
			view.APIRoot = portalAPIRoot()
		}
		result = view
	case "GET history", "GET export.csv":
		f, parseErr := billing.ParseFilter(q)
		if parseErr != nil {
			portalError(w, r, parseErr)
			return
		}
		export := endpoint == "export.csv"
		var report billing.Report
		report, err = billing.AdminReport(secret, f, export)
		if export && err == nil {
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="organization-ledger.csv"`)
			report.WriteCSV(w, false)
			return
		}
		result = report
	case "POST key-reveal":
		typ, _, parseErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if parseErr != nil || typ != "application/json" || len(r.Header.Values("Content-Type")) != 1 || r.URL.RawQuery != "" {
			portalError(w, r, billing.ErrInvalid)
			return
		}
		var id string
		if !billing.DecodeFields(w, r, map[string]any{"id": &id}) || strings.TrimSpace(id) == "" {
			portalError(w, r, billing.ErrInvalid)
			return
		}
		var revealed string
		revealed, err = billing.AdminRevealKey(secret, id)
		result = map[string]string{"secret": revealed}
	case "POST key", "POST key-state":
		typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if typ != "application/json" {
			portalError(w, r, billing.ErrInvalid)
			return
		}
		if endpoint == "key" {
			var name string
			if !billing.DecodeFields(w, r, map[string]any{"name": &name}) {
				portalError(w, r, billing.ErrInvalid)
				return
			}
			var key billing.Key
			var issued string
			key, issued, err = billing.AdminIssueKey(secret, name)
			result = map[string]any{"key": key, "secret": issued}
		} else {
			var id string
			var off bool
			if !billing.DecodeFields(w, r, map[string]any{"id": &id, "off": &off}) || id == "" {
				portalError(w, r, billing.ErrInvalid)
				return
			}
			err = billing.AdminSetKeyOff(secret, id, off)
			result = map[string]bool{"ok": true}
		}
	default:
		writeJSON(w, 404, map[string]string{"error": "接口不存在。"})
		return
	}
	if err != nil {
		portalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func portalError(w http.ResponseWriter, r *http.Request, err error) {
	status, message := 503, "账本暂时不可用，请稍后再试。"
	switch {
	case errors.Is(err, billing.ErrDenied):
		status, message = 401, "管理凭证无效或已停用，请重新登录。"
		if !local(r) {
			if over, retry := tooManyAuthFails(); over {
				status, message = 429, "登录失败次数过多，请稍后再试。"
				w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
			}
		}
	case errors.Is(err, billing.ErrInvalid):
		status, message = 400, "请检查输入内容和查询条件。"
	case errors.Is(err, billing.ErrNotFound):
		status, message = 404, "未找到对应记录，请刷新后重试。"
	case errors.Is(err, billing.ErrExportSize):
		status, message = 413, "导出超过 50,000 条，请缩短日期范围后重试。"
	}
	writeJSON(w, status, map[string]string{"error": message})
}
