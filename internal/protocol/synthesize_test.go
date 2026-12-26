package protocol

import (
	"bufio"
	"bytes"
	"io"
	"strings"
	"testing"
)

// readBack feeds a stream through the converter, which validates every event.
func readBack(t *testing.T, from string, events []byte) (*Stream, string) {
	t.Helper()
	s := &Stream{From: from}
	r := bufio.NewReader(bytes.NewReader(events))
	var out []byte
	for {
		frame, err := ReadFrame(r)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		converted, err := s.Feed(frame)
		if err != nil {
			t.Fatalf("event %q: %v", frame, err)
		}
		out = append(out, converted...)
	}
	return s, string(out)
}

func TestSynthesizedChatStreamIsAWholeStream(t *testing.T) {
	completion := `{"id":"chatcmpl-1","object":"chat.completion","created":7,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{\"n\":12345678901234567890}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	events, err := Synthesize([]byte(completion), "openai")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(events), "data: [DONE]\n\n") {
		t.Fatalf("no [DONE]: %s", events)
	}
	s, out := readBack(t, "openai", events)
	if !s.Complete() {
		t.Fatalf("incomplete stream: %s", events)
	}
	for _, want := range []string{`"text":"hi"`, `"name":"read"`, `"partial_json":"{\"n\":12345678901234567890}"`, `"stop_reason":"tool_use"`, `"input_tokens":3`} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s in %s", want, out)
		}
	}
}

func TestSynthesizedMessagesStreamIsAWholeStream(t *testing.T) {
	message := `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"hi"},{"type":"tool_use","id":"toolu_1","name":"read","input":{"n":12345678901234567890}}],"stop_reason":"tool_use","stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":4}}`
	events, err := Synthesize([]byte(message), "anthropic")
	if err != nil {
		t.Fatal(err)
	}
	s, out := readBack(t, "anthropic", events)
	if !s.Complete() {
		t.Fatalf("incomplete stream: %s", events)
	}
	for _, want := range []string{`"content":"hi"`, `"name":"read"`, `"arguments":"{\"n\":12345678901234567890}"`, `"finish_reason":"tool_calls"`, `"prompt_tokens":3`} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s in %s", want, out)
		}
	}
}

func TestSynthesizedMessagesStreamKeepsThinking(t *testing.T) {
	message := `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"thinking","thinking":"hmm","signature":"sig"},{"type":"text","text":"hi"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":4}}`
	events, err := Synthesize([]byte(message), "anthropic")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"content_block":{"thinking":"","type":"thinking"}`, `{"thinking":"hmm","type":"thinking_delta"}`, `{"signature":"sig","type":"signature_delta"}`, `"stop_reason":"end_turn"`, "event: message_stop"} {
		if !strings.Contains(string(events), want) {
			t.Fatalf("missing %s in %s", want, events)
		}
	}
}

func TestSynthesizeRejectsWhatIsNoAnswer(t *testing.T) {
	for _, tc := range []struct{ body, format string }{
		{`{"object":"list","data":[]}`, "openai"},
		{`{"type":"error","error":{"message":"x"}}`, "anthropic"},
		{`not json`, "openai"},
	} {
		if _, err := Synthesize([]byte(tc.body), tc.format); err == nil {
			t.Errorf("%s: no error", tc.body)
		}
	}
}
