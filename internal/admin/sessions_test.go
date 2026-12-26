package admin

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aisense/internal/config"
)

func authRequest(s *Server, method, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Aisense-Request", "1")
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	s.Handle(w, r)
	return w
}

func loginCookie(t *testing.T, s *Server, code string) *http.Cookie {
	t.Helper()
	w := authRequest(s, "POST", "/admin/api/login", `{"username":"admin","password":"correct-horse","code":"`+code+`"}`, nil)
	if w.Code != 200 || len(w.Result().Cookies()) != 1 {
		t.Fatalf("login: %d %s", w.Code, w.Body.String())
	}
	return w.Result().Cookies()[0]
}

func TestSessionLoginCSRFExpiryAndRotation(t *testing.T) {
	s, cfg := testServer(t)
	c := loginCookie(t, s, "")
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Secure || c.MaxAge != 43200 {
		t.Fatalf("cookie: %+v", c)
	}
	if w := authRequest(s, "GET", "/", "", c); w.Body.String() != "<html>panel</html>" {
		t.Fatal(w.Body.String())
	}
	for _, tc := range []struct{ header, origin string }{{"", ""}, {"1", "https://evil.test"}, {"1", "null"}, {"1", "http://example.com.evil"}} {
		r := httptest.NewRequest("POST", "/admin/api/logout", nil)
		r.AddCookie(c)
		r.Header.Set("X-Aisense-Request", tc.header)
		r.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		s.Handle(w, r)
		if w.Code != 403 {
			t.Fatalf("csrf %+v: %d", tc, w.Code)
		}
	}
	if w := authRequest(s, "POST", "/admin/api/logout", "", c); w.Code != 200 || w.Result().Cookies()[0].MaxAge != -1 {
		t.Fatal("logout failed")
	}
	if w := authRequest(s, "GET", "/admin/api/state", "", c); w.Code != 401 {
		t.Fatal("logged out cookie accepted")
	}
	c = loginCookie(t, s, "")
	s.sessions[c.Value].expires = time.Now().Add(-time.Second)
	if w := authRequest(s, "GET", "/admin/api/state", "", c); w.Code != 401 {
		t.Fatal("expired cookie accepted")
	}
	c = loginCookie(t, s, "")
	if err := cfg.Update(func(c *config.Config) error { c.Server.Admin.Password = "changed"; return nil }); err != nil {
		t.Fatal(err)
	}
	if w := authRequest(s, "GET", "/admin/api/state", "", c); w.Code != 401 {
		t.Fatal("old binding accepted")
	}
}

func TestLoginValidationAndTLS(t *testing.T) {
	s, _ := testServer(t)
	for _, tc := range []struct {
		content, origin, body string
		status                int
	}{
		{"text/plain", "", `{}`, 415},
		{"application/json", "http://evil.test", `{}`, 403},
		{"application/json", "", `{} {}`, 400},
		{"application/json", "", `{"username":"admin","password":"wrong"}`, 401},
	} {
		r := httptest.NewRequest("POST", "/admin/api/login", strings.NewReader(tc.body))
		r.Header.Set("Content-Type", tc.content)
		r.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		s.Handle(w, r)
		if w.Code != tc.status || w.Header().Get("WWW-Authenticate") != "" {
			t.Fatalf("validation: %d", w.Code)
		}
	}
	// The failed-password case above (tc.status 401) must not throttle the
	// legitimate login below: this loop tests input validation, not the
	// login-throttle feature itself.
	s.authFailures = 0
	r := httptest.NewRequest("POST", "https://example.com/admin/api/login", strings.NewReader(`{"username":"admin","password":"correct-horse"}`))
	r.TLS = &tls.ConnectionState{}
	r.Header.Set("Origin", "https://example.com")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handle(w, r)
	if w.Code != 200 || !w.Result().Cookies()[0].Secure {
		t.Fatal("TLS cookie not secure")
	}
}

func TestTOTPLifecycleAndReplay(t *testing.T) {
	s, cfg := testServer(t)
	c := loginCookie(t, s, "")
	if w := authRequest(s, "POST", "/admin/api/2fa/setup", `{"password":"wrong"}`, c); w.Code != 403 {
		t.Fatal("setup without password")
	}
	s.authFailures = 0 // the deliberate failure above must not throttle the real setup call below
	w := authRequest(s, "POST", "/admin/api/2fa/setup", `{"password":"correct-horse"}`, c)
	var setup struct{ Secret, URL string }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &setup) != nil || setup.Secret == "" || !strings.HasPrefix(setup.URL, "otpauth://totp/") {
		t.Fatalf("setup: %s", w.Body.String())
	}
	other := loginCookie(t, s, "")
	if w := authRequest(s, "POST", "/admin/api/2fa/enable", `{"code":"123456"}`, other); w.Code != 400 {
		t.Fatal("pending setup shared")
	}
	s.authFailures = 0 // deliberate failure above must not throttle the real enable call below
	now := time.Now()
	// Enable with the previous window, leaving the current code available for login.
	previous := TOTPCode(setup.Secret, now.Add(-30*time.Second))
	w = authRequest(s, "POST", "/admin/api/2fa/enable", `{"code":"`+previous+`"}`, c)
	if w.Code != 200 {
		t.Fatalf("enable: %s", w.Body.String())
	}
	if w := authRequest(s, "GET", "/admin/api/state", "", c); w.Code != 401 {
		t.Fatal("enable did not revoke session")
	}
	r := httptest.NewRequest("GET", "/admin/api/state", nil)
	r.SetBasicAuth("admin", "correct-horse")
	w = httptest.NewRecorder()
	s.Handle(w, r)
	if w.Code != 401 {
		t.Fatal("Basic bypassed 2FA")
	}
	if w := authRequest(s, "POST", "/admin/api/login", `{"username":"admin","password":"correct-horse","code":"`+previous+`"}`, nil); w.Code != 401 {
		t.Fatal("enable code replayed")
	}
	s.authFailures = 0 // deliberate replay failure above must not throttle the real login below
	code := TOTPCode(setup.Secret, now)
	c = loginCookie(t, s, code)
	if w := authRequest(s, "POST", "/admin/api/login", `{"username":"admin","password":"correct-horse","code":"`+code+`"}`, nil); w.Code != 401 {
		t.Fatal("login code replayed")
	}
	s.authFailures = 0 // deliberate replay failure above must not throttle later calls in this test
	if w := authRequest(s, "GET", "/admin/api/state", "", c); strings.Contains(w.Body.String(), setup.Secret) || strings.Contains(w.Body.String(), "totp_last_counter") {
		t.Fatal("state leaks TOTP")
	}
	if w := authRequest(s, "GET", "/admin/api/2fa", "", c); !strings.Contains(w.Body.String(), `"enabled":true`) {
		t.Fatal("status")
	}
	future := TOTPCode(setup.Secret, now.Add(30*time.Second))
	if w := authRequest(s, "POST", "/admin/api/2fa/disable", `{"password":"wrong","code":"`+future+`"}`, c); w.Code != 403 {
		t.Fatal("disable password not checked")
	}
	s.authFailures = 0 // deliberate failure above must not throttle the next deliberate-failure check
	if w := authRequest(s, "POST", "/admin/api/2fa/disable", `{"password":"correct-horse","code":"`+code+`"}`, c); w.Code != 400 {
		t.Fatal("disable replay accepted")
	}
	s.authFailures = 0 // deliberate replay failure above must not throttle the real disable below
	w = authRequest(s, "POST", "/admin/api/2fa/disable", `{"password":"correct-horse","code":"`+future+`"}`, c)
	if w.Code != 200 || cfg.Get().Server.Admin.TOTPSecret != "" {
		t.Fatalf("disable: %d %s", w.Code, w.Body.String())
	}
	if w := authRequest(s, "GET", "/admin/api/state", "", c); w.Code != 401 {
		t.Fatal("disable did not revoke session")
	}
}

func TestTOTPRFCVectorsAndWindow(t *testing.T) {
	secret := totpBase32.EncodeToString([]byte("12345678901234567890"))
	for _, v := range []struct {
		unix int64
		code string
	}{{59, "287082"}, {1111111109, "081804"}, {1111111111, "050471"}, {1234567890, "005924"}, {2000000000, "279037"}, {20000000000, "353130"}} {
		if got := TOTPCode(secret, time.Unix(v.unix, 0)); got != v.code {
			t.Fatalf("RFC %d: %s != %s", v.unix, got, v.code)
		}
	}
	now := time.Unix(1234567890, 0)
	for step := -2; step <= 2; step++ {
		code := TOTPCode(secret, now.Add(time.Duration(step)*30*time.Second))
		counter, ok := verifyTOTPCounter(secret, code, now, -1)
		if ok != (step >= -1 && step <= 1) {
			t.Fatalf("window %d", step)
		}
		if ok {
			if _, replay := verifyTOTPCounter(secret, code, now, counter); replay {
				t.Fatal("replay")
			}
		}
	}
	for _, code := range []string{"", "12345", "abcdef", "1234567"} {
		if _, ok := verifyTOTPCounter(secret, code, now, -1); ok {
			t.Fatal("invalid format")
		}
	}
}

func TestPendingExpiryAndBoundedMaps(t *testing.T) {
	s, _ := testServer(t)
	c := loginCookie(t, s, "")
	authRequest(s, "POST", "/admin/api/2fa/setup", `{"password":"correct-horse"}`, c)
	v := s.sessions[c.Value]
	code := TOTPCode(v.pending, time.Now())
	v.pendingExpires = time.Now().Add(-time.Second)
	if w := authRequest(s, "POST", "/admin/api/2fa/enable", `{"code":"`+code+`"}`, c); w.Code != 400 {
		t.Fatal("expired setup accepted")
	}
	s.authFailures = 0 // deliberate failure above must not throttle the real login below
	for i := 0; i < authMapLimit; i++ {
		s.sessions[string(rune(i))] = &adminSession{binding: v.binding, expires: time.Now().Add(time.Hour)}
	}
	if w := authRequest(s, "POST", "/admin/api/login", `{"username":"admin","password":"correct-horse"}`, nil); w.Code != 503 {
		t.Fatal("session limit")
	}
}

func TestTOTPReplayAtomicAndPersisted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := GenerateTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.Admin.Username, c.Server.Admin.Password = "admin", "correct-horse"
		c.Server.Admin.TOTPSecret = secret
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s := &Server{Cfg: cfg}
	body := `{"username":"admin","password":"correct-horse","code":"` + TOTPCode(secret, time.Now()) + `"}`
	var wg sync.WaitGroup
	results := make(chan int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); results <- authRequest(s, "POST", "/admin/api/login", body, nil).Code }()
	}
	wg.Wait()
	close(results)
	successes := 0
	for code := range results {
		if code == 200 {
			successes++
		} else if code != 401 {
			t.Fatalf("status %d", code)
		}
	}
	if successes != 1 {
		t.Fatalf("accepted the same code %d times", successes)
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if w := authRequest(&Server{Cfg: reloaded}, "POST", "/admin/api/login", body, nil); w.Code != 401 {
		t.Fatal("replay accepted after restart")
	}
}

func TestSessionPersistsAcrossRestartAndAllowsForwardedHTTPS(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.Admin.Username, c.Server.Admin.Password = "admin", "correct-horse"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	s1 := &Server{Cfg: cfg, UI: []byte("<html>panel</html>"), Login: []byte("<html>login</html>")}
	c := loginCookie(t, s1, "")

	// Simulate gateway restart with a brand new Server instance reading the same config directory.
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s2 := &Server{Cfg: reloaded, UI: []byte("<html>panel</html>"), Login: []byte("<html>login</html>")}
	if w := authRequest(s2, "GET", "/admin/api/state", "", c); w.Code != 200 {
		t.Fatalf("expected session to stay authorized after restart, got %d %s", w.Code, w.Body.String())
	}

	// Same-origin checks must work behind an HTTPS reverse proxy without breaking cross-origin rejection.
	rProxy := httptest.NewRequest("POST", "/admin/api/logout", nil)
	rProxy.Host = "10.10.10.95:1000"
	rProxy.Header.Set("X-Aisense-Request", "1")
	rProxy.Header.Set("X-Forwarded-Proto", "https")
	rProxy.Header.Set("X-Forwarded-Host", "panel.example.com")
	rProxy.Header.Set("Origin", "https://panel.example.com")
	rProxy.AddCookie(c)
	wProxy := httptest.NewRecorder()
	s2.Handle(wProxy, rProxy)
	if wProxy.Code != 200 {
		t.Fatalf("expected proxied HTTPS same-origin logout to succeed, got %d %s", wProxy.Code, wProxy.Body.String())
	}

	// Logout on restarted server also revokes persisted session across another restart.
	s3 := &Server{Cfg: reloaded, UI: []byte("<html>panel</html>"), Login: []byte("<html>login</html>")}
	if w := authRequest(s3, "GET", "/admin/api/state", "", c); w.Code != 401 {
		t.Fatalf("expected logged-out persisted session to be revoked across restart, got %d", w.Code)
	}
}
