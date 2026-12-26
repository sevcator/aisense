package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestReasoningHistoryRestoresEveryExactAssistantTurn(t *testing.T) {
	p := protocolGateway(t)
	key := p.Cfg.Get().APIKeys[0]
	first := []byte(`{"model":"auto-cheap","messages":[{"role":"user","content":"first"}]}`)
	p.rememberReasoningResponse(key, first, []byte(`{"choices":[{"message":{"content":"one","reasoning_content":"REASON-1","tool_calls":[{"id":"call1","type":"function","function":{"name":"read_file","arguments":"{}"}}]}}]}`))
	second := []byte(`{"model":"auto-best","messages":[{"role":"user","content":"first"},{"role":"assistant","content":"one","tool_calls":[{"id":"call1","type":"function","function":{"name":"read_file","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call1","content":"result"}]}`)
	p.rememberReasoningResponse(key, second, []byte(`{"choices":[{"message":{"role":"assistant","content":"two","reasoning_content":"REASON-2"}}]}`))
	history := []byte(`{"model":"deepseek-v4-flash","metadata":{"large":9007199254740993},"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"one","tool_calls":[{"id":"call1","type":"function","function":{"name":"read_file","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call1","content":"result"},{"role":"assistant","content":"two"},{"role":"user","content":"continue"}]}`)
	fixed := p.restoreReasoningHistory(key, history)
	if !bytes.Contains(fixed, []byte(`"large":9007199254740993`)) {
		t.Fatal("numeric metadata changed")
	}
	messages, _ := decodeMessages(fixed)
	if asMap(messages[1])["reasoning_content"] != "REASON-1" || asMap(messages[3])["reasoning_content"] != "REASON-2" {
		t.Fatalf("wrong turn restored: %s", fixed)
	}
	if bytes.Contains(history, []byte("reasoning_content")) {
		t.Fatal("original request was mutated")
	}
	// Having reasoning in the last assistant turn must not hide earlier gaps.
	lastProvided := bytes.Replace(history, []byte(`"content":"two"`), []byte(`"content":"two","reasoning_content":"CLIENT-2"`), 1)
	fixed = p.restoreReasoningHistory(key, lastProvided)
	messages, _ = decodeMessages(fixed)
	if asMap(messages[1])["reasoning_content"] != "REASON-1" || asMap(messages[3])["reasoning_content"] != "CLIENT-2" {
		t.Fatal("existing client reasoning was overwritten or earlier history was skipped")
	}
}

func TestReasoningHistoryDoesNotLeakAcrossClientsBranchesOrConversations(t *testing.T) {
	p := protocolGateway(t)
	key := p.Cfg.Get().APIKeys[0]
	request := []byte(`{"messages":[{"role":"user","content":"first"}]}`)
	p.rememberReasoningResponse(key, request, []byte(`{"choices":[{"message":{"content":"same answer","reasoning_content":"PRIVATE-REASONING"}}]}`))
	for _, tc := range []struct {
		key  *config.APIKey
		body string
	}{
		{&config.APIKey{ID: "other-client"}, `{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"same answer"}]}`},
		{&config.APIKey{ID: key.ID, Key: "different-credential"}, `{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"same answer"}]}`},
		{key, `{"messages":[{"role":"user","content":"other conversation"},{"role":"assistant","content":"same answer"}]}`},
		{key, `{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"different answer"}]}`},
		{key, `{"messages":[{"role":"user","content":"first"},{"role":"tool","content":"another branch"},{"role":"assistant","content":"same answer"}]}`},
	} {
		if p.restoreReasoningHistory(tc.key, []byte(tc.body)) != nil {
			t.Fatal("unrelated reasoning was replayed")
		}
	}
	for slot, entry := range p.reasoningCache {
		entry.at = time.Now().Add(-3 * time.Hour)
		p.reasoningCache[slot] = entry
	}
	if fixed := p.restoreReasoningHistory(key, []byte(`{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"same answer"}]}`)); fixed != nil {
		t.Fatal("expired reasoning was replayed")
	}
}

func TestReasoningHistoryConflictingIdenticalRepliesAreNotReplayed(t *testing.T) {
	p := protocolGateway(t)
	key := p.Cfg.Get().APIKeys[0]
	request := []byte(`{"messages":[{"role":"user","content":"hello"}]}`)
	for _, value := range []string{"ONE", "TWO", "TWO"} {
		p.rememberReasoningResponse(key, request, []byte(fmt.Sprintf(`{"choices":[{"message":{"content":"same reply","reasoning_content":%q}}]}`, value)))
	}
	if p.restoreReasoningHistory(key, []byte(`{"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"same reply"}]}`)) != nil {
		t.Fatal("ambiguous reasoning was replayed")
	}
}

func TestReasoningHistoryCapturesFragmentedToolSSEButNotPartialStreams(t *testing.T) {
	p := protocolGateway(t)
	key := p.Cfg.Get().APIKeys[0]
	request := []byte(`{"messages":[{"role":"user","content":"use a tool"}]}`)
	stream := "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"CHECK-\",\"tool_calls\":[{\"index\":0,\"id\":\"call\",\"function\":{\"name\":\"read_\",\"arguments\":\"{\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"FIRST\",\"tool_calls\":[{\"index\":0,\"id\":\"1\",\"function\":{\"name\":\"file\",\"arguments\":\"}\"}}]}}]}\n\n"
	history := []byte(`{"messages":[{"role":"user","content":"use a tool"},{"role":"assistant","content":null,"tool_calls":[{"id":"call1","type":"function","function":{"name":"read_file","arguments":"{}"}}]}]}`)
	p.rememberReasoningResponse(key, request, []byte(stream))
	if p.restoreReasoningHistory(key, history) != nil {
		t.Fatal("truncated stream cached")
	}
	p.rememberReasoningResponse(key, request, []byte(stream+"data: [DONE]\n\n"))
	fixed := p.restoreReasoningHistory(key, history)
	if !bytes.Contains(fixed, []byte(`"reasoning_content":"CHECK-FIRST"`)) {
		t.Fatalf("fragmented tool history not matched: %s", fixed)
	}
}

func TestReasoningHistoryNeverFabricatesUnknownReasoning(t *testing.T) {
	p := protocolGateway(t)
	key := p.Cfg.Get().APIKeys[0]
	body := []byte(`{"messages":[{"role":"user","content":"old conversation"},{"role":"assistant","content":"unseen answer"}]}`)
	fr := &forwardResult{status: 400, body: []byte(`{"error":{"message":"reasoning_content must be passed back"}}`)}
	called := false
	got, err, retried := p.retryWithReasoningBackfill(func([]byte) (*forwardResult, error) { called = true; return nil, nil }, "deepseek-v4-flash", key, body, fr, nil)
	if called || retried || err != nil || got != fr {
		t.Fatal("unknown history was replaced with a placeholder")
	}
	p.rememberProvidedReasoning(key, []byte(`{"messages":[{"role":"user","content":"old conversation"},{"role":"assistant","content":"unseen answer","reasoning_content":"ACTUAL-REASONING"}]}`))
	if !bytes.Contains(p.restoreReasoningHistory(key, body), []byte("ACTUAL-REASONING")) {
		t.Fatal("client-provided reasoning was not captured")
	}
	p.rememberReasoningResponse(key, []byte(`{"messages":[{"role":"user","content":"too long"}]}`), []byte(fmt.Sprintf(`{"choices":[{"message":{"content":"answer","reasoning_content":%q}}]}`, strings.Repeat("x", reasoningCacheMaxLen+1))))
	if p.restoreReasoningHistory(key, []byte(`{"messages":[{"role":"user","content":"too long"},{"role":"assistant","content":"answer"}]}`)) != nil {
		t.Fatal("truncated reasoning cached")
	}
}

func TestDeepSeekFullHistoryRequirementRestoresBeforeForwardingWithoutDroppingTools(t *testing.T) {
	for _, status := range []int{400, 422} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var doc map[string]any
				json.NewDecoder(r.Body).Decode(&doc)
				if len(asSlice(doc["tools"])) != 1 {
					t.Error("tools were stripped")
				}
				messages := asSlice(doc["messages"])
				for i, value := range messages {
					message := asMap(value)
					if message["role"] == "assistant" && stringOf(message["reasoning_content"]) == "" {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(status)
						fmt.Fprintf(w, `{"error":{"message":"Missing reasoning_content field in the assistant message at message index %d","type":"invalid_request_error"}}`, i)
						return
					}
				}
				io.WriteString(w, openaiReply)
			}))
			defer server.Close()
			p := protocolGateway(t, &config.Upstream{AuthMode: "none", ID: "deepseek", Enabled: true, BaseURL: server.URL, Models: []string{"deepseek-v4-flash"}})
			key := p.Cfg.Get().APIKeys[0]
			p.rememberProvidedReasoning(key, []byte(`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"first","reasoning_content":"ONE"},{"role":"user","content":"again"},{"role":"assistant","content":"second","reasoning_content":"TWO"}]}`))
			body := `{"model":"deepseek-v4-flash","tools":[{"type":"function","function":{"name":"weather","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"first"},{"role":"user","content":"again"},{"role":"assistant","content":"second"},{"role":"user","content":"continue"}]}`
			w := protocolRequest(p, "openai", body)
			if w.Code != 200 || !strings.Contains(w.Body.String(), "weather") || calls.Load() != 1 {
				t.Fatalf("status=%d calls=%d body=%s", w.Code, calls.Load(), w.Body.String())
			}
			w = protocolRequest(p, "openai", body)
			if w.Code != 200 || calls.Load() != 2 {
				t.Fatalf("history was not restored proactively: status=%d calls=%d", w.Code, calls.Load())
			}
		})
	}
}
