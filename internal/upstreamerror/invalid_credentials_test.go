package upstreamerror

import "testing"

func TestInvalidCredentialEvidenceRequiresAnExplicitCredentialRejection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		remove bool
	}{
		{"invalid", 401, `{"error":{"message":"Invalid API key"}}`, true},
		{"incorrect", 401, `{"error":{"message":"Incorrect API key provided"}}`, true},
		{"revoked", 403, `{"error":{"message":"API key has been revoked"}}`, true},
		{"expired", 401, `{"error":{"message":"Token is expired"}}`, true},
		{"google", 400, `{"error":{"message":"API key not valid. Please pass a valid API key."}}`, true},
		{"code", 401, `{"error":{"code":"invalid_api_key"}}`, true},
		{"bare unauthorized", 401, `{"error":{"message":"Unauthorized"}}`, false},
		{"bare authentication", 401, `{"error":{"message":"Authentication failed"}}`, false},
		{"wrong header", 401, `{"error":{"message":"Missing or invalid API key header"}}`, false},
		{"model access", 401, `{"error":{"message":"Invalid API key for model glm-5.3"}}`, false},
		{"provider key", 401, `{"error":{"message":"Upstream provider returned invalid API key"}}`, false},
		{"quota", 403, `{"error":{"message":"API key is disabled because credit balance is exhausted"}}`, false},
		{"rate", 429, `{"error":{"message":"invalid_api_key: too many requests"}}`, false},
		{"permission", 403, `{"error":{"message":"Permission denied"}}`, false},
		{"outage", 503, `{"error":{"message":"Invalid API key"}}`, false},
		{"completion", 401, `{"choices":[{"message":{"content":"Invalid API key"}}]}`, false},
		{"html", 401, `<html>Invalid API key</html>`, false},
		{"truncated", 401, `{"error":{"message":"invalid api key`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := InvalidCredentialEvidence(tc.status, ErrorText([]byte(tc.body))); got != tc.remove {
				t.Fatalf("remove=%v, want %v", got, tc.remove)
			}
		})
	}
}
