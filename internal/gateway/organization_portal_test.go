package gateway

import (
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/billing"
)

func TestOrganizationPortal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "billing.key")
	if err := os.WriteFile(path, []byte(strings.Repeat("ab", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAGPIE_BILLING_KEY_FILE", path)
	h, org, first := orgGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, orgReply)
	})
	t.Setenv("MAGPIE_BILLING_ONLY", "1")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	admin, err := billing.RotateAdmin(org.ID)
	check(err)
	other, err := billing.CreateOrg("Private", "1")
	check(err)
	foreign, foreignSecret, err := billing.IssueKey(other.ID, "secret-team")
	check(err)
	check(billing.Credit(other.ID, "10", "receipt-2", "secret-note"))
	check(billing.Credit(org.ID, "1", "receipt-1", " =1+1"))
	call := func(token, endpoint, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, "/organization/api/"+endpoint, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("portal %s returned %d, want %d, headers %v", endpoint, w.Code, status, w.Header())
		}
		for _, s := range []string{first, admin, foreign.ID, foreignSecret, other.ID, "secret-team", "secret-note", "receipt-1"} {
			if strings.Contains(w.Body.String(), s) {
				t.Fatalf("%s leaked credentials or private data", endpoint)
			}
		}
		return w
	}
	for _, path := range []string{"", "portal.js", "portal.css", "trend.js", "trend.css"} {
		w := keyDo(h, "", "GET", "/organization/"+path, "")
		if w.Code != 200 || w.Body.Len() == 0 || !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Fatalf("shell %s: %d", path, w.Code)
		}
	}
	call("", "overview", "", 401)
	call(first, "overview", "", 401)
	if w := keyDo(h, admin, "POST", "/v1/chat/completions", orgChat); w.Code != 401 {
		t.Fatalf("admin used as a model key: %d", w.Code)
	}
	call(admin, "history?orgID="+other.ID, "", 400)
	call(admin, "history?kind=charge&kind=credit", "", 400)
	call(admin, "key", `{"name":"extra","orgID":"`+other.ID+`"}`, 400)
	call(admin, "key", `{"name":"first","name":"second"}`, 400)
	call(admin, "key-state", `{"id":"`+foreign.ID+`","off":true}`, 404)
	call(admin, "credit", `{"amount":"2"}`, 404)
	var issued struct {
		Key    billing.Key
		Secret string
	}
	check(json.Unmarshal(call(admin, "key", `{"name":"@team"}`, 200).Body.Bytes(), &issued))
	if issued.Key.OrgID != org.ID || issued.Secret == "" {
		t.Fatal("wrong key owner or missing secret")
	}
	body := `{"id":"` + issued.Key.ID + `"}`
	var revealed map[string]string
	check(json.Unmarshal(call(admin, "key-reveal", body, 200).Body.Bytes(), &revealed))
	if len(revealed) != 1 || revealed["secret"] != issued.Secret {
		t.Fatal("portal reveal did not return exactly the issued key")
	}
	call(issued.Secret, "key-reveal", body, 401)
	call(admin, "key-reveal", "", 404)
	call(admin, "key-reveal?orgID="+other.ID, body, 400)
	for _, bad := range []string{`{}`, `{"id":null}`, `{"id":""}`, `{"id":42}`, body + body, `{"id":"` + issued.Key.ID + `","id":"other"}`, `{"id":"` + issued.Key.ID + `","orgID":"` + other.ID + `"}`} {
		call(admin, "key-reveal", bad, 400)
	}
	denied := call(admin, "key-reveal", `{"id":"`+foreign.ID+`"}`, 404)
	missing := call(admin, "key-reveal", `{"id":"missing"}`, 404)
	if denied.Body.String() != missing.Body.String() {
		t.Fatal("a foreign key was distinguishable from an unknown key")
	}
	if w := keyDo(h, issued.Secret, "POST", "/v1/chat/completions", orgChat); w.Code != 200 {
		t.Fatalf("new key failed: %d", w.Code)
	}
	view := call(admin, "overview", "", 200).Body.String()
	if strings.Contains(view, issued.Secret) || strings.Contains(view, `"secret":`) || !strings.Contains(view, `"copyable":true`) || !strings.Contains(view, issued.Key.ID) {
		t.Fatal("bad overview redaction")
	}
	var report billing.Report
	check(json.Unmarshal(call(admin, "history?kind=charge&keyID="+issued.Key.ID, "", 200).Body.Bytes(), &report))
	if len(report.Entries) != 1 || report.Totals.Spent != "0.00006" || report.Totals.Input != 30 || report.Totals.Output != 5 || report.Entries[0].KeyName != "@team" {
		t.Fatalf("wrong report: %+v", report)
	}
	if len(report.Daily) != 1 || len(report.Monthly) != 1 || report.Daily[0].Spent != report.Totals.Spent ||
		report.Monthly[0].Spent != report.Totals.Spent || report.Monthly[0].Calls != 1 {
		t.Fatalf("wrong key trends: %+v / %+v", report.Daily, report.Monthly)
	}
	file := call(admin, "export.csv", "", 200)
	rows, err := csv.NewReader(file.Body).ReadAll()
	check(err)
	if len(rows) != 3 || len(rows[0]) != 22 || rows[1][8] != "'@team" || rows[1][9] != issued.Key.Masked || rows[1][6] != "0.00006" || rows[2][5] != "1" || rows[2][17] != "' =1+1" || !strings.HasPrefix(rows[0][0], "\ufeff") {
		t.Fatalf("bad export %+v", rows)
	}
	call(admin, "key-state", `{"id":"`+issued.Key.ID+`"}`, 400)
	call(admin, "key-state", `{"id":"`+issued.Key.ID+`","off":true}`, 200)
	if w := keyDo(h, issued.Secret, "POST", "/v1/chat/completions", orgChat); w.Code != 401 {
		t.Fatalf("disabled key: %d", w.Code)
	}
	check(billing.RevokeAdmin(org.ID))
	call(admin, "key-reveal", body, 401)
	call(admin, "overview", "", 401)
}

func TestOrganizationPortalAccess(t *testing.T) {
	h, org, key := orgGateway(t, http.NotFound)
	admin, err := billing.RotateAdmin(org.ID)
	if err != nil {
		t.Fatal(err)
	}
	price := billing.Price{Model: "plan/m1", Alias: "fast", Input: "19.123456", Output: "5", Factor: "3"}
	if err := billing.SetPrice(price); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LAZYCAT_APP_DOMAIN", "fallback.example")
	overview := func(public, root string, want []string) {
		t.Helper()
		t.Setenv("MAGPIE_PUBLIC_URL", public)
		r := httptest.NewRequest("GET", "/organization/api/overview", nil)
		r.Host = "untrusted.example"
		r.Header.Set("X-Forwarded-Host", "forwarded.example")
		r.Header.Set("Authorization", "Bearer "+admin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("overview: %d", w.Code)
		}
		var view struct {
			Models  []string
			APIRoot string
		}
		if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		listed := keyListedIDs(t, h, key, "/v1/models")
		if view.Models == nil || !slices.Equal(view.Models, want) || !slices.Equal(view.Models, listed) {
			t.Errorf("portal models = %v, /v1/models = %v, want %v", view.Models, listed, want)
		}
		if view.APIRoot != root || strings.Contains(w.Body.String(), `"apiRoot":`) != (root != "") {
			t.Errorf("apiRoot = %q, want %q", view.APIRoot, root)
		}
		for _, private := range []string{admin, key, "upstream-secret", "plan/m2", price.Input, `"prices":`, "private-value"} {
			if strings.Contains(w.Body.String(), private) {
				t.Fatal("overview exposed credentials, prices or an unpriced model")
			}
		}
	}
	ids := []string{"fast", "plan/m1"}
	overview("https://api.example/team/v1///", "https://api.example/team", ids)
	overview("http://[::1]:3425/", "http://[::1]:3425", ids)
	for _, invalid := range []string{
		"", "ftp://api.example", "https://:443", "https://api.example:65536",
		"https://user:private-value@api.example", "https://api.example?token=private-value",
		"https://api.example/#private-value", "https://api.example/team/../v1", "https://api.example/team%2Fv1",
	} {
		overview(invalid, "", ids)
	}
	price.Off = true
	if err := billing.SetPrice(price); err != nil {
		t.Fatal(err)
	}
	overview("https://api.example/v1", "https://api.example", []string{})
}

func TestOrganizationPortalNetwork(t *testing.T) {
	fresh(t)
	t.Setenv("MAGPIE_ADDR", "127.0.0.1:3425")
	h := New().Front()
	if w := keyDo(h, "", "GET", "/organization/", ""); w.Code != 403 {
		t.Fatalf("unshared portal: %d", w.Code)
	}
	t.Setenv("MAGPIE_ADDR", "0.0.0.0:3425")
	r := httptest.NewRequest("GET", "/organization/api/overview", nil)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("accepted cross-site fetch")
	}
}
