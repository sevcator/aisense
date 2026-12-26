package upstreamerror

import (
	"strings"
	"testing"
)

func TestErrorExtractionIgnoresCompletionsAndIncompleteEvents(t *testing.T) {
	for _, body := range []string{
		`{"choices":[{"message":{"content":"invalid api key; insufficient credits"}}]}`,
		`{"messages":[{"role":"user","content":"invalid api key"}]}`,
		"data: {\"error\":{\"message\":\"invalid api key\"}}",
		`{"error":{"message":"invalid api key"}`,
	} {
		if got := ErrorText([]byte(body)); got != "" {
			t.Fatalf("non-error content extracted: %q", got)
		}
	}
	complete := []byte("data: {\"error\":\n" + "data: {\"message\":\"Authentication Failed\"}}\n\n")
	if !HasErrorEnvelope(complete) || !AuthenticationEvidence(400, ErrorText(complete)) {
		t.Fatal("complete multiline error lost")
	}
	if got := ErrorText([]byte(strings.Repeat("x", (64<<10)+1))); got != "" {
		t.Fatal("unbounded error read")
	}
}

func TestFailureEnvelopeRequiresAnErrorWithoutCompletion(t *testing.T) {
	if !HasErrorEnvelope([]byte(`{"code":401,"msg":"Authentication Failed","success":false}`)) {
		t.Fatal("disguised failure lost")
	}
	if HasErrorEnvelope([]byte(`{"choices":[{"message":{"content":"ok"}}],"success":false,"message":"account credits"}`)) {
		t.Fatal("completion misread as error")
	}
}

func TestNamedValidationCannotBeReadAsAccountFailure(t *testing.T) {
	if !NamesTheMistake([]byte(`{"error":{"type":"invalid_request_error","code":"invalid_api_key","message":"Unknown parameter: credit_limit"}}`)) {
		t.Fatal("field diagnostic lost precedence")
	}
	if NamesTheMistake([]byte(`{"error":{"type":"invalid_request_error","code":"invalid_api_key","message":"Authentication Failed"}}`)) {
		t.Fatal("account error became validation")
	}
}
