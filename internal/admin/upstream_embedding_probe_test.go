package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestEmbeddingAvailabilityRequiresAVectorFromSuccessfulResponse(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body, state string
	}{
		{"vector", 200, `{"data":[{"embedding":[0.1,-0.2,0.3]}]}`, "valid"},
		{"error-envelope", 200, `{"error":{"message":"quota"},"data":[{"embedding":[1]}]}`, "unknown"},
		{"chat-reply", 200, `{"choices":[{"message":{"content":"ok"}}]}`, "unknown"},
		{"empty-vector", 200, `{"data":[{"embedding":[]}]}`, "unknown"},
		{"wrong-type", 200, `{"data":[{"embedding":["1"]}]}`, "unknown"},
		{"wrong-cardinality", 200, `{"data":[{"embedding":[1]},{"embedding":[2]}]}`, "unknown"},
		{"failed-status", 404, `{"data":[{"embedding":[1]}]}`, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, _ := testEmbeddingResponse(context.Background(), func(ctx context.Context, op string, body []byte) (*http.Response, error) {
				var doc map[string]json.RawMessage
				json.Unmarshal(body, &doc)
				if op != "embeddings" || doc["input"] == nil || doc["messages"] != nil || string(doc["model"]) != `"embeddinggemma-300m"` {
					t.Fatal("incorrect embedding availability request")
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			}, "embeddinggemma-300m")
			if state != tc.state {
				t.Fatalf("state=%s expected=%s", state, tc.state)
			}
		})
	}
}
