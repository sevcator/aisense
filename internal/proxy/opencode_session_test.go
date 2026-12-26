package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"aisense/internal/config"
)

func TestOpenCodeEndpointScope(t *testing.T) {
	for _, address := range []string{"https://opencode.ai/zen/go/v1", "https://OPENCODE.AI:443/inference/openai/v1", "https://go.opencode.ai/v1", "https://opencode.ai./v1"} {
		if !openCodeEndpoint(address) {
			t.Fatalf("OpenCode endpoint was not recognized: %s", address)
		}
	}
	for _, address := range []string{"https://fakeopencode.ai/v1", "https://opencode.ai.example/v1", "https://opencode.ai@elsewhere.example/v1", "https://example.test/opencode.ai/v1"} {
		if openCodeEndpoint(address) {
			t.Fatalf("unrelated endpoint was matched: %s", address)
		}
	}
}

func TestOpenCodeHeadersPreserveRealSessionsAndIdentifyGateway(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers http.Header
		want    string
	}{
		{"existing", http.Header{"X-Opencode-Session": {"ses_real"}, "X-Session-Affinity": {"ses_other"}, "User-Agent": {"hermes/0.21.6"}, "X-Opencode-Client": {"hermes"}}, "ses_real"},
		{"local", http.Header{"X-Aisense-Session": {"conversation-local"}}, "conversation-local"},
		{"native-affinity", http.Header{"X-Session-Affinity": {"ses_root"}, "X-Opencode-Session-Id": {"ses_child"}}, "ses_root"},
		{"native-session", http.Header{"X-Session-Id": {"session-native"}}, "session-native"},
		{"generic-session", http.Header{"Session-Id": {"session-generic"}}, "session-generic"},
		{"underscore-session", http.Header{"Session_id": {"session-underscore"}}, "session-underscore"},
		{"parent", http.Header{"X-Opencode-Parent-Session-Id": {"ses_parent"}, "X-Opencode-Session-Id": {"ses_child"}}, "ses_parent"},
		{"native-opencode", http.Header{"X-Opencode-Session-Id": {"ses_native"}}, "ses_native"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &Proxy{}
			r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
			r.Header = tc.headers.Clone()
			r.Header.Set("Authorization", "Bearer local-client-key")
			before := r.Header.Clone()
			up := &config.Upstream{BaseURL: "https://opencode.ai/zen/go/v1", AuthMode: "swap"}
			out, err := p.buildUpstreamRequest(up, "openai", r, []byte(`{"model":"fixture","messages":[]}`), up.BaseURL+"/chat/completions", "provider-key", nil)
			if err != nil {
				t.Fatal(err)
			}
			if out.Header.Get("X-Opencode-Session") != tc.want || out.Header.Get("Authorization") != "Bearer provider-key" || out.Header.Get("X-Aisense-Session") != "" {
				t.Fatal("session or authentication forwarding was incorrect")
			}
			if !reflect.DeepEqual(before, r.Header) {
				t.Fatal("client headers were mutated")
			}
			if tc.name == "existing" {
				if out.Header.Get("User-Agent") != "hermes/0.21.6" || out.Header.Get("X-Opencode-Client") != "hermes" {
					t.Fatal("real client identity was replaced")
				}
			} else if out.Header.Get("User-Agent") != aisenseUserAgent || out.Header.Get("X-Opencode-Client") != "aisense" {
				t.Fatal("gateway did not identify itself")
			}
		})
	}
}

func TestProviderSessionSurvivesTurnsModelsAdaptersAndRetries(t *testing.T) {
	requests := []string{
		`{"model":"glm-5.3-flash","messages":[{"role":"system","content":"Instructions."},{"role":"user","content":"Conversation root."}]}`,
		`{"model":"inkling-small","tools":[{"type":"function","function":{"name":"fixture"}}],"messages":[{"content":"Conversation root.","role":"user"},{"role":"assistant","content":"working"},{"role":"user","content":"Next turn."}]}`,
		`{"model":"other","messages":[{"role":"user","content":[{"type":"text","text":"Conversation root."}]}]}`,
		`{"model":"other","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Conversation root."}]}]}`,
		`{"model":"other","input":"Conversation root."}`,
	}
	id := ""
	for _, body := range requests {
		r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		prepared, err := withProviderSession(r, []byte(body), "tenant-a")
		if err != nil {
			t.Fatal(err)
		}
		got, _ := prepared.Context().Value(providerSessionKey{}).(string)
		if id == "" {
			id = got
		}
		if got != id || !regexp.MustCompile(`^ses_[0-9a-f]{64}$`).MatchString(got) {
			t.Fatal("conversation affinity changed across turns or formats")
		}
		adapted, err := withProviderSession(prepared, []byte(`{"messages":[{"role":"user","content":"Adapted body."}]}`), "changed-credential")
		if err != nil || adapted.Context().Value(providerSessionKey{}) != id {
			t.Fatal("retry replaced captured affinity")
		}
	}
	for _, tc := range []struct{ scope, body string }{
		{"tenant-b", requests[0]},
		{"tenant-a", `{"messages":[{"role":"user","content":"Another conversation."}]}`},
	} {
		r, err := withProviderSession(httptest.NewRequest("POST", "/v1/chat/completions", nil), []byte(tc.body), tc.scope)
		if err != nil || r.Context().Value(providerSessionKey{}) == id {
			t.Fatal("separate client or conversation reused affinity")
		}
	}
}

func TestProviderSessionUsesExplicitMetadataAndIsolatesDetachedChecks(t *testing.T) {
	for _, body := range []string{`{"metadata":{"session_id":"explicit"}}`, `{"metadata":{"conversation_id":"explicit"}}`, `{"conversation":"explicit"}`, `{"conversation":{"id":"explicit"}}`} {
		r, err := withProviderSession(httptest.NewRequest("POST", "/", nil), []byte(body), "tenant")
		if err != nil || r.Context().Value(providerSessionKey{}) != "explicit" {
			t.Fatal("explicit conversation identifier was lost")
		}
	}
	previous := ""
	for _, body := range []string{"", `{}`, `{"messages":[{"role":"user","content":[]}]}`} {
		r, err := withProviderSession(httptest.NewRequest("POST", "/v1/chat/completions", nil), []byte(body), "tenant")
		if err != nil {
			t.Fatal(err)
		}
		got := r.Context().Value(providerSessionKey{}).(string)
		if got == previous || got == "" {
			t.Fatal("detached checks shared a conversation")
		}
		previous = got
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("X-Opencode-Session", "invalid\r\nheader")
	if _, err := withProviderSession(r, nil, "tenant"); err == nil {
		t.Fatal("invalid session header was accepted")
	}
}

func TestOpenCodeCompatibilityDoesNotChangeOtherProviders(t *testing.T) {
	p := &Proxy{}
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r.Header.Set("X-Aisense-Session", "internal-session")
	r, _ = withProviderSession(r, []byte(`{"messages":[{"role":"user","content":"hello"}]}`), "tenant")
	up := &config.Upstream{BaseURL: "https://other.invalid/v1", AuthMode: "none"}
	out, err := p.buildUpstreamRequest(up, "openai", r, []byte(`{}`), up.BaseURL+"/chat/completions", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Header.Get("X-Opencode-Session") != "" || out.Header.Get("X-Opencode-Client") != "" || out.Header.Get("X-Aisense-Session") != "" || out.Header.Get("User-Agent") != "OpenAI/Python 1.99.0" {
		t.Fatal("OpenCode adaptation affected an unrelated provider")
	}
}

type sessionTestTransport func(*http.Request) (*http.Response, error)

func (f sessionTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func sessionTestResponse(r *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

func TestLiveOpenCodeRoutingPreservesSessionThroughFailover(t *testing.T) {
	p := protocolGateway(t,
		&config.Upstream{ID: "first", Type: "openai", Enabled: true, Priority: 1, AuthMode: "swap", APIKeys: []string{"provider-first"}, BaseURL: "https://opencode.ai/zen/go/v1", Models: []string{"glm-5.3-flash", "inkling-small"}},
		&config.Upstream{ID: "second", Type: "openai", Enabled: true, Priority: 2, AuthMode: "swap", APIKeys: []string{"provider-second"}, BaseURL: "https://go.opencode.ai/v1", Models: []string{"glm-5.3-flash", "inkling-small"}})
	var mu sync.Mutex
	var sessions []string
	firstRejected := false
	p.clients[directClientKey] = &http.Client{Transport: sessionTestTransport(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		sessions = append(sessions, r.Header.Get("X-Opencode-Session"))
		if r.Header.Get("User-Agent") != aisenseUserAgent || r.Header.Get("X-Opencode-Client") != "aisense" {
			t.Error("gateway misidentified itself")
		}
		if r.URL.Hostname() == "opencode.ai" {
			firstRejected = true
			return sessionTestResponse(r, 403, `{"error":{"message":"OpenCode's free tier can only be used from within OpenCode","type":"FreeTierError"}}`), nil
		}
		model := modelOf(r)
		body, _ := json.Marshal(map[string]any{"model": model, "choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": "OK"}}}})
		return sessionTestResponse(r, 200, string(body)), nil
	})}
	for _, body := range []string{
		`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"Session root."}]}`,
		`{"model":"inkling-small","messages":[{"role":"user","content":"Session root."},{"role":"assistant","content":"OK"},{"role":"user","content":"Next turn."}]}`,
	} {
		w := exactRequest(p, "openai", body)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "OK") {
			t.Fatalf("session-compatible routing failed: %d", w.Code)
		}
	}
	if !firstRejected || len(sessions) < 3 {
		t.Fatal("failover was not exercised")
	}
	for _, id := range sessions {
		if id == "" || id != sessions[0] {
			t.Fatal("retry or model change rotated the session")
		}
	}
	if len(p.Cfg.Get().Upstreams[0].APIKeys) != 1 {
		t.Fatal("client access rejection deleted an upstream key")
	}
}

func TestOpenCodeProbeSharesSessionAcrossToolConversation(t *testing.T) {
	p := protocolGateway(t)
	var sessions []string
	p.clients[directClientKey] = &http.Client{Transport: sessionTestTransport(func(r *http.Request) (*http.Response, error) {
		sessions = append(sessions, r.Header.Get("X-Opencode-Session"))
		return sessionTestResponse(r, 200, `{"choices":[{"message":{"content":"OK"}}]}`), nil
	})}
	up := &config.Upstream{ID: "probe", Type: "openai", BaseURL: "https://opencode.ai/zen/go/v1", AuthMode: "swap"}
	for _, body := range []string{
		`{"model":"fixture","messages":[{"role":"user","content":"Unique synthetic probe."}]}`,
		`{"model":"fixture","messages":[{"role":"user","content":[{"type":"text","text":"Unique synthetic probe."}]},{"role":"assistant","content":"working"},{"role":"user","content":"Tool result."}]}`,
	} {
		resp, err := p.TestRequest(context.Background(), up, "provider-key", "chat/completions", []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if len(sessions) != 2 || sessions[0] == "" || sessions[0] != sessions[1] {
		t.Fatal("tool probe changed its conversation affinity")
	}
}
