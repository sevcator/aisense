package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProcessShutdownRequiresLocalAdminPost(t *testing.T) {
	for _, tc := range []struct {
		name, method, remote string
		auth, available      bool
		want                 int
	}{
		{"local", "POST", "127.0.0.1:1234", true, true, 202},
		{"ipv6", "POST", "[::1]:1234", true, true, 202},
		{"no-auth", "POST", "127.0.0.1:1234", false, true, 401},
		{"remote", "POST", "192.0.2.4:1234", true, true, 403},
		{"malformed", "POST", "invalid", true, true, 403},
		{"get", "GET", "127.0.0.1:1234", true, true, 404},
		{"not-wired", "POST", "127.0.0.1:1234", true, false, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testServer(t)
			called := false
			if tc.available {
				s.Shutdown = func() { called = true }
			}
			r := httptest.NewRequest(tc.method, "/admin/api/process/shutdown", nil)
			r.RemoteAddr = tc.remote
			r.Header.Set("X-Forwarded-For", "127.0.0.1")
			if tc.auth {
				r.SetBasicAuth("admin", "correct-horse")
			}
			w := httptest.NewRecorder()
			s.Handle(w, r)
			if w.Code != tc.want || called != (tc.want == http.StatusAccepted) {
				t.Fatalf("unexpected process control result: status=%d shutdown=%t", w.Code, called)
			}
		})
	}
}
