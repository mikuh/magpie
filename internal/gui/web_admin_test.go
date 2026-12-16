package gui

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const adminTestOrigin = "https://example.test"

func TestPublicAdminConfig(t *testing.T) {
	onePortHome(t)
	const env = "MAGPIE_ADMIN_PASSWORD_FILE"
	t.Setenv(env, "")
	if err := os.Unsetenv(env); err != nil {
		t.Fatal(err)
	}
	if a, err := newPublicAdmin(); err != nil || a != nil {
		t.Fatal("public administration must be opt-in")
	}
	var disabled *publicAdmin
	r := httptest.NewRequest("GET", "/admin/", nil)
	r.Header.Set("X-Admin-Proxy", "1")
	w := httptest.NewRecorder()
	disabled.wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("proxy reached private web page") }), nil).ServeHTTP(w, r)
	if w.Code != 404 {
		t.Fatal("unconfigured web server answered a marked admin request")
	}
	path := filepath.Join(t.TempDir(), "admin-password")
	t.Setenv(env, path)
	t.Setenv("MAGPIE_PUBLIC_URL", adminTestOrigin)
	if a, err := newPublicAdmin(); err == nil || a != nil {
		t.Fatal("a missing password file did not fail closed")
	}
	valid := strings.Repeat("0123456789abcdef", 2)
	for _, bad := range []string{"", valid[:31], valid + "0", strings.ToUpper(valid), valid[:31] + "g", valid + "\nextra"} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if a, err := newPublicAdmin(); err == nil || a != nil {
			t.Fatal("invalid administrator password accepted")
		}
	}
	if err := os.WriteFile(path, []byte(valid), 0600); err != nil {
		t.Fatal(err)
	}
	if a, err := newPublicAdmin(); err != nil || a == nil {
		t.Fatal("valid administrator password without a newline refused")
	}
}

func TestPublicAdminSession(t *testing.T) {
	onePortHome(t)
	password := strings.Repeat("d3ac", 8)
	path := filepath.Join(t.TempDir(), "admin-password")
	if err := os.WriteFile(path, []byte(password+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAGPIE_ADMIN_PASSWORD_FILE", path)
	t.Setenv("MAGPIE_PUBLIC_URL", adminTestOrigin)
	a, err := newPublicAdmin()
	if err != nil || a == nil {
		t.Fatal("administrator password with a trailing newline refused")
	}
	private := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/billing" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/billing" || len(r.Header.Values("Cookie")) != 0 {
			t.Error("unstripped administrator path or user cookies reached the page")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	handler := a.wrap(private, page)
	request := func(method, path, value string) *http.Request {
		var form string
		if method == "POST" {
			form = url.Values{"password": {value}}.Encode()
		}
		r := httptest.NewRequest(method, path, strings.NewReader(form))
		r.Host = "example.test"
		r.Header.Set("X-Admin-Proxy", "1")
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("X-Forwarded-For", "192.0.2.1")
		if method == "POST" {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Origin", adminTestOrigin)
		}
		return r
	}
	send := func(r *http.Request, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if want == 0 && w.Code/100 != 4 || want != 0 && w.Code != want {
			t.Fatalf("%s %s: got %d, want %d (0 means any 4xx)", r.Method, r.URL.Path, w.Code, want)
		}
		return w
	}
	const api, login = "/admin/api/billing", "/admin/login"
	send(httptest.NewRequest("GET", "/api/billing", nil), 202)
	send(request("GET", "/admin/", ""), 200)
	send(request("GET", api, ""), 404)
	privateCookie := &http.Cookie{Name: "magpie_web_3430", Value: password}
	r := request("GET", api, "")
	r.AddCookie(privateCookie)
	send(r, 404)
	send(request("GET", api+"?k="+password, ""), 0)

	for _, header := range []string{"X-Admin-Proxy", "X-Forwarded-Proto", "X-Forwarded-For", "Origin"} {
		r := request("POST", login, password)
		r.Header.Del(header)
		send(r, 0)
	}
	r = request("POST", login, password)
	r.Host = "other.test"
	send(r, 0)
	r = request("POST", login, password)
	r.Header.Set("X-Forwarded-Proto", "http")
	send(r, 0)
	r = request("POST", login, password)
	r.Header.Set("Origin", "https://other.test")
	send(r, 0)

	for _, view := range []string{"organizations", "pricing", "billing-usage", "credits", "//other.test?view=pricing"} {
		want := view
		if strings.HasPrefix(view, "/") {
			want = "organizations"
		}
		form := send(request("GET", "/admin/?view="+url.QueryEscape(view), ""), 200)
		if !strings.Contains(form.Body.String(), `name="view" value="`+want+`"`) {
			t.Fatal("login did not preserve the requested billing page")
		}
		r := request("POST", login, password)
		r.PostForm = url.Values{"password": {password}, "view": {view}}
		if got := send(r, 303).Header().Get("Location"); got != "/admin/?view="+want {
			t.Errorf("sign-in redirected to %q, want billing page %q", got, want)
		}
	}
	w := send(request("POST", login, password), 303)
	if w.Header().Get("Location") != "/admin/?view=organizations" {
		t.Fatal("sign-in should open organization management by default")
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("expected one administrator session cookie")
	}
	c := cookies[0]
	if c.Name != "__Host-magpie-admin" || c.Path != "/" || c.Domain != "" || !c.Secure || !c.HttpOnly ||
		c.SameSite != http.SameSiteStrictMode || c.Value == "" || c.Value == password {
		t.Fatal("expected a secure host-only session independent of the password")
	}
	signed := func(method, path string) *http.Request {
		r := request(method, path, "")
		r.AddCookie(c)
		r.AddCookie(privateCookie)
		return r
	}
	send(signed("GET", api), 204)
	r = signed("GET", api)
	r.Header.Del("X-Forwarded-For")
	send(r, 0)
	r = signed("GET", api)
	r.Host = "other.test"
	send(r, 0)
	r = signed("POST", api)
	r.Header.Set("Origin", "https://other.test")
	send(r, 0)
	r = signed("POST", "/admin/logout")
	r.Header.Set("Origin", "https://other.test")
	send(r, 0)
	send(signed("GET", api), 204)
	r = signed("POST", api)
	r.Header.Set("Origin", "null")
	send(r, 0)
	r = signed("GET", api)
	r.Header.Set("Sec-Fetch-Site", "same-site")
	send(r, 0)
	send(signed("POST", "/admin/logout"), 303)
	send(signed("GET", api), 404)
	for range 5 {
		send(request("POST", login, "wrong"), 401)
	}
	send(request("POST", login, password), 429)
}

func TestPublicAdminExpiry(t *testing.T) {
	a := &publicAdmin{password: NewWebKey(), sessions: map[string]time.Time{}, failures: map[netip.Addr]adminFailures{}}
	ip := netip.MustParseAddr("192.0.2.1")
	now := time.Now()
	for range 5 {
		a.authenticate(ip, "wrong", now)
	}
	if _, code := a.authenticate(ip, a.password, now.Add(4*time.Minute)); code != 429 {
		t.Fatal("lockout lifted early")
	}
	if token, code := a.authenticate(ip, a.password, now.Add(5*time.Minute)); code != 200 || !a.signedIn(token, false) {
		t.Fatal("lockout did not expire")
	}
	expired, _ := a.authenticate(netip.MustParseAddr("192.0.2.2"), a.password, now.Add(-adminLifetime))
	if a.signedIn(expired, false) {
		t.Fatal("expired session still works")
	}
}
