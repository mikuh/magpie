package gateway

import (
	"embed"
	"encoding/csv"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/yetone/magpie/internal/billing"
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
		result, err = billing.AdminOverview(secret)
	case "GET history", "GET export.csv":
		var f billing.Filter
		params := map[string]*string{"kind": &f.Kind, "keyID": &f.KeyID, "from": &f.From, "to": &f.To, "beforeID": &f.BeforeID}
		for key, values := range q {
			if len(values) != 1 || params[key] == nil || values[0] == "" {
				portalError(w, r, billing.ErrInvalid)
				return
			}
			*params[key] = values[0]
		}
		export := endpoint == "export.csv"
		var report billing.Report
		report, err = billing.AdminReport(secret, f, export)
		if export && err == nil {
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="organization-ledger.csv"`)
			portalCSV(w, report)
			return
		}
		result = report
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

// Names, notes and model identifiers can come from other users. Keep
// spreadsheet software from interpreting them as formulas on import.
func csvText(s string) string {
	if t := strings.TrimSpace(s); t != "" && strings.ContainsAny(t[:1], "=+-@") {
		return "'" + s
	}
	return s
}

func portalCSV(w io.Writer, report billing.Report) {
	_, _ = io.WriteString(w, "\ufeff")
	c := csv.NewWriter(w)
	c.UseCRLF = true
	defer c.Flush()
	_ = c.Write([]string{"入账时间（北京时间）", "流水 ID", "组织 ID", "类型", "币种", "充值金额", "消费金额", "密钥 ID", "密钥名称", "密钥掩码", "模型", "输入 Token", "输出 Token", "输入单价（每百万 Token）", "输出单价（每百万 Token）", "模型系数", "组织系数", "备注"})
	for _, e := range report.Entries {
		kind, credit, charge := "消费", "", e.Amount
		if e.Kind == "credit" {
			kind, credit, charge = "充值", e.Amount, ""
		}
		if c.Write([]string{e.At.In(billing.Shanghai).Format("2006-01-02 15:04:05.000000"), e.ID, e.OrgID, kind, report.Currency, credit, charge,
			e.KeyID, csvText(e.KeyName), e.Masked, csvText(e.Model), strconv.FormatInt(e.Input, 10), strconv.FormatInt(e.Output, 10),
			e.InputRate, e.OutputRate, e.ModelFactor, e.OrgFactor, csvText(e.Note)}) != nil {
			return
		}
	}
}
