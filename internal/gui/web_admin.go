package gui

import (
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"errors"
	"html/template"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/gateway"
)

// The billing deployment has a second way to reach the GUI. Only its
// trusted TLS proxy reaches the web port from outside loopback. Its
// sessions never carry the private web link or its own login password.
//
//go:embed admin_login.html
var adminLoginHTML string

var adminLoginPage = template.Must(template.New("admin").Parse(adminLoginHTML))

const (
	adminCookie   = "__Host-magpie-admin"
	adminLifetime = 12 * time.Hour
)

type publicAdmin struct {
	host, password string
	mu             sync.Mutex
	sessions       map[string]time.Time
	failures       map[netip.Addr]adminFailures
}

type adminFailures struct {
	count int
	until time.Time
}

// A server-generated 128-bit random password, never an operator-chosen PIN.
func newPublicAdmin() (*publicAdmin, error) {
	file := os.Getenv("MAGPIE_ADMIN_PASSWORD_FILE")
	if file == "" {
		return nil, nil
	}
	u, err := url.Parse(os.Getenv("MAGPIE_PUBLIC_URL"))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("public admin needs an HTTPS origin in MAGPIE_PUBLIC_URL")
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, errors.New("cannot read MAGPIE_ADMIN_PASSWORD_FILE")
	}
	password := strings.TrimSuffix(string(b), "\n")
	if _, err := hex.DecodeString(password); err != nil || len(password) != 32 || password != strings.ToLower(password) {
		return nil, errors.New("MAGPIE_ADMIN_PASSWORD_FILE must contain a random 32-character lowercase hex password")
	}
	return &publicAdmin{host: u.Host, password: password, sessions: make(map[string]time.Time), failures: make(map[netip.Addr]adminFailures)}, nil
}

// The edge prefixes the GUI's root-relative /api/ calls with /admin.
// Never send a marked request to the private link handler, including
// when the proxy and the application disagree about a path.
func (a *publicAdmin) wrap(private, page http.Handler) http.Handler {
	if a == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Admin-Proxy") != "" {
				http.NotFound(w, r)
				return
			}
			private.ServeHTTP(w, r)
		})
	}
	panel := http.StripPrefix("/admin", webCompressed(webOwnPage(page)))
	public := gateway.AllowGuard(gateway.ClientCertGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("Referrer-Policy", "same-origin")
		ip, err := netip.ParseAddr(r.Header.Get("X-Forwarded-For"))
		if err != nil || !a.accept(r) || r.URL.Query().Has("k") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/admin/login" && r.Method == http.MethodPost {
			a.login(w, r, ip.Unmap())
			return
		}
		cookie, err := r.Cookie(adminCookie)
		logout := r.URL.Path == "/admin/logout" && r.Method == http.MethodPost
		if err != nil || !a.signedIn(cookie.Value, logout) {
			if r.URL.Path == "/admin/" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
				showAdminLogin(w, http.StatusOK, r.URL.Query().Get("view"))
			} else {
				http.NotFound(w, r)
			}
			return
		}
		if logout {
			setAdminCookie(w, "", -1)
			http.Redirect(w, r, "/admin/", http.StatusSeeOther)
			return
		}
		// Invoke the GUI directly. This path cannot sign in to the
		// private listener, register passkeys or reach onePort.
		r.Header.Del("Cookie")
		r.Header.Del("Authorization")
		panel.ServeHTTP(w, r)
	})))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Admin-Proxy") != "" || strings.HasPrefix(r.URL.Path, "/admin/") {
			public.ServeHTTP(w, r)
			return
		}
		private.ServeHTTP(w, r)
	})
}

func (a *publicAdmin) accept(r *http.Request) bool {
	p := r.URL.Path
	if !strings.HasPrefix(p, "/admin/") || path.Clean(p) != strings.TrimSuffix(p, "/") ||
		strings.Contains(p, "\\") || r.Host != a.host || r.Header.Get("X-Admin-Proxy") != "1" ||
		r.Header.Get("X-Forwarded-Proto") != "https" {
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) != 0 || r.Method == http.MethodPost {
		if len(origins) != 1 || origins[0] != "https://"+a.host {
			return false
		}
	}
	// Entering via a bookmark or an external link can show the form.
	site := r.Header.Get("Sec-Fetch-Site")
	return site == "" || site == "same-origin" || site == "none" || p == "/admin/" && r.Method == http.MethodGet
}

// Keep the destination of a bookmarked billing page across sign-in. The
// form cannot choose an arbitrary redirect or forward other URL parameters.
func adminView(view string) string {
	switch view {
	case "pricing", "billing-usage", "credits":
		return view
	}
	return "organizations"
}

func showAdminLogin(w http.ResponseWriter, status int, view string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
	w.WriteHeader(status)
	_ = adminLoginPage.Execute(w, struct {
		Failed bool
		View   string
	}{status != http.StatusOK, adminView(view)})
}

func setAdminCookie(w http.ResponseWriter, token string, age int) {
	http.SetCookie(w, &http.Cookie{Name: adminCookie, Value: token, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode, MaxAge: age})
}

func (a *publicAdmin) signedIn(token string, logout bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	valid := time.Now().Before(a.sessions[token])
	if logout || !valid {
		delete(a.sessions, token)
	}
	return valid
}

func (a *publicAdmin) login(w http.ResponseWriter, r *http.Request, ip netip.Addr) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	view := r.PostForm.Get("view")
	token, status := a.authenticate(ip, r.PostForm.Get("password"), time.Now())
	switch status {
	case http.StatusOK:
		setAdminCookie(w, token, int(adminLifetime/time.Second))
		http.Redirect(w, r, "/admin/?view="+adminView(view), http.StatusSeeOther)
	case http.StatusTooManyRequests:
		w.Header().Set("Retry-After", "300")
		http.Error(w, "登录尝试过多，请在 5 分钟后重试。", status)
	default:
		showAdminLogin(w, status, view)
	}
}

// Limit failures per peer. Avoid growing either map with every new
// network address or login. Sessions also end when the process stops.
func (a *publicAdmin) authenticate(ip netip.Addr, password string, now time.Time) (string, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f := a.failures[ip]
	if !now.Before(f.until) {
		f = adminFailures{until: now.Add(5 * time.Minute)}
	}
	if f.count >= 5 {
		return "", http.StatusTooManyRequests
	}
	if subtle.ConstantTimeCompare([]byte(a.password), []byte(password)) != 1 {
		if len(a.failures) >= 4096 {
			for peer, fail := range a.failures {
				if !now.Before(fail.until) {
					delete(a.failures, peer)
				}
			}
			if len(a.failures) >= 4096 {
				return "", http.StatusTooManyRequests
			}
		}
		f.count++
		a.failures[ip] = f
		return "", http.StatusUnauthorized
	}
	delete(a.failures, ip)
	var oldest string
	for k, until := range a.sessions {
		if !now.Before(until) {
			delete(a.sessions, k)
			continue
		}
		if oldest == "" || until.Before(a.sessions[oldest]) {
			oldest = k
		}
	}
	if len(a.sessions) >= 32 {
		delete(a.sessions, oldest)
	}
	token := NewWebKey()
	a.sessions[token] = now.Add(adminLifetime)
	return token, http.StatusOK
}
