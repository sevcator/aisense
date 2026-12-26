package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"aisense/internal/config"
	"aisense/internal/protocol"
)

func TestSafetyIncompleteProbeCannotInvalidate(t *testing.T) {
	for _, tc := range []struct {
		name, op, field, complete, body string
		tool                            bool
	}{
		{"chat-text", protocol.Chat, "finish_reason", "stop", `{"choices":[{"message":{"content":"probe-partial"}%s}]}`, false},
		{"chat-args", protocol.Chat, "finish_reason", "tool_calls", `{"choices":[{"message":{"tool_calls":[{"id":"call","type":"function","function":{"name":"write","arguments":"{\"filePath\":"}}]}%s}]}`, true},
		{"chat-wire-type", protocol.Chat, "finish_reason", "tool_calls", `{"choices":[{"message":{"tool_calls":[{"id":"call","type":"function","function":{"name":"write","arguments":{}}}]}%s}]}`, true},
		{"messages-text", protocol.Messages, "stop_reason", "end_turn", `{"type":"message","content":[{"type":"text","text":"probe-partial"}]%s}`, false},
		{"messages-args", protocol.Messages, "stop_reason", "tool_use", `{"type":"message","content":[{"type":"tool_use","id":"call","name":"write","input":{"filePath":null}}]%s}`, true},
	} {
		for _, stop := range []struct{ name, value, want string }{
			{"missing", "", "unknown"}, {"null", "null", "unknown"},
			{"unknown", `"provider_custom"`, "unknown"}, {"complete-control", fmt.Sprintf("%q", tc.complete), "invalid"},
		} {
			t.Run(tc.name+"/"+stop.name, func(t *testing.T) {
				p := modelTestProbe{reply: "probe-complete"}
				if tc.tool {
					p.tool = "write"
				}
				suffix := ""
				if stop.value != "" {
					suffix = fmt.Sprintf(",%q:%s", tc.field, stop.value)
				}
				if state, reason := p.validate(tc.op, []byte(fmt.Sprintf(tc.body, suffix))); state != stop.want || reason == "" {
					t.Fatalf("got %s (%s), want %s", state, reason, stop.want)
				}
			})
		}
	}
}

func TestSafetyFileRequestErrorsRetained(t *testing.T) {
	for _, tc := range []struct{ code, message, want string }{
		{"unsupported_parameter", "tool_choice is not supported", "unknown"},
		{"invalid_argument", "tools are unsupported", "unknown"},
		{"unsupported_operation", "tool calling is not supported", "skipped"},
	} {
		for _, op := range []string{protocol.Chat, protocol.Messages} {
			for _, field := range []string{"code", "type"} {
				t.Run(tc.code+"/"+op+"/"+field, func(t *testing.T) {
					body := fmt.Sprintf(`{"error":{%q:%q,"message":%q}}`, field, tc.code, tc.message)
					send := func(context.Context, string, []byte) (*http.Response, error) {
						return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(body))}, nil
					}
					if state, reason := testModelResponse(context.Background(), send, op, "opaque-model", testCreateFile); state != tc.want {
						t.Fatalf("got %s (%s), want %s", state, reason, tc.want)
					}
				})
			}
		}
	}
}

func TestSafetyExplicitRejectionsInsideGenericRequestErrors(t *testing.T) {
	for _, tc := range []struct{ code, want string }{
		{"model_not_found", "invalid"}, {"model_retired", "invalid"},
		{"tools_not_supported", "invalid"}, {"unsupported_parameter", "unknown"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			body := fmt.Sprintf(`{"error":{"code":%q,"type":"invalid_request_error"}}`, tc.code)
			send := func(context.Context, string, []byte) (*http.Response, error) {
				return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(body))}, nil
			}
			if state, reason := testModelResponse(context.Background(), send, protocol.Chat, "opaque-model", testCreateFile); state != tc.want {
				t.Fatalf("got %s (%s), want %s", state, reason, tc.want)
			}
		})
	}
}

func TestSafetyInconclusiveMessagesStillAttempted(t *testing.T) {
	for _, chatCalls := range []int{2, 0} {
		for _, diagnostic := range []string{"model must be a string, not null", "max_tokens must be greater than 0"} {
			for _, success := range []bool{true, false} {
				t.Run(fmt.Sprintf("chat-confirmations=%d/%s/success=%t", chatCalls, diagnostic, success), func(t *testing.T) {
					s, cfg := testServer(t)
					var mu sync.Mutex
					calls := map[string]int{}
					api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						mu.Lock()
						defer mu.Unlock()
						if strings.HasSuffix(r.URL.Path, "/models") {
							_, _ = io.WriteString(w, `{"data":[{"id":"opaque-model"}]}`)
							return
						}
						var body map[string]any
						_ = json.NewDecoder(r.Body).Decode(&body)
						op := protocol.Chat
						if strings.HasSuffix(r.URL.Path, "/messages") {
							op = protocol.Messages
						}
						if body["messages"] == nil {
							if op == protocol.Chat && chatCalls == 0 {
								w.WriteHeader(404)
								return
							}
							message := diagnostic
							if op == protocol.Chat {
								message = "messages must be an array"
							}
							w.WriteHeader(400)
							_, _ = fmt.Fprintf(w, `{"error":{"message":%q}}`, message)
							return
						}
						calls[op]++
						if op == protocol.Messages && success {
							batchModelReply(w, body, op)
							return
						}
						w.WriteHeader(400)
						_, _ = io.WriteString(w, `{"error":{"code":"model_not_found"}}`)
					}))
					defer api.Close()
					if err := cfg.Update(func(c *config.Config) error {
						c.Upstreams = []*config.Upstream{{ID: "probe", Enabled: true, BaseURL: api.URL, APIKeys: []string{"fixture-key"}, Models: []string{"editor-model"}}}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					before, _ := json.Marshal(cfg.Get())
					w := runBatch(t, s, `{"tasks":{"delete_invalid":true},"checks":{"responses":true,"mode":"create_file"},"confirm":true}`)
					after, _ := json.Marshal(cfg.Get())
					want := `"unknown_count":1`
					if success {
						want = `"ok_count":1`
					}
					mu.Lock()
					defer mu.Unlock()
					if w.Code != 200 || !bytes.Equal(before, after) || calls[protocol.Chat] != chatCalls || calls[protocol.Messages] != 1 || !strings.Contains(w.Body.String(), want) || !strings.Contains(w.Body.String(), `"blocked":0`) {
						t.Fatalf("alternate inference lost or unconfirmed failure became invalid: calls=%v, %d %s", calls, w.Code, w.Body.String())
					}
				})
			}
		}
	}
}

func TestSafetyQuotaEvidenceStopsKeyAndDiscardsPlannedBlocks(t *testing.T) {
	for _, tc := range []struct {
		name, code, message string
		padding, limited    int
		nested, readFailure bool
	}{
		{"padded", "model_not_found", "daily limit reached", 70 << 10, 1, false, false},
		{"nested-quota", "model_retired", "retired", 70 << 10, 1, true, false},
		{"read-failure", "daily_limit_exceeded", "", 0, 1, false, true},
		{"oversized", "model_not_found", "retired", (1 << 20) + 1, 0, false, false},
		{"daily-code", "daily_limit_exceeded", "", 0, 1, false, false},
		{"weekly-code", "weekly_limit_exceeded", "", 0, 1, false, false},
	} {
		for _, status := range []int{200, 400, 403} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, status), func(t *testing.T) {
				s, cfg := testServer(t)
				// Put padding before the error so oversized evidence cannot identify its code.
				failure := fmt.Sprintf(`{"padding":%q,"error":{"code":%q,"message":%q}}`, strings.Repeat("x", tc.padding), tc.code, tc.message)
				if tc.nested {
					failure = fmt.Sprintf(`{"padding":%q,"error":{"code":%q,"message":%q,"detail":{"message":"weekly limit reached"},"reason":7}}`, strings.Repeat("x", tc.padding), tc.code, tc.message)
				}
				var mu sync.Mutex
				counts, inference := map[string]int{}, map[string]int{}
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
					if key == "" {
						key = r.Header.Get("X-Api-Key")
					}
					counts[key]++
					if strings.HasSuffix(r.URL.Path, "/models") {
						_, _ = io.WriteString(w, `{"data":[{"id":"a-bad"},{"id":"b-limited"},{"id":"c-later"}]}`)
						return
					}
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					if batchProbe(w, r, body) {
						return
					}
					raw, _ := body["model"].(string)
					inference[key+"/"+raw]++
					if key == "limited" && raw == "a-bad" {
						w.WriteHeader(400)
						_, _ = io.WriteString(w, `{"error":{"code":"model_not_found"}}`)
					} else if key == "limited" && raw == "b-limited" {
						if tc.readFailure {
							w.Header().Set("Content-Length", fmt.Sprint(len(failure)+16))
						}
						w.WriteHeader(status)
						_, _ = io.WriteString(w, failure)
					} else {
						batchModelReply(w, body, protocol.Chat)
					}
				}))
				defer api.Close()
				if err := cfg.Update(func(c *config.Config) error {
					c.Upstreams = []*config.Upstream{{ID: "probe", Enabled: true, BaseURL: api.URL, APIKeys: []string{"limited", "healthy"}, Models: []string{"editor-model"}, KeyBlockedModels: map[string][]string{config.KeyFingerprint("limited"): {"original-block"}}}}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				before, _ := json.Marshal(cfg.Get())
				w := runBatch(t, s, `{"tasks":{"delete_invalid":true},"checks":{"models":true,"responses":true,"mode":"create_file"},"confirm":true}`)
				after, _ := json.Marshal(cfg.Get())
				mu.Lock()
				defer mu.Unlock()
				want := map[string]int{"limited/a-bad": 2, "limited/b-limited": 1, "healthy/a-bad": 1, "healthy/b-limited": 1, "healthy/c-later": 1}
				if w.Code != 200 || !bytes.Equal(before, after) || !reflect.DeepEqual(counts, map[string]int{"limited": 6, "healthy": 6}) || !reflect.DeepEqual(inference, want) || !strings.Contains(w.Body.String(), fmt.Sprintf(`"limited_keys":%d`, tc.limited)) || !strings.Contains(w.Body.String(), `"blocked":0`) || !strings.Contains(w.Body.String(), `"invalid_keys":0`) {
					t.Fatalf("credential/block safety or per-key stop lost: counts=%v inference=%v, %d %s", counts, inference, w.Code, w.Body.String())
				}
			})
		}
	}
}

func TestSafetyCommitPreservesHealthButRejectsRoutingChanges(t *testing.T) {
	now := time.Now()
	// applied: telemetry only, the plan commits on the current record.
	// conflict: this upstream's tested inputs changed; it is skipped and
	// reported while the rest of the batch can still commit.
	// abort: global test inputs changed; nothing commits.
	for _, tc := range []struct {
		name, want string
		mutate     func(*config.Config)
	}{
		{"health", "applied", func(c *config.Config) {
			c.Upstreams[0].Health = &config.UpstreamHealth{Identity: c.Upstreams[0].RoutingIdentity(), Status: "unavailable", LastFailureAt: &now}
		}},
		{"key-order", "applied", func(c *config.Config) { c.Upstreams[0].APIKeys = []string{"second-key", "fixture-key"} }},
		{"base-url", "conflict", func(c *config.Config) { c.Upstreams[0].BaseURL += "/edited" }},
		{"keys", "conflict", func(c *config.Config) { c.Upstreams[0].APIKeys = []string{"user-key"} }},
		{"models", "conflict", func(c *config.Config) { c.Upstreams[0].Models = []string{"user-model"} }},
		{"aliases", "conflict", func(c *config.Config) { c.Upstreams[0].ModelAliases = map[string][]string{"model": {"raw-model"}} }},
		{"key-blocks", "conflict", func(c *config.Config) {
			c.Upstreams[0].KeyBlockedModels = map[string][]string{config.KeyFingerprint("fixture-key"): {"user-block"}}
		}},
		{"removed", "conflict", func(c *config.Config) { c.Upstreams = c.Upstreams[1:] }},
		{"proxies", "abort", func(c *config.Config) { c.Proxies.Enabled = !c.Proxies.Enabled }},
		{"discovery", "abort", func(c *config.Config) { c.ModelDiscovery.IgnoreCertErrors = !c.ModelDiscovery.IgnoreCertErrors }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, cfg := testServer(t)
			if err := cfg.Update(func(c *config.Config) error {
				up := &config.Upstream{ID: "probe", Enabled: true, BaseURL: "http://127.0.0.1:1/v1", APIKeys: []string{"fixture-key", "second-key"}, Models: []string{"model"}}
				c.Upstreams = []*config.Upstream{up, {ID: "other", Enabled: true, BaseURL: "http://127.0.0.1:1/other", AuthMode: "none"}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			snapshot := cfg.Get()
			in := upstreamTestRequest{Confirm: true}
			in.Checks.Responses = true
			outcomes := []upstreamTestOutcome{{up: snapshot.Upstreams[0], blocked: map[string][]string{config.KeyFingerprint("fixture-key"): {"bad-route"}}}}
			if err := cfg.Update(func(c *config.Config) error {
				c.Server.Admin.Username, c.Upstreams[len(c.Upstreams)-1].Priority = "user-edit", 42
				tc.mutate(c)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			want := *cfg.Get()
			wantChanged := 0
			if tc.want == "applied" {
				up := *want.Upstreams[0]
				up.KeyBlockedModels = outcomes[0].blocked
				want.Upstreams, wantChanged = []*config.Upstream{&up, want.Upstreams[1]}, 1
			}
			wantJSON, _ := json.Marshal(&want)
			changed, conflicts, err := s.commitUpstreamTests(context.Background(), snapshot, in, outcomes)
			after, _ := json.Marshal(cfg.Get())
			if (err != nil) != (tc.want == "abort") || changed != wantChanged || (len(conflicts) == 1) != (tc.want == "conflict") || !bytes.Equal(after, wantJSON) {
				t.Fatalf("concurrent telemetry/user edits lost or stale routing plan committed: changed=%d conflicts=%v err=%v", changed, conflicts, err)
			}
		})
	}
}
