package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"aisense/internal/config"
)

func TestReadOnlyAllModelsReportRetainsEveryStreamedModel(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/login") {
			return
		}
		if strings.HasSuffix(r.URL.Path, "/state") {
			fmt.Fprint(w, `{"upstreams":[{"id":"up","enabled":true,"api_keys":["secret"]}]}`)
			return
		}
		var req struct {
			ReadOnly bool `json:"read_only"`
			Tasks    map[string]bool
			Checks   checks
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || !req.ReadOnly || len(req.Tasks) != 0 || req.Checks.MaxModels != 0 || req.Checks.Mode != "only_response" {
			t.Error("unsafe availability request")
		}
		fmt.Fprintf(w, `{"type":"start","total":1,"checks":{"models":false,"responses":true,"mode":"only_response","max_models":0}}`+"\n")
		fmt.Fprintln(w, `{"type":"progress","id":"up","check":"model summary","model":"google/gemma-test","key_index":1,"valid":"valid"}`)
		fmt.Fprintln(w, `{"type":"progress","id":"up","check":"model summary","model":"other-test","key_index":1,"valid":"unknown"}`)
		fmt.Fprintln(w, `{"type":"result","total":1,"completed":1,"ok_count":1,"result":{"id":"up","ok":true,"requests":2}}`)
		fmt.Fprintln(w, `{"type":"complete","total":1,"completed":1,"ok_count":1,"requests":2,"checks":{"models":false,"responses":true,"mode":"only_response","max_models":0}}`)
	}))
	defer s.Close()
	port, _ := strconv.Atoi(strings.TrimPrefix(s.URL, "http://127.0.0.1:"))
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	out := filepath.Join(dir, "report.json")
	c := config.Config{Server: config.ServerCfg{Admin: config.AdminCfg{Port: port, Username: "user", Password: "password"}}}
	b, _ := json.Marshal(c)
	os.WriteFile(cfgPath, b, 0600)
	var output strings.Builder
	if err := run(context.Background(), []string{"-config", cfgPath, "-out", out, "-read-only", "-max-models", "0", "-mode", "only_response", "-confirm"}, &output); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(out)
	var got report
	json.Unmarshal(b, &got)
	if !got.ReadOnly || got.State != "complete" || len(got.ModelResults) != 2 || got.ModelResults[0].Model != "google/gemma-test" || got.Cleanup.NetKeysRemoved != 0 {
		t.Fatal("incomplete or unsafe model report")
	}
}
