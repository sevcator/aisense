package admin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"aisense/internal/config"
	"aisense/internal/protocol"
)

func TestFourUpstreamModesRequestContract(t *testing.T) {
	s, _ := testServer(t)
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{"checks":{"models":true,"mode":"list_models"},"ignore_limited":true}`, 200},
		{`{"checks":{"responses":true,"mode":"only_response"},"confirm":true}`, 200},
		{`{"checks":{"responses":true,"mode":"tool_call"},"confirm":true}`, 200},
		{`{"checks":{"responses":true,"mode":"create_file"},"confirm":true}`, 200},
		{`{"checks":{"responses":true,"mode":"tool_call"}}`, 400},
		{`{"checks":{"models":true,"responses":true,"mode":"list_models"},"confirm":true}`, 400},
		{`{"checks":{"mode":"list_models"}}`, 400},
	} {
		if w := runBatch(t, s, tc.body); w.Code != tc.code {
			t.Fatalf("%s: %d %s", tc.body, w.Code, w.Body.String())
		}
	}
}

func TestGenericToolTaskRequiresCorrectStructuredResult(t *testing.T) {
	for _, op := range []string{protocol.Chat, protocol.Messages} {
		body, p := newModelTestProbe("gpt-5", testToolCall)
		if p.tool != "complete_task" || p.filePath != "" || p.content != "" || p.patch != "" || p.taskResult == "" {
			t.Fatal("generic tool task became a file test")
		}
		var request map[string]any
		_ = json.Unmarshal(body, &request)
		valid := map[string]bool{"correct": true, "numeric-result": true, "decimal-result": true}
		for _, tc := range []string{"correct", "prose", "wrong-result", "wrong-task", "extra-field", "numeric-result", "decimal-result", "wrong-numeric-result", "fractional-result"} {
			t.Run(op+"/"+tc, func(t *testing.T) {
				var reply map[string]any
				_ = json.Unmarshal(probeReplyBody(request, op), &reply)
				message := reply
				if op == protocol.Chat {
					message = reply["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
				}
				args := map[string]any{"taskId": p.reply, "result": p.taskResult}
				sum, _ := strconv.Atoi(p.taskResult)
				switch tc {
				case "wrong-result":
					args["result"] = "0"
				case "wrong-task":
					args["taskId"] = "different-task"
				case "extra-field":
					args["extra"] = "unexpected"
				case "numeric-result":
					// A JSON number is still a correct structured result.
					args["result"] = sum
				case "decimal-result":
					args["result"] = p.taskResult + ".0"
				case "wrong-numeric-result":
					args["result"] = sum + 1
				case "fractional-result":
					args["result"] = p.taskResult + ".5"
				}
				if op == protocol.Chat {
					call := message["tool_calls"].([]any)[0].(map[string]any)
					encoded, _ := json.Marshal(args)
					call["function"].(map[string]any)["arguments"] = string(encoded)
					if tc == "prose" {
						message["content"], message["tool_calls"] = "Task complete: "+p.taskResult, nil
					}
				} else {
					message["content"].([]any)[0].(map[string]any)["input"] = args
					if tc == "prose" {
						message["content"] = []any{map[string]any{"type": "text", "text": "Task complete: " + p.taskResult}}
					}
				}
				encoded, _ := json.Marshal(reply)
				state, _ := p.validate(op, encoded)
				if (state == "valid") != valid[tc] || !valid[tc] && state != "invalid" {
					t.Fatalf("%s: %s", tc, state)
				}
			})
		}
		_, next := newModelTestProbe("gpt-5", testToolCall)
		if next.reply == p.reply {
			t.Fatal("task nonce reused")
		}
	}
}

func TestFileModeUsesAndCleansTemporarySandbox(t *testing.T) {
	dir := t.TempDir()
	for _, env := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(env, dir)
	}
	for _, raw := range []string{"claude-test", "gpt-5"} {
		body, p := newModelTestProbe(raw, testCreateFile)
		var request map[string]any
		_ = json.Unmarshal(body, &request)
		state, reason := p.validate(protocol.Chat, probeReplyBody(request, protocol.Chat))
		if state != "valid" || !strings.Contains(reason, "created a temporary file") {
			t.Fatalf("file not created and verified: %s %s", state, reason)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Fatal("temporary probe files not cleaned up")
		}
	}
	missing := filepath.Join(dir, "missing-parent")
	for _, env := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(env, missing)
	}
	body, p := newModelTestProbe("claude-test", testCreateFile)
	var request map[string]any
	_ = json.Unmarshal(body, &request)
	if state, _ := p.validate(protocol.Chat, probeReplyBody(request, protocol.Chat)); state != "unknown" {
		t.Fatal("host filesystem failure became model invalidity")
	}
}

func TestIgnoreLimitedStopsWholeUpstreamAndDiscardsEarlierChanges(t *testing.T) {
	for _, stage := range []string{"schema", "catalog", "inference", "previous-key"} {
		for _, ignore := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ignore=%t", stage, ignore), func(t *testing.T) {
				s, cfg := testServer(t)
				healthyCalls := 0
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
					if key == "healthy" {
						healthyCalls++
					}
					catalog := strings.HasSuffix(r.URL.Path, "/models")
					var body map[string]any
					if !catalog {
						_ = json.NewDecoder(r.Body).Decode(&body)
					}
					schema := !catalog && body["messages"] == nil
					if key == "limited" && (stage == "schema" && schema || stage == "catalog" && catalog || (stage == "inference" || stage == "previous-key") && !schema && !catalog && body["model"] == "b-model") {
						if stage == "schema" {
							w.WriteHeader(429)
							_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"too many requests"}}`)
							return
						}
						w.WriteHeader(400)
						_, _ = io.WriteString(w, `{"error":{"code":"weekly_limit_exceeded","message":"no quota remaining"}}`)
						return
					}
					if catalog {
						_, _ = io.WriteString(w, `{"data":[{"id":"a-model"},{"id":"b-model"}]}`)
						return
					}
					if batchProbe(w, r, body) {
						return
					}
					if key == "dead" || key == "limited" && body["model"] == "a-model" {
						w.WriteHeader(400)
						_, _ = io.WriteString(w, `{"error":{"code":"model_not_found"}}`)
						return
					}
					batchModelReply(w, body, protocol.Chat)
				}))
				defer api.Close()
				if err := cfg.Update(func(c *config.Config) error {
					keys := []string{"limited", "healthy"}
					if stage == "previous-key" {
						keys = append([]string{"dead"}, keys...)
					}
					c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, BaseURL: api.URL, APIKeys: keys, Models: []string{"a-model", "b-model"}}}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				before := cfg.Get()
				w := runBatch(t, s, fmt.Sprintf(`{"ignore_limited":%t,"checks":{"responses":true,"mode":"tool_call"},"tasks":{"delete_invalid":true},"confirm":true}`, ignore))
				if w.Code != 200 || len(cfg.Get().Upstreams) != 1 {
					t.Fatalf("limited upstream deleted: %s", w.Body.String())
				}
				if ignore && (cfg.Get() != before || healthyCalls != 0 || !strings.Contains(w.Body.String(), `"ignored_count":1`) || !strings.Contains(w.Body.String(), `"changed":0`)) {
					t.Fatalf("ignored upstream changed or remaining key was checked: %s", w.Body.String())
				}
				if !ignore && (healthyCalls == 0 || !strings.Contains(w.Body.String(), `"ignored_count":0`)) {
					t.Fatalf("unchecked ignore did not continue other credentials: %s", w.Body.String())
				}
			})
		}
	}
}

func TestListModeDoesNotGenerateResponses(t *testing.T) {
	s, cfg := testServer(t)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"data":[{"id":"model"}]}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !batchProbe(w, r, body) {
			t.Error("list mode made an inference request")
		}
	}))
	defer api.Close()
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, BaseURL: api.URL}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := runBatch(t, s, `{"checks":{"models":true,"mode":"list_models"}}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok_count":1`) || !strings.Contains(w.Body.String(), `"changed":0`) {
		t.Fatal(w.Body.String())
	}
}
