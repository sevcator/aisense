package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBasicAuthThrottledOnRepeatedFailures(t *testing.T) {
	srv, _ := testServer(t)

	// First failed BasicAuth attempt returns 401 and starts throttle window.
	req1 := httptest.NewRequest(http.MethodGet, "/admin/api/state", nil)
	req1.SetBasicAuth("admin", "wrong-password")
	rec1 := httptest.NewRecorder()
	srv.Handle(rec1, req1)
	if rec1.Code != http.StatusUnauthorized {
		t.Fatalf("first bad BasicAuth status = %d, want 401", rec1.Code)
	}

	// Immediate second BasicAuth attempt must be throttled with 429 + Retry-After.
	req2 := httptest.NewRequest(http.MethodGet, "/admin/api/state", nil)
	req2.SetBasicAuth("admin", "wrong-password-2")
	rec2 := httptest.NewRecorder()
	srv.Handle(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("second rapid BasicAuth status = %d, want 429", rec2.Code)
	}
	if rec2.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on throttled BasicAuth response")
	}
}

func TestAdminSecurityHeadersPresent(t *testing.T) {
	srv, _ := testServer(t)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	srv.Handle(rec, req)

	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("X-Frame-Options = %q, want DENY", got)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q, want no-referrer", got)
	}
}
