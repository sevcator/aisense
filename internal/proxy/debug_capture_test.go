package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aisense/internal/config"
	"aisense/internal/store"
)

func newDebugGateway(t *testing.T, upstreamURL string) (*Proxy, string) {
	t.Helper()
	dir := t.TempDir()
	manager, err := config.Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Update(func(c *config.Config) error {
		c.Routing.ParallelUpstreams = 1
		c.APIKeys = []*config.APIKey{{ID: "client", Key: "client-key", Enabled: true}}
		c.Upstreams = []*config.Upstream{{
			ID: "up", Enabled: true, Type: "openai", BaseURL: upstreamURL,
			Models: []string{"testmodel"}, AuthMode: "none",
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	usage, err := store.New(filepath.Join(dir, "usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(usage.Close)
	return New(manager, usage), dir
}

func debugPostRequest(p *Proxy, body, auth string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	return res
}

func debugRecordFiles(t *testing.T, dir, folder string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, folder, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func readDebugRecord(t *testing.T, path string) debugRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rec debugRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatalf("%s: %v\n%s", path, err, data)
	}
	return rec
}

func TestDebugErrorsSavesClientErrorWithInputOutputAndTimestamps(t *testing.T) {
	p, dir := newDebugGateway(t, "http://127.0.0.1:1")
	p.DebugErrors = true

	body := `{"model":"testmodel","messages":[{"role":"user","content":"hello debug"}]}`
	res := debugPostRequest(p, body, "wrong-key")
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
	}
	files := debugRecordFiles(t, dir, debugResponsesFolder)
	if len(files) != 1 {
		t.Fatalf("saved %d error records, want 1", len(files))
	}
	rec := readDebugRecord(t, files[0])
	if rec.Input != body || rec.Output != res.Body.String() {
		t.Fatalf("input/output not recorded verbatim: input=%q output=%q", rec.Input, rec.Output)
	}
	if rec.Status != http.StatusUnauthorized || rec.Method != http.MethodPost || rec.Path != "/v1/chat/completions" {
		t.Fatalf("unexpected request metadata: %+v", rec)
	}
	if rec.RequestSentAt.IsZero() || rec.ResponseReceivedAt.IsZero() || rec.ResponseReceivedAt.Before(rec.RequestSentAt) {
		t.Fatalf("invalid timestamps: sent=%v received=%v", rec.RequestSentAt, rec.ResponseReceivedAt)
	}
	if len(rec.Errors) == 0 || len(rec.Anomalies) == 0 {
		t.Fatalf("error diagnostics missing: errors=%v anomalies=%v", rec.Errors, rec.Anomalies)
	}
	if len(rec.Attempts) != 0 {
		t.Fatalf("rejected credentials should not attempt upstream requests: %v", rec.Attempts)
	}
}

func TestDebugErrorsSavesOutputAnomalyButNotCleanSuccess(t *testing.T) {
	var reply string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	}))
	defer upstream.Close()
	p, dir := newDebugGateway(t, upstream.URL)
	p.DebugErrors = true

	reply = `{"choices":[{"message":{"content":"clean"},"finish_reason":"stop"}]}`
	res := debugPostRequest(p, `{"model":"testmodel","messages":[]}`, "client-key")
	if res.Code != http.StatusOK {
		t.Fatalf("clean status = %d, body = %s", res.Code, res.Body.String())
	}
	if files := debugRecordFiles(t, dir, debugResponsesFolder); len(files) != 0 {
		t.Fatalf("clean success saved error records: %v", files)
	}

	// A successful HTTP response with no finish_reason is abnormal model output.
	reply = `{"choices":[{"message":{"content":"missing finish"}}]}`
	res = debugPostRequest(p, `{"model":"testmodel","messages":[]}`, "client-key")
	if res.Code != http.StatusOK {
		t.Fatalf("anomaly status = %d, body = %s", res.Code, res.Body.String())
	}
	files := debugRecordFiles(t, dir, debugResponsesFolder)
	if len(files) != 1 {
		t.Fatalf("saved %d records for anomaly, want 1", len(files))
	}
	rec := readDebugRecord(t, files[0])
	if !strings.Contains(strings.Join(rec.Anomalies, ","), "missing_finish_reason") {
		t.Fatalf("missing_finish_reason anomaly not recorded: %v", rec.Anomalies)
	}
	if len(rec.Attempts) != 1 || rec.Attempts[0].Status != http.StatusOK {
		t.Fatalf("upstream attempt diagnostics missing: %+v", rec.Attempts)
	}
}

func TestDebugErrorsSavesFailedAttemptsWhenFailoverSucceeds(t *testing.T) {
	var firstCalls, secondCalls int
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstCalls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"provider exploded"}}`))
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"recovered"},"finish_reason":"stop"}]}`))
	}))
	defer second.Close()

	dir := t.TempDir()
	manager, err := config.Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Update(func(c *config.Config) error {
		c.Routing.ParallelUpstreams = 1
		c.APIKeys = []*config.APIKey{{ID: "client", Key: "client-key", Enabled: true}}
		c.Upstreams = []*config.Upstream{
			{ID: "broken", Enabled: true, Priority: 1, Type: "openai", BaseURL: first.URL, Models: []string{"testmodel"}, AuthMode: "none"},
			{ID: "working", Enabled: true, Priority: 2, Type: "openai", BaseURL: second.URL, Models: []string{"testmodel"}, AuthMode: "none"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	usage, err := store.New(filepath.Join(dir, "usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer usage.Close()
	p := New(manager, usage)
	p.DebugErrors = true

	res := debugPostRequest(p, `{"model":"testmodel","messages":[]}`, "client-key")
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "recovered") {
		t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
	}
	if firstCalls == 0 || secondCalls == 0 {
		t.Fatalf("failover was not exercised: first=%d second=%d", firstCalls, secondCalls)
	}
	files := debugRecordFiles(t, dir, debugResponsesFolder)
	if len(files) != 1 {
		t.Fatalf("saved %d records after hidden failover, want 1", len(files))
	}
	rec := readDebugRecord(t, files[0])
	if !strings.Contains(strings.Join(rec.Errors, ","), "upstream broken returned HTTP 502") {
		t.Fatalf("failed attempt error not retained: errors=%v attempts=%+v", rec.Errors, rec.Attempts)
	}
	if len(rec.Attempts) < 2 {
		t.Fatalf("expected both failed and successful attempts, got %+v", rec.Attempts)
	}
	if !strings.Contains(rec.Attempts[0].ResponseBody, "provider exploded") {
		t.Fatalf("failed attempt body not recorded: %+v", rec.Attempts[0])
	}
}

func TestDebugLastAutoSavesOnlyStoppedGeneration(t *testing.T) {
	var contentType, reply string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write([]byte(reply))
	}))
	defer upstream.Close()
	p, dir := newDebugGateway(t, upstream.URL)
	p.DebugLast = "auto"

	// A stopped streaming generation is saved with the full dialogue.
	contentType = "text/event-stream"
	reply = "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	body := `{"model":"testmodel","stream":true,"messages":[{"role":"user","content":"say hello"}]}`
	res := debugPostRequest(p, body, "client-key")
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "hello") {
		t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
	}
	files := debugRecordFiles(t, dir, debugLastFolder)
	if len(files) != 1 || filepath.Base(files[0]) != "last.json" {
		t.Fatalf("last-responses files = %v", files)
	}
	rec := readDebugRecord(t, files[0])
	if rec.Input != body || !strings.Contains(rec.Output, "hello") || !rec.Streaming {
		t.Fatalf("last record input/output mismatch: %+v", rec)
	}
	if rec.Reply == nil || rec.Reply.FinishReason != "stop" || !strings.Contains(rec.Reply.Text, "hello") {
		t.Fatalf("last record reply mismatch: %+v", rec.Reply)
	}
	if rec.Status != http.StatusOK || rec.Mode != "auto" {
		t.Fatalf("last record status/mode = %d/%q", rec.Status, rec.Mode)
	}
	if len(rec.Dialogue) == 0 {
		t.Fatal("dialogue was not saved")
	}
	if rec.RequestSentAt.IsZero() || rec.ResponseReceivedAt.IsZero() || rec.ResponseReceivedAt.Before(rec.RequestSentAt) {
		t.Fatalf("invalid timestamps: sent=%v received=%v", rec.RequestSentAt, rec.ResponseReceivedAt)
	}
	if len(debugRecordFiles(t, dir, debugResponsesFolder)) != 0 {
		t.Fatal("--debug-last alone must not create the responses folder")
	}

	// An incomplete stream has not stopped normally; auto mode must not save it.
	if err := os.Remove(files[0]); err != nil {
		t.Fatal(err)
	}
	contentType = "text/event-stream"
	reply = "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"
	res = debugPostRequest(p, `{"model":"testmodel","stream":true,"messages":[]}`, "client-key")
	_ = res
	if files := debugRecordFiles(t, dir, debugLastFolder); len(files) != 0 {
		t.Fatalf("incomplete stream was treated as stopped generation: %v", files)
	}

	// Non-streaming completed responses are also stopped generations.
	contentType = "application/json"
	reply = `{"choices":[{"message":{"content":"plain answer"},"finish_reason":"stop"}]}`
	res = debugPostRequest(p, `{"model":"testmodel","messages":[{"role":"user","content":"plain"}]}`, "client-key")
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
	}
	files = debugRecordFiles(t, dir, debugLastFolder)
	if len(files) != 1 {
		t.Fatalf("non-streaming completion not saved: %v", files)
	}
	rec = readDebugRecord(t, files[0])
	if rec.Reply == nil || rec.Reply.Text != "plain answer" || rec.Streaming {
		t.Fatalf("non-streaming last record = %+v reply=%+v", rec, rec.Reply)
	}
}

func TestDebugLastAllSavesEveryExchangeAndWorksWithDebugErrors(t *testing.T) {
	var contentType, reply string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write([]byte(reply))
	}))
	defer upstream.Close()
	p, dir := newDebugGateway(t, upstream.URL)
	p.DebugLast = "all"
	p.DebugErrors = true

	contentType = "application/json"
	reply = `{"choices":[{"message":{"content":"first"},"finish_reason":"stop"}]}`
	res := debugPostRequest(p, `{"model":"testmodel","messages":[{"role":"user","content":"one"}]}`, "client-key")
	if res.Code != http.StatusOK {
		t.Fatalf("first status = %d, body = %s", res.Code, res.Body.String())
	}

	contentType = "application/json"
	reply = `{"error":{"message":"broken"}}`
	res = debugPostRequest(p, `{"model":"testmodel","messages":[{"role":"user","content":"two"}]}`, "wrong-key")
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("second status = %d, body = %s", res.Code, res.Body.String())
	}

	lastFiles := debugRecordFiles(t, dir, debugLastFolder)
	if len(lastFiles) != 2 {
		t.Fatalf("all mode saved %d last records, want 2: %v", len(lastFiles), lastFiles)
	}
	for _, path := range lastFiles {
		rec := readDebugRecord(t, path)
		if rec.Mode != "all" || rec.Kind != "last" || !strings.Contains(rec.Input, "testmodel") || len(rec.Dialogue) == 0 {
			t.Fatalf("invalid all record %s: %+v", path, rec)
		}
	}
	errFiles := debugRecordFiles(t, dir, debugResponsesFolder)
	if len(errFiles) != 1 {
		t.Fatalf("debug-errors saved %d records, want 1: %v", len(errFiles), errFiles)
	}
	errRec := readDebugRecord(t, errFiles[0])
	if errRec.Status != http.StatusUnauthorized || !strings.Contains(errRec.Input, "two") {
		t.Fatalf("error record = %+v", errRec)
	}
}

func TestDebugCapturesTestRequestSteps(t *testing.T) {
	var status int
	var contentType, reply string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	defer upstream.Close()
	p, dir := newDebugGateway(t, upstream.URL)
	p.DebugErrors = true
	p.DebugLast = "all"

	up := *p.Cfg.Get().Upstreams[0]
	up.AuthMode = "swap"
	up.APIKeys = []string{"sk-step-secret"}
	body := `{"model":"testmodel","messages":[{"role":"user","content":"probe step"}]}`
	status, contentType, reply = http.StatusBadRequest, "application/json", `{"error":{"message":"probe rejected"}}`
	resp, err := p.TestRequest(context.Background(), &up, "sk-step-secret", "chat/completions", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != reply {
		t.Fatalf("response body = %q, want %q", got, reply)
	}

	files := debugRecordFiles(t, dir, debugResponsesFolder)
	if len(files) != 1 {
		t.Fatalf("saved %d error records for test request, want 1: %v", len(files), files)
	}
	rec := readDebugRecord(t, files[0])
	if rec.Origin != "test_request" || rec.Operation != "chat/completions" || rec.UpstreamID != "up" {
		t.Fatalf("test request origin/operation/upstream = %q/%q/%q", rec.Origin, rec.Operation, rec.UpstreamID)
	}
	if rec.Input != body || rec.Output != reply || rec.Status != http.StatusBadRequest {
		t.Fatalf("test request input/output/status mismatch: %+v", rec)
	}
	if len(rec.Errors) == 0 || len(rec.Anomalies) == 0 {
		t.Fatalf("test request errors/anomalies missing: errors=%v anomalies=%v", rec.Errors, rec.Anomalies)
	}
	if len(rec.Attempts) != 1 || rec.Attempts[0].Status != http.StatusBadRequest || !strings.Contains(rec.Attempts[0].ResponseBody, "probe rejected") {
		t.Fatalf("test request attempt missing: %+v", rec.Attempts)
	}
	if rec.RequestSentAt.IsZero() || rec.ResponseReceivedAt.IsZero() || rec.ResponseReceivedAt.Before(rec.RequestSentAt) {
		t.Fatalf("invalid test request timestamps: sent=%v received=%v", rec.RequestSentAt, rec.ResponseReceivedAt)
	}
	if got := rec.RequestHeaders["Authorization"]; len(got) != 1 || got[0] != "[redacted]" {
		t.Fatalf("test request authorization was not redacted: %v", rec.RequestHeaders)
	}
	if len(rec.Reply.Text) != 0 && !strings.Contains(rec.Reply.Error, "probe rejected") {
		t.Fatalf("test request reply error missing: %+v", rec.Reply)
	}

	// A clean successful test request is still saved by --debug-last=all, but
	// produces no --debug-errors entry.
	status, contentType, reply = http.StatusOK, "application/json", `{"choices":[{"message":{"content":"pong"},"finish_reason":"stop"}]}`
	resp, err = p.TestRequest(context.Background(), &up, "sk-step-secret", "chat/completions", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if files := debugRecordFiles(t, dir, debugResponsesFolder); len(files) != 1 {
		t.Fatalf("clean test request added error record: %v", files)
	}
	lastFiles := debugRecordFiles(t, dir, debugLastFolder)
	if len(lastFiles) != 2 {
		t.Fatalf("debug-last=all saved %d records, want 2: %v", len(lastFiles), lastFiles)
	}
}

func TestDebugErrorsCapturesDirectHTTPDiscoverySteps(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"direct-model"}]}`)
		case strings.HasSuffix(r.URL.Path, "/messages"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"not here"}}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"messages must be an array"}}`)
		}
	}))
	defer upstream.Close()
	dir := t.TempDir()
	cfg, err := config.Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	p := New(cfg, nil)
	p.DebugErrors = true
	p.DebugLast = "all"
	client := p.DebugHTTPClient(&http.Client{Timeout: 5 * time.Second})
	req, err := http.NewRequest(http.MethodGet, upstream.URL+"/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	lastFiles := debugRecordFiles(t, dir, debugLastFolder)
	if len(lastFiles) != 1 {
		t.Fatalf("debug-last=all saved %d direct HTTP records, want 1: %v", len(lastFiles), lastFiles)
	}
	rec := readDebugRecord(t, lastFiles[0])
	if rec.Origin != "http_client" || rec.Method != http.MethodGet || !strings.HasSuffix(rec.Path, "/v1/models") {
		t.Fatalf("direct HTTP record metadata = %+v", rec)
	}
	if rec.Status != http.StatusOK || rec.Output != string(reply) || !strings.Contains(rec.Output, "direct-model") {
		t.Fatalf("direct HTTP record output mismatch: %+v", rec)
	}
	if got := rec.RequestHeaders["Authorization"]; len(got) != 1 || got[0] != "[redacted]" {
		t.Fatalf("direct HTTP authorization was not redacted: %v", rec.RequestHeaders)
	}
	if len(rec.Attempts) != 1 || rec.Attempts[0].Status != http.StatusOK {
		t.Fatalf("direct HTTP attempt missing: %+v", rec.Attempts)
	}
	if len(debugRecordFiles(t, dir, debugResponsesFolder)) != 0 {
		t.Fatal("clean direct HTTP request created an error record")
	}
}

func TestAnalyzeDebugOutputDetectsIncompleteAndAbnormalAnswers(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		status      int
		output      string
		wantStopped bool
		wantAnomaly string
	}{
		{
			name:        "complete stream",
			contentType: "text/event-stream",
			status:      200,
			output:      "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
			wantStopped: true,
		},
		{
			name:        "incomplete stream",
			contentType: "text/event-stream",
			status:      200,
			output:      "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n",
			wantStopped: false,
			wantAnomaly: "stream_incomplete",
		},
		{
			name:        "stream error event",
			contentType: "text/event-stream",
			status:      200,
			output:      "event: error\ndata: {\"error\":{\"message\":\"upstream failed\"}}\n\n",
			wantStopped: true,
			wantAnomaly: "stream_error",
		},
		{
			name:        "logical error envelope",
			contentType: "application/json",
			status:      200,
			output:      `{"error":{"message":"model unavailable"}}`,
			wantStopped: true,
			wantAnomaly: "error_envelope",
		},
		{
			name:        "invalid json",
			contentType: "application/json",
			status:      200,
			output:      `<html>not an api</html>`,
			wantStopped: false,
			wantAnomaly: "invalid_json",
		},
		{
			name:        "truncated answer",
			contentType: "application/json",
			status:      200,
			output:      `{"choices":[{"message":{"content":"cut"},"finish_reason":"length"}]}`,
			wantStopped: true,
			wantAnomaly: "truncated",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			anomalies, stopped := analyzeDebugOutput("openai", tc.contentType, tc.status, []byte(tc.output))
			if stopped != tc.wantStopped {
				t.Fatalf("stopped = %v, want %v (anomalies=%v)", stopped, tc.wantStopped, anomalies)
			}
			if tc.wantAnomaly != "" && !strings.Contains(strings.Join(anomalies, ","), tc.wantAnomaly) {
				t.Fatalf("anomalies = %v, want %q", anomalies, tc.wantAnomaly)
			}
		})
	}
}
