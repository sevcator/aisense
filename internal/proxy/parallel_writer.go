package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"

	"aisense/internal/modelalias"
)

var errSearchSuperseded = errors.New("another upstream started the response")
var errEmptyCompletion = errors.New("upstream returned no useful model output")
var errUnexpectedResponseModel = errors.New("upstream reported a different model family")

// Only a response that passed normal protocol/output validation can claim the
// client. Each candidate owns its headers and errors until that point.
type searchResponse struct {
	ctx    context.Context
	writer http.ResponseWriter
	winner atomic.Int64
	chosen chan struct{}
}

func (s *searchResponse) claim(id int64) bool {
	if s.ctx.Err() != nil {
		return false
	}
	if s.winner.CompareAndSwap(0, id) {
		close(s.chosen)
		return true
	}
	return s.winner.Load() == id
}

type searchWriter struct {
	response *searchResponse
	ctx      context.Context
	id       int64
	cancel   context.CancelCauseFunc
	header   http.Header
	status   int
	body     bytes.Buffer // only a terminal error; successful streams pass through
}

func (w *searchWriter) Header() http.Header { return w.header }

func (w *searchWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	if status < 200 || status >= 300 {
		return
	}
	if w.ctx.Err() != nil {
		return
	}
	if !w.response.claim(w.id) {
		w.cancel(errSearchSuperseded)
		return
	}
	copyHeader(w.response.writer.Header(), w.header)
	w.response.writer.WriteHeader(status)
}

func (w *searchWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.status < 200 || w.status >= 300 {
		// Terminal errors stay private while another endpoint can answer.
		return w.body.Write(b)
	}
	if w.response.winner.Load() != w.id {
		w.cancel(errSearchSuperseded)
		return 0, errSearchSuperseded
	}
	return w.response.writer.Write(b)
}

func (w *searchWriter) Flush() {
	if w.response.winner.Load() == w.id {
		if f, ok := w.response.writer.(http.Flusher); ok {
			f.Flush()
		}
	}
}

// Unwrap lets the stream capture (stream_resume.go) see what the winning
// parallel attempt wrote to the client.
func (w *searchWriter) Unwrap() http.ResponseWriter { return w.response.writer }

func usefulCompletion(body []byte) bool {
	var envelope struct {
		Choices []json.RawMessage `json:"choices"`
	}
	if json.Unmarshal(body, &envelope) != nil || len(envelope.Choices) == 0 {
		return false
	}
	for _, choice := range envelope.Choices {
		one, _ := json.Marshal(map[string]any{"choices": []json.RawMessage{choice}})
		reply := jsonReply(one)
		if strings.TrimSpace(reply.text+reply.reasoning) != "" {
			return true
		}
		for _, call := range reply.calls {
			if strings.TrimSpace(call.Name+call.Arguments) != "" {
				return true
			}
		}
	}
	return false
}

func validateSearchCompletionMode(body []byte, contentType string, models []string, strict bool) error {
	if json.Valid(body) {
		if !responseModelMatchesMode(body, models, strict) {
			return errUnexpectedResponseModel
		}
		if !usefulCompletion(body) {
			return errEmptyCompletion
		}
		return nil
	}
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		progress := streamProgress{models: models, strictModel: strict}
		if err := progress.feed(body); err != nil {
			return err
		}
		if progress.answer {
			return nil
		}
	}
	return errEmptyCompletion
}

func responseModelMatches(body []byte, models []string) bool {
	return responseModelMatchesMode(body, models, false)
}

func responseModelMatchesMode(body []byte, models []string, strict bool) bool {
	var reply struct {
		Model   string `json:"model"`
		Message struct {
			Model string `json:"model"`
		} `json:"message"`
	}
	if json.Unmarshal(body, &reply) != nil {
		return true
	}
	reported := reply.Model
	if reported == "" {
		reported = reply.Message.Model
	}
	if reported == "" {
		return true
	}
	for _, model := range models {
		if model == "" {
			continue
		}
		if modelalias.Matches(reported, model) {
			return true
		}
		if !strict && compatibleReportedModel(reported, model) {
			return true
		}
	}
	return false
}

func compatibleReportedModel(reported, expected string) bool {
	repInfo := modelalias.AnalyzeVariant(reported)
	expInfo := modelalias.AnalyzeVariant(expected)
	if repInfo.OCR || repInfo.Speech || expInfo.OCR || expInfo.Speech {
		return false
	}
	repBrand := modelBrandToken(repInfo.DisplayRoot)
	expBrand := modelBrandToken(expInfo.DisplayRoot)
	if repBrand == "" || repBrand != expBrand {
		return false
	}
	if repBrand == "deepseek" && isDeepSeekGeneralChatModel(repInfo.DisplayRoot) && isDeepSeekGeneralChatModel(expInfo.DisplayRoot) {
		return true
	}
	repTier := modelTierToken(repInfo.DisplayRoot)
	expTier := modelTierToken(expInfo.DisplayRoot)
	return repTier != "" && repTier == expTier
}

func modelBrandToken(root string) string {
	parts := strings.FieldsFunc(strings.ToLower(strings.TrimSpace(root)), func(r rune) bool {
		return r == '-' || r == '_' || r == ' '
	})
	if len(parts) == 0 {
		return ""
	}
	return parts[0]
}

func modelTierToken(root string) string {
	for _, p := range strings.FieldsFunc(strings.ToLower(strings.TrimSpace(root)), func(r rune) bool {
		return r == '-' || r == '_' || r == ' '
	}) {
		switch p {
		case "opus", "sonnet", "haiku", "pro", "mini", "nano", "micro", "lite", "flash", "coder", "turbo", "ultra", "max", "plus":
			return p
		}
	}
	return ""
}

func isDeepSeekGeneralChatModel(root string) bool {
	lower := strings.ToLower(strings.TrimSpace(root))
	if lower == "" {
		return false
	}
	if strings.Contains(lower, "ocr") || strings.Contains(lower, "vl") || strings.Contains(lower, "math") || strings.Contains(lower, "coder") {
		return false
	}
	return true
}

func frameModelMatchesMode(frame []byte, models []string, strict bool) bool {
	var data []string
	for _, line := range strings.Split(string(frame), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	return responseModelMatchesMode([]byte(strings.Join(data, "\n")), models, strict)
}
