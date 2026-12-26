package upstreamerror

import (
	"strings"
	"testing"
)

func TestErrorCodeReadsBoundedStructuredErrorsOnly(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"error":{"code":"1113","message":"balance overdue"}}`, "1113"},
		{`{"error":{"code":1302}}`, "1302"},
		{`{"code":1308,"msg":"limit","success":false}`, "1308"},
		{"data: {\"error\":{\"code\":1305}}\n\n", "1305"},
		{"data: {\"error\":{\"code\":1305}}", ""},
		{`{"choices":[{"message":{"content":"code 1113"}}],"code":1113}`, ""},
		{`{"messages":[{"role":"user","content":"1113"}],"code":1113}`, ""},
		{`{"error":{"code":1310}`, ""},
		{strings.Repeat("x", 64<<10) + `{"error":{"code":1302}}`, ""},
	} {
		if got := ErrorCode([]byte(tc.body)); got != tc.want {
			t.Fatalf("code=%q, want %q for %.100s", got, tc.want, tc.body)
		}
	}
}
