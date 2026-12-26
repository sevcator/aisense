package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
)

func TestGatewayTimeoutDoesNotMasqueradeAsProviderRateLimit(t *testing.T) {
	// Hermes matches these words anywhere in the API error text, even when
	// the actual response is HTTP 504. Keep mixed upstream reasons in logs.
	// https://github.com/NousResearch/hermes-agent/blob/main/gateway/run.py
	providerRate := regexp.MustCompile(`(?i)(rate\s+limit|rate-limited|\b429\b|quota|usage\s+limit)`)
	for _, exact := range []bool{false, true} {
		t.Run(map[bool]string{false: "automatic", true: "exact"}[exact], func(t *testing.T) {
			p := protocolGateway(t)
			summary := &attemptSummary{}
			summary.add("private-account-one", "quota")
			summary.add("private-account-two", "rate_limit")
			summary.add("private-account-three", "auth")
			ctx := context.WithValue(context.Background(), requestAttemptsKey{}, summary)
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
			if exact {
				r = r.WithContext(context.WithValue(r.Context(), exactModelKey{}, "deepseek-v4-flash"))
			}
			w := httptest.NewRecorder()
			writer, _, finish := p.withRequestStartTimeout(w, r, jsonErr)
			writer.(*requestStartWriter).guard.cancel()
			finish()
			var response struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if w.Code != 504 || response.Error.Type != "request_start_timeout" {
				t.Fatal("routing timeout lost its HTTP/error classification", w.Code, response.Error.Type)
			}
			if providerRate.Match(w.Body.Bytes()) {
				t.Fatal("a mixed routing timeout is presented as a provider rate limit", w.Body.String())
			}
		})
	}
}
