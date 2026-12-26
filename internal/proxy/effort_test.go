package proxy

import (
	"encoding/json"
	"testing"
)

func TestEffortRequiredError(t *testing.T) {
	yes := []string{
		`{"error":{"message":"This model always engages in thinking and cannot be disabled; please use low, high, or max","type":"invalid_request_error"}}`,
		`{"error":{"message":"thinking cannot be disabled for this model"}}`,
		`{"message":"reasoning_effort is required for this model"}`,
		`{"error":{"message":"reasoning_effort must be set to low, high, or max"}}`,
	}
	for _, body := range yes {
		if !effortRequiredError([]byte(body)) {
			t.Fatalf("missed: %s", body)
		}
	}
	no := []string{
		`{"error":{"message":"invalid request: messages must be an array"}}`,
		`{"error":{"message":"model not found"}}`,
		``,
		`{"error":{"message":"your key is invalid"}}`,
		`{"error":{"message":"The reasoning_content in the thinking mode must be passed back to the API."}}`,
	}
	for _, body := range no {
		if effortRequiredError([]byte(body)) {
			t.Fatalf("false positive: %s", body)
		}
	}
}

func TestInjectReasoningEffort(t *testing.T) {
	body := []byte(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`)
	fixed := injectReasoningEffort(body, "low")
	if fixed == nil {
		t.Fatal("injection failed")
	}
	var doc map[string]any
	if err := json.Unmarshal(fixed, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["reasoning_effort"] != "low" {
		t.Fatalf("reasoning_effort = %v", doc["reasoning_effort"])
	}
	if doc["model"] != "glm-5.3-flash" {
		t.Fatalf("model changed: %v", doc["model"])
	}

	already := []byte(`{"model":"glm-5.3-flash","reasoning_effort":"high","messages":[]}`)
	if got := injectReasoningEffort(already, "low"); got != nil {
		t.Fatal("should not overwrite existing reasoning_effort")
	}
}

func TestEffortDemandTracking(t *testing.T) {
	p := &Proxy{effortDemand: map[string]bool{}}
	if p.effortDemanded("glm-5.3-flash") {
		t.Fatal("should not be demanded before marking")
	}
	p.markEffortDemand("glm-5.3-flash")
	if !p.effortDemanded("glm-5.3-flash") {
		t.Fatal("should be demanded after marking")
	}
	if p.effortDemanded("gpt-5") {
		t.Fatal("other model should not be demanded")
	}
}

func TestPrepareEffortBody(t *testing.T) {
	p := &Proxy{effortDemand: map[string]bool{}}
	body := []byte(`{"model":"glm-5.3-flash","messages":[]}`)

	got := p.prepareEffortBody("glm-5.3-flash", body)
	if string(got) != string(body) {
		t.Fatal("should not modify when model is not demanded")
	}

	p.markEffortDemand("glm-5.3-flash")
	got = p.prepareEffortBody("glm-5.3-flash", body)
	var doc map[string]any
	json.Unmarshal(got, &doc)
	if doc["reasoning_effort"] != "low" {
		t.Fatalf("should inject effort, got %v", doc["reasoning_effort"])
	}

	withEffort := []byte(`{"model":"glm-5.3-flash","reasoning_effort":"high","messages":[]}`)
	got = p.prepareEffortBody("glm-5.3-flash", withEffort)
	if string(got) != string(withEffort) {
		t.Fatal("should not override client-provided effort")
	}
}
