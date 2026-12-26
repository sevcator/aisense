package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/admin"
	"aisense/internal/config"
)

type output struct {
	bytes.Buffer
	cancel context.CancelFunc
}

func (w *output) Write(p []byte) (int, error) {
	if w.cancel != nil && bytes.Contains(p, []byte("result id=")) {
		w.cancel()
	}
	return w.Buffer.Write(p)
}

func TestCLI(t *testing.T) {
	dir := t.TempDir()
	cfgPath, outPath := filepath.Join(dir, "config.json"), filepath.Join(dir, "reports", "report.json")
	var scenario atomic.Value
	var calls, batches, states atomic.Int32
	scenario.Store("complete")
	secret, id := "JBSWY3DPEHPK3PXP", "https://private-sentinel@host/?token=private-sentinel"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		which := scenario.Load().(string)
		if r.Header.Get("X-Aisense-Request") != "1" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Authorization") != "" {
			t.Error("incorrect request headers")
		}
		switch r.URL.Path {
		case "/panel/admin/api/login":
			var login struct{ Username, Password, Code string }
			if json.NewDecoder(r.Body).Decode(&login) != nil || login.Username != "fixture-user" || login.Password != "private-sentinel" || !admin.VerifyTOTP(secret, login.Code) {
				t.Error("incorrect session login")
			}
			if which == "redirect" {
				http.Redirect(w, r, "/leak", http.StatusTemporaryRedirect)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "aisense_session", Value: "private-sentinel", Path: "/panel/"})
		case "/panel/admin/api/state":
			if _, err := r.Cookie("aisense_session"); err != nil {
				t.Error("missing session cookie")
			}
			if states.Add(1) == 1 || which == "ignored" {
				fmt.Fprintf(w, `{"upstreams":[{"id":%q,"enabled":false,"api_keys":["private-sentinel","private-sentinel-2"],"key_blocked_models":{"private-sentinel":["https://private-sentinel"]}}]}`, id)
			} else {
				fmt.Fprint(w, `{"upstreams":[]}`)
			}
		case "/panel/admin/api/upstreams/test-all/stream":
			batches.Add(1)
			b, _ := io.ReadAll(r.Body)
			var req event
			_ = json.Unmarshal(b, &req)
			expected := map[string]any{"include_disabled": true, "ignore_limited": which != "ignore-off", "tasks": map[string]bool{"delete_invalid": true}, "checks": req.Checks, "confirm": true}
			if which == "selected" {
				expected["ids"] = []string{id}
			}
			want, _ := json.Marshal(expected)
			if !bytes.Equal(b, want) || req.Checks == nil || req.Checks.Models != (req.Checks.Mode == "list_models") || req.Checks.Responses != (req.Checks.Mode != "list_models") || r.Header.Get("Accept") != "application/x-ndjson" {
				t.Error("incorrect batch contract")
				return
			}
			if which == "http_error" {
				http.Error(w, "private-sentinel https://private-sentinel", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
			if which == "scope" {
				req.Checks.MaxModels = 0
			}
			enc := json.NewEncoder(w)
			_ = enc.Encode(event{Type: "start", counts: counts{Total: 1}, Checks: req.Checks})
			if which == "ignored" {
				_ = enc.Encode(event{Type: "result", counts: counts{Total: 1, Completed: 1, Ignored: 1}, Result: &result{diagnostic: diagnostic{ID: id, Valid: "ignored"}, IgnoredLimited: true}})
				_ = enc.Encode(event{Type: "complete", counts: counts{Total: 1, Completed: 1, Ignored: 1}, Checks: req.Checks})
				return
			}
			fmt.Fprintf(w, "{\"type\":\"result\",\"total\":1,\"completed\":1,\"fail_count\":1,\"result\":{\"id\":%q,\"valid\":\"no\",\"requests\":3,\"response\":\"private-sentinel\",\"diagnostics\":[{\"id\":%q,\"check\":\"private-sentinel\",\"valid\":\"private-sentinel\",\"reason\":\"private-sentinel\"}]}}\n", id, id)
			w.(http.Flusher).Flush()
			switch which {
			case "cancel":
				<-r.Context().Done()
			case "error":
				fmt.Fprintln(w, `{"type":"error","error":"private-sentinel https://private-sentinel"}`)
			case "eof", "scope":
			case "conflict":
				_ = enc.Encode(event{Type: "complete", counts: counts{Total: 1, Completed: 1, Failed: 1, Requests: 3, RejectedKeys: 2}, Checks: req.Checks, Conflicts: []conflict{{ID: id, Reason: "upstream settings or credentials changed during the test; private-sentinel"}}})
			default:
				_ = enc.Encode(event{Type: "complete", counts: counts{Total: 1, Completed: 1, Failed: 1, Requests: 3, Changed: 1}, Checks: req.Checks})
			}
		default:
			t.Error("unexpected endpoint or followed redirect")
		}
	}))
	defer s.Close()
	port, _ := strconv.Atoi(strings.TrimPrefix(s.URL, "http://127.0.0.1:"))
	c := config.Config{Server: config.ServerCfg{Admin: config.AdminCfg{Port: port, Path: " /panel/ ", Username: "fixture-user", Password: "private-sentinel", TOTPSecret: secret}}, Upstreams: []*config.Upstream{{Enabled: true, APIKeys: []string{"private-sentinel"}, Models: []string{"gpt-5", "vendor/gpt-5", "text-embedding-3"}}, {Enabled: false}}}
	b, _ := json.Marshal(c)
	if os.WriteFile(cfgPath, b, 0600) != nil || os.WriteFile(filepath.Join(dir, "tier-pricing.json"), []byte(`{"fetched_at":"2026-01-01T00:00:00Z","prices":{"x":{"source":"https://private-sentinel"}}}`), 0600) != nil {
		t.Fatal("fixture write failed")
	}
	var w output
	if err := run(context.Background(), []string{"-config", cfgPath, "-out", outPath, "-preview"}, &w); err != nil || calls.Load() != 0 || !strings.Contains(w.String(), `"configured_canonical_chat_families":1`) || !strings.Contains(w.String(), `"cached_ranking_sources":1`) || strings.Contains(w.String(), "private-sentinel") {
		t.Fatal("unsafe or incorrect preview")
	}
	for _, flags := range [][]string{nil, {"-confirm", "-max-models", "9"}, {"-confirm", "-max-models", "-1"}, {"-confirm", "-mode", "invalid"}} {
		if run(context.Background(), append([]string{"-config", cfgPath, "-out", outPath}, flags...), &w) == nil || calls.Load() != 0 {
			t.Fatal("unsafe flags accepted")
		}
	}
	if _, err := os.Stat(outPath); !os.IsNotExist(err) {
		t.Fatal("preview or refused invocation wrote a report")
	}
	for which, flags := range map[string][]string{"complete": nil, "selected": {"-ids", id}, "only_response": {"-mode", "only_response"}, "list_models": {"-mode", "list_models"}, "tool_call": {"-mode", "tool_call"}, "ignored": nil, "ignore-off": {"-ignore-limited=false"}, "all": {"-max-models", "0"}, "eight": {"-max-models", "8"}, "conflict": nil, "eof": nil, "error": nil, "http_error": nil, "scope": nil, "cancel": nil, "redirect": nil} {
		t.Run(which, func(t *testing.T) {
			scenario.Store(which)
			calls.Store(0)
			batches.Store(0)
			states.Store(0)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := &output{}
			if which == "cancel" {
				w.cancel = cancel
			}
			err := run(ctx, append([]string{"-config", cfgPath, "-out", outPath, "-confirm", "-timeout", "5s"}, flags...), w)
			b, readErr := os.ReadFile(outPath)
			var got report
			if readErr != nil || json.Unmarshal(b, &got) != nil || strings.Contains(string(b)+w.String()+fmt.Sprint(err), "private-sentinel") || batches.Load() > 1 {
				t.Fatal("unsafe or unreadable report")
			}
			complete := which == "complete" || which == "selected" || which == "only_response" || which == "list_models" || which == "tool_call" || which == "ignored" || which == "ignore-off" || which == "all" || which == "eight" || which == "conflict"
			if which == "conflict" && (len(got.Conflicts) != 1 || got.Conflicts[0].ID != safe(id) || got.Conflicts[0].Reason != "changed" || got.Counts.RejectedKeys != 2) {
				t.Fatalf("conflict not reported safely: %+v", got.Conflicts)
			}
			if (err == nil) != complete || got.CommitConfirmed != complete || (got.Cleanup != nil) != complete || (which == "redirect" && calls.Load() != 1) || (which == "cancel" && (got.State != "cancelled" || len(got.Results) != 1)) {
				t.Fatal("incorrect completion, cancellation, or cleanup claim")
			}
			if complete && which != "ignored" && (len(got.Cleanup.RemovedIDs) != 1 || got.Cleanup.RemovedIDs[0] != safe(id) || got.Cleanup.NetKeysRemoved != 2 || got.Cleanup.NetKeyBlocksAdded != -1 || states.Load() != 2 || got.Counts.Requests != 3 || (which == "complete" && got.Checks != (checks{Models: false, Responses: true, Mode: "create_file", MaxModels: 5})) || (which == "only_response" && got.Checks.Mode != "only_response") || (which == "all" && got.Checks.MaxModels != 0) || (which == "eight" && got.Checks.MaxModels != 8)) {
				t.Fatal("incorrect state diff")
			}
			if which == "ignored" && (got.Counts.Ignored != 1 || len(got.Cleanup.RemovedIDs) != 0 || got.Cleanup.NetKeysRemoved != 0 || got.Cleanup.NetKeyBlocksAdded != 0 || !got.Results[0].IgnoredLimited) {
				t.Fatal("ignored upstream counted as failed or modified")
			}
			if complete && got.IgnoreLimited != (which != "ignore-off") {
				t.Fatal("quota-ignore flag not retained")
			}
			if which == "list_models" && got.Checks.MaxModels != 0 {
				t.Fatal("model-list mode retained an inference limit")
			}
			st, _ := os.Stat(outPath)
			if runtime.GOOS != "windows" && st.Mode().Perm() != 0600 {
				t.Fatal("report is not private")
			}
		})
	}
}

func TestTOTPWaitAndSanitization(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := freshCode(ctx, config.AdminCfg{TOTPSecret: "JBSWY3DPEHPK3PXP", TOTPLastCounter: time.Now().Unix()/30 + 1})
	if err != context.Canceled {
		t.Fatal("reused two-factor step did not wait cancellably")
	}
	for _, id := range []string{"https://host/model", "x?key", "x@y", "x\ty", "x\ny", "x\x1by"} {
		if !strings.HasPrefix(safe(id), "redacted-") {
			t.Fatal("unsafe identifier retained")
		}
	}
}
