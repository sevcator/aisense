package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

const missingSessionReply = `{"error":{"message":"Request is missing x-opencode-session and cannot be routed efficiently.","type":"MissingSessionID"},"type":"error"}`

func TestMissingProviderSessionRequiresExplicitEvidence(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{400, missingSessionReply, true},
		{422, `{"error":{"message":"Required header x-opencode-session is missing"}}`, true},
		{428, `{"message":"x-opencode-session is required"}`, true},
		{200, missingSessionReply, false}, {401, missingSessionReply, false}, {402, missingSessionReply, false},
		{403, missingSessionReply, false}, {429, missingSessionReply, false},
		{400, `{"error":{"message":"Free tier requires x-opencode-session header","type":"FreeTierError"}}`, false},
		{400, `{"error":{"message":"Required header x-opencode-session","type":"FreeUsageLimitError"}}`, false},
		{400, `{"error":{"message":"Required header x-opencode-session","type":"AccessDenied"}}`, false},
		{400, `{"error":{"message":"Invalid API key; required x-opencode-session header","type":"authentication_error"}}`, false},
		{400, `{"error":{"message":"Quota exhausted; required x-opencode-session header"}}`, false},
		{400, `{"error":{"message":"Unknown parameter x-opencode-session"}}`, false},
		{400, `{"error":{"message":"Missing session_id body field"}}`, false},
		{400, `{"choices":[{"message":{"content":"missing x-opencode-session"}}]}`, false},
		{400, `<html>Missing x-opencode-session header</html>`, false},
		{400, `{"error":{"message":"missing x-opencode-session`, false},
		{400, `{"error":{"message":"missing x-opencode-session"},"padding":"` + strings.Repeat("x", sessionErrorLimit) + `"}`, false},
	} {
		if got := missingProviderSession(tc.status, []byte(tc.body)); got != tc.want {
			t.Fatalf("wrong missing-session classification: status=%d want=%v", tc.status, tc.want)
		}
	}
}

func TestRelaySessionHeaderIsRepairedAndLearned(t *testing.T) {
	var mu sync.Mutex
	var sessions, credentials, identities []string
	var bodies [][]byte
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sessions = append(sessions, r.Header.Get("X-Opencode-Session"))
		credentials = append(credentials, r.Header.Get("Authorization"))
		identities = append(identities, r.Header.Get("X-Opencode-Client"))
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-Opencode-Session") == "" {
			w.WriteHeader(400)
			io.WriteString(w, missingSessionReply)
			return
		}
		io.WriteString(w, openaiReply)
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{ID: "relay", Enabled: true, Type: "openai", BaseURL: api.URL, AuthMode: "swap", APIKeys: []string{"fixture-provider"}, Models: []string{"fixture", "other"}})
	for _, body := range []string{
		`{"model":"fixture","messages":[{"role":"user","content":"Synthetic relay root."}],"tools":[{"type":"function","function":{"name":"fixture"}}]}`,
		`{"model":"other","messages":[{"role":"user","content":"Synthetic relay root."},{"role":"assistant","content":"OK"},{"role":"user","content":"Next turn."}]}`,
	} {
		w := exactRequest(p, "openai", body)
		if w.Code != 200 {
			t.Fatalf("relay session repair failed: %d", w.Code)
		}
	}
	if len(sessions) != 3 || sessions[0] != "" || sessions[1] == "" || sessions[1] != sessions[2] {
		t.Fatal("relay did not learn stable session affinity")
	}
	if !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatal("session repair changed the model request")
	}
	for i := range credentials {
		if credentials[i] != "Bearer fixture-provider" {
			t.Fatal("repair changed credential")
		}
		if i > 0 && identities[i] != "aisense" {
			t.Fatal("repair forged a client identity")
		}
	}
}

func TestRelaySessionRepairIsBoundedAndPreservesProvidedSession(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprint(existing), func(t *testing.T) {
			var sessions []string
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sessions = append(sessions, r.Header.Get("X-Opencode-Session"))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(400)
				io.WriteString(w, missingSessionReply)
			}))
			defer api.Close()
			p := protocolGateway(t, &config.Upstream{ID: "relay", Enabled: true, Type: "openai", BaseURL: api.URL, AuthMode: "none", Models: []string{"fixture"}})
			for range 2 {
				r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"fixture","messages":[{"role":"user","content":"Synthetic root."}]}`))
				r.Header.Set("Authorization", "Bearer client-key")
				r.Header.Set("X-Aisense-Routing", "exact")
				if existing {
					r.Header.Set("X-Opencode-Session", "ses_actual_client")
				}
				p.ServeOpenAI(httptest.NewRecorder(), r)
			}
			if existing {
				if len(sessions) != 2 || sessions[0] != "ses_actual_client" || sessions[1] != "ses_actual_client" {
					t.Fatal("an existing session was replaced or retried")
				}
			} else if len(sessions) != 3 || sessions[0] != "" || sessions[1] == "" || sessions[1] != sessions[2] {
				t.Fatal("missing-session repair looped or rotated affinity")
			}
		})
	}
}

func TestRelayProbeRepairsSessionAndPreservesUnmatchedErrorBody(t *testing.T) {
	var sessions []string
	var oversize bool
	large := strings.Repeat("error payload ", 10_000)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sessions = append(sessions, r.Header.Get("X-Opencode-Session"))
		w.Header().Set("Content-Type", "application/json")
		if oversize {
			w.WriteHeader(400)
			io.WriteString(w, large)
			return
		}
		if r.Header.Get("X-Opencode-Session") == "" {
			w.WriteHeader(400)
			io.WriteString(w, missingSessionReply)
			return
		}
		io.WriteString(w, openaiReply)
	}))
	defer api.Close()
	p := protocolGateway(t)
	up := &config.Upstream{ID: "probe", Type: "openai", BaseURL: api.URL, AuthMode: "swap"}
	for _, body := range []string{
		`{"model":"fixture","messages":[{"role":"user","content":"Synthetic probe root."}]}`,
		`{"model":"fixture","messages":[{"role":"user","content":[{"type":"text","text":"Synthetic probe root."}]},{"role":"assistant","content":"OK"}]}`,
	} {
		resp, err := p.TestRequest(context.Background(), up, "fixture-key", "chat/completions", []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatal("probe session repair failed")
		}
	}
	if len(sessions) != 3 || sessions[0] != "" || sessions[1] == "" || sessions[1] != sessions[2] {
		t.Fatal("probe changed its session or did not learn the relay")
	}
	oversize = true
	resp, err := p.TestRequest(context.Background(), &config.Upstream{ID: "unlearned", BaseURL: api.URL, AuthMode: "none"}, "", "chat/completions", []byte(`{"model":"fixture"}`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || string(got) != large || resp.StatusCode != 400 {
		t.Fatal("compatibility inspection truncated an unmatched error")
	}
}

func TestRelaySessionHintIsBoundedAndEndpointScoped(t *testing.T) {
	p := &Proxy{}
	up := &config.Upstream{ID: "relay", BaseURL: "https://relay.invalid/v1", AuthMode: "none"}
	p.rememberSessionRequirement(up)
	if !p.providerSessionRequired(up) {
		t.Fatal("session requirement was not learned")
	}
	changed := *up
	changed.BaseURL = "https://other.invalid/v1"
	if p.providerSessionRequired(&changed) {
		t.Fatal("session requirement crossed endpoints")
	}
	changed = *up
	changed.AuthMode = "swap"
	if p.providerSessionRequired(&changed) {
		t.Fatal("session requirement crossed authentication contexts")
	}
	p.sessionRequirements[up.ID] = sessionRequirement{identity: up.RoutingIdentity(), until: time.Now().Add(-time.Second)}
	if p.providerSessionRequired(up) {
		t.Fatal("expired session requirement remained active")
	}
	for i := 0; i < maxSessionRequirements+20; i++ {
		p.rememberSessionRequirement(&config.Upstream{ID: fmt.Sprint(i), BaseURL: "https://relay.invalid/v1", AuthMode: "none"})
	}
	if len(p.sessionRequirements) > maxSessionRequirements {
		t.Fatal("session hint storage is unbounded")
	}
}

func TestRelaySessionRepairSharesProviderStartupAllowance(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(650 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-Opencode-Session") == "" {
			w.WriteHeader(400)
			io.WriteString(w, missingSessionReply)
			return
		}
		io.WriteString(w, openaiReply)
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{ID: "relay", Enabled: true, Type: "openai", BaseURL: api.URL, AuthMode: "none", Models: []string{"fixture"}})
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"model":"fixture","messages":[{"role":"user","content":"Synthetic root."}]}`)
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r = p.withUpstreamStartBudget(withStartRoute(r, p.Cfg.Get().Upstreams[0], "fixture"), len(body))
	_, err := p.forwardOnceWithKey(p.Cfg.Get().Upstreams[0], "openai", "/v1", r, body, nil, httptest.NewRecorder(), "")
	if !errors.Is(err, errResponseStartTimeout) {
		t.Fatalf("session repair renewed the provider startup allowance: %v", err)
	}
}

func TestConcurrentRelayProbesEachRepairTheirOwnMissingHeader(t *testing.T) {
	var missing atomic.Int32
	var answered atomic.Int32
	both := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-Opencode-Session") == "" {
			if missing.Add(1) == 2 {
				close(both)
			}
			select {
			case <-both:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(400)
			io.WriteString(w, missingSessionReply)
			return
		}
		answered.Add(1)
		io.WriteString(w, openaiReply)
	}))
	defer api.Close()
	p := protocolGateway(t)
	up := &config.Upstream{ID: "probe", Type: "openai", BaseURL: api.URL, AuthMode: "none"}
	errors := make(chan error, 2)
	for _, root := range []string{"first", "second"} {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			resp, err := p.TestRequest(ctx, up, "", "chat/completions", []byte(`{"model":"fixture","messages":[{"role":"user","content":"`+root+`"}]}`))
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					err = fmt.Errorf("status %d", resp.StatusCode)
				}
			}
			errors <- err
		}()
	}
	for range 2 {
		if err := <-errors; err != nil {
			t.Fatal(err)
		}
	}
	if missing.Load() != 2 || answered.Load() != 2 {
		t.Fatal("concurrent learning lost a request's repair")
	}
}

func TestRelayProbeRepairsLogicalErrorAndLeavesCompletionTextAlone(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/completion/chat/completions" {
			io.WriteString(w, `{"choices":[{"message":{"content":"missing x-opencode-session"}}]}`)
			return
		}
		if r.Header.Get("X-Opencode-Session") == "" {
			io.WriteString(w, missingSessionReply)
			return
		}
		io.WriteString(w, openaiReply)
	}))
	defer api.Close()
	p := protocolGateway(t)
	for _, path := range []string{"logical", "completion"} {
		resp, err := p.TestRequest(context.Background(), &config.Upstream{ID: path, BaseURL: api.URL + "/" + path, AuthMode: "none"}, "", "chat/completions", []byte(`{"model":"fixture","messages":[{"role":"user","content":"Synthetic root."}]}`))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || len(body) == 0 {
			t.Fatal("probe response was not preserved")
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("logical error was not repaired or ordinary answer was replayed: %d", calls.Load())
	}
}

func TestRelayProbeReturnsBeforeOpenEndedJSONBody(t *testing.T) {
	release := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-release:
			io.WriteString(w, openaiReply)
		case <-r.Context().Done():
		}
	}))
	defer api.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	type result struct {
		resp *http.Response
		err  error
	}
	results := make(chan result, 1)
	p := protocolGateway(t)
	go func() {
		resp, err := p.TestRequest(ctx, &config.Upstream{ID: "streaming", BaseURL: api.URL, AuthMode: "none"}, "", "chat/completions", []byte(`{"model":"fixture"}`))
		results <- result{resp: resp, err: err}
	}()
	select {
	case got := <-results:
		if got.err != nil {
			t.Fatal(got.err)
		}
		got.resp.Body.Close()
		if got.resp.StatusCode != http.StatusOK || got.resp.ContentLength != -1 {
			t.Fatal("fixture did not return an open-ended JSON response")
		}
	case <-time.After(time.Second):
		t.Fatal("session inspection buffered an open-ended successful response")
	}
}
