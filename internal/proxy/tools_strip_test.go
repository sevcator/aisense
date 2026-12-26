package proxy

import (
	"encoding/json"
	"testing"
)

func TestToolsUnsupportedError(t *testing.T) {
	yes := []string{
		`{"error":{"message":"Tool use has not been enabled, because it is unsupported by nvidia/llama-3.1-nemoguard-8b-content-safety.","type":"invalid_request_error"}}`,
		`{"error":{"message":"tools are not supported for this model"}}`,
		`{"error":{"message":"Tool calling is not supported by this endpoint"}}`,
		`{"error":{"message":"function calling is not supported"}}`,
		`{"error":{"message":"This model does not support tool use"}}`,
		`{"error":{"message":"tool use is disabled for this model"}}`,
		`{"error":{"message":"Tool calls are not available on this model"}}`,
	}
	for _, body := range yes {
		if !toolsUnsupportedError([]byte(body)) {
			t.Errorf("missed: %s", body)
		}
	}
	no := []string{
		`{"error":{"message":"invalid request: messages must be an array"}}`,
		`{"error":{"message":"model not found"}}`,
		``,
		`{"error":{"message":"your key is invalid"}}`,
		`{"error":{"message":"rate limit exceeded"}}`,
		`{"error":{"message":"unsupported parameter: max_tokens"}}`,
	}
	for _, body := range no {
		if toolsUnsupportedError([]byte(body)) {
			t.Errorf("false positive: %s", body)
		}
	}
}

func TestStripTools(t *testing.T) {
	body := []byte(`{"model":"test","tools":[{"type":"function","function":{"name":"read"}}],"tool_choice":"auto","messages":[{"role":"user","content":"hi"}]}`)
	stripped := stripTools(body)
	if stripped == nil {
		t.Fatal("strip failed")
	}
	var doc map[string]any
	if err := json.Unmarshal(stripped, &doc); err != nil {
		t.Fatal(err)
	}
	if _, has := doc["tools"]; has {
		t.Fatal("tools should be removed")
	}
	if _, has := doc["tool_choice"]; has {
		t.Fatal("tool_choice should be removed")
	}
	if doc["model"] != "test" {
		t.Fatalf("model changed: %v", doc["model"])
	}

	noTools := []byte(`{"model":"test","messages":[]}`)
	if got := stripTools(noTools); got != nil {
		t.Fatal("should return nil when no tools present")
	}
}

func TestToolsRejectedTracking(t *testing.T) {
	p := &Proxy{toolsRejected: map[string]bool{}}
	if p.toolsRejectedFor("gpt-4") {
		t.Fatal("should not be rejected before marking")
	}
	p.markToolsRejected("gpt-4")
	if !p.toolsRejectedFor("gpt-4") {
		t.Fatal("should be rejected after marking")
	}
	if p.toolsRejectedFor("gpt-5") {
		t.Fatal("other model should not be rejected")
	}
}

func TestPrepareToolsBody(t *testing.T) {
	p := &Proxy{toolsRejected: map[string]bool{}}
	body := []byte(`{"model":"test","tools":[{"type":"function"}],"messages":[]}`)

	got := p.prepareToolsBody("test", body)
	if string(got) != string(body) {
		t.Fatal("should not modify when model is not rejected")
	}

	p.markToolsRejected("test")
	got = p.prepareToolsBody("test", body)
	var doc map[string]any
	json.Unmarshal(got, &doc)
	if _, has := doc["tools"]; has {
		t.Fatal("should strip tools for rejected model")
	}

	noTools := []byte(`{"model":"test","messages":[]}`)
	got = p.prepareToolsBody("test", noTools)
	if string(got) != string(noTools) {
		t.Fatal("should not modify body without tools")
	}
}
