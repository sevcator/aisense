package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"aisense/internal/protocol"
)

func embeddingAvailability(in upstreamTestRequest, model string) bool {
	return in.ReadOnly && in.Checks.ModelContains != "" && strings.Contains(strings.ToLower(model), "embeddinggemma")
}

func testEmbeddingResponse(ctx context.Context, send protocol.Send, model string) (string, string) {
	ctx, cancel := context.WithTimeout(ctx, testRequestTimeout)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"model": model, "input": []string{"A short availability probe."}})
	resp, err := send(ctx, "embeddings", body)
	if err != nil {
		return "unknown", "embedding request failed or timed out; retained"
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || ctx.Err() != nil || len(b) > 1<<20 {
		return "unknown", "embedding response unreadable or timed out; retained"
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "unknown", fmt.Sprintf("embedding endpoint HTTP %d; retained", resp.StatusCode)
	}
	var reply struct {
		Data []struct {
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(b, &reply) != nil || len(reply.Data) != 1 || len(reply.Data[0].Embedding) == 0 || len(reply.Error) > 0 && string(reply.Error) != "null" {
		return "unknown", "embedding endpoint did not return a numeric vector; retained"
	}
	return "valid", "embedding endpoint returned a numeric vector"
}
