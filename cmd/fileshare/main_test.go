package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testAccessKey = "fileshare_test_key"

func newTestHandler(t *testing.T, maxUpload int64) (*fileShareServer, string) {
	t.Helper()
	testDir := t.TempDir()
	rootPath := filepath.Join(testDir, "shared")
	if err := os.Mkdir(rootPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(rootPath, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootPath, "existing.txt"), []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	handler, err := newFileShareServer(rootPath, testAccessKey, maxUpload)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := handler.Close(); err != nil {
			t.Errorf("close file share root: %v", err)
		}
	})
	return handler, rootPath
}

func authorizedRequest(t *testing.T, method, target string, body io.Reader) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	req.Header.Set("Authorization", "Bearer "+testAccessKey)
	return req
}

func TestFileShareRequiresBearerKey(t *testing.T) {
	handler, rootPath := newTestHandler(t, 1024)

	for _, target := range []string{"/v1/files", "/v1/files?path=" + url.QueryEscape(rootPath)} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s without a key: status %d, want 401", target, rec.Code)
		}
		if strings.Contains(rec.Body.String(), rootPath) {
			t.Fatalf("unauthorized response exposed selected folder: %s", rec.Body.String())
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/files?token="+url.QueryEscape(testAccessKey), nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("query-string key status = %d, want 401", rec.Code)
	}
}

func TestFileShareListsUploadsOverwritesAndDownloads(t *testing.T) {
	handler, rootPath := newTestHandler(t, 1024)

	listReq := authorizedRequest(t, http.MethodGet, "/v1/files", nil)
	listRec := httptest.NewRecorder()
	handler.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list status = %d, body: %s", listRec.Code, listRec.Body.String())
	}
	var listing struct {
		Path    string      `json:"path"`
		Entries []fileEntry `json:"entries"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listing); err != nil {
		t.Fatal(err)
	}
	if listing.Path != "" {
		t.Fatalf("root list path = %q, want empty", listing.Path)
	}
	foundFile, foundDirectory := false, false
	for _, entry := range listing.Entries {
		switch entry.Name {
		case "existing.txt":
			foundFile = entry.Type == "file"
		case "nested":
			foundDirectory = entry.Type == "directory"
		}
	}
	if !foundFile || !foundDirectory {
		t.Fatalf("listing did not include expected file and directory: %+v", listing.Entries)
	}

	upload := func(target, text string) *httptest.ResponseRecorder {
		req := authorizedRequest(t, http.MethodPut, target, strings.NewReader(text))
		req.Header.Set("Content-Type", "application/octet-stream")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	uploaded := upload("/v1/upload?path=nested%2Fremote.txt", "sent from remote")
	if uploaded.Code != http.StatusCreated {
		t.Fatalf("new upload status = %d, body: %s", uploaded.Code, uploaded.Body.String())
	}
	if got, err := os.ReadFile(filepath.Join(rootPath, "nested", "remote.txt")); err != nil || string(got) != "sent from remote" {
		t.Fatalf("uploaded file = %q, err %v", got, err)
	}

	overwritten := upload("/v1/upload?path=existing.txt", "updated remotely")
	if overwritten.Code != http.StatusOK {
		t.Fatalf("overwrite status = %d, body: %s", overwritten.Code, overwritten.Body.String())
	}
	if got, err := os.ReadFile(filepath.Join(rootPath, "existing.txt")); err != nil || string(got) != "updated remotely" {
		t.Fatalf("overwritten file = %q, err %v", got, err)
	}

	downloadReq := authorizedRequest(t, http.MethodGet, "/v1/download?path=nested%2Fremote.txt", nil)
	downloadRec := httptest.NewRecorder()
	handler.ServeHTTP(downloadRec, downloadReq)
	if downloadRec.Code != http.StatusOK {
		t.Fatalf("download status = %d, body: %s", downloadRec.Code, downloadRec.Body.String())
	}
	if got := downloadRec.Body.String(); got != "sent from remote" {
		t.Fatalf("download body = %q", got)
	}
	if got := downloadRec.Header().Get("Content-Disposition"); !strings.Contains(got, "remote.txt") {
		t.Fatalf("download Content-Disposition = %q", got)
	}
}

func TestFileShareRejectsTraversalAndInvalidPaths(t *testing.T) {
	handler, rootPath := newTestHandler(t, 1024)
	outside := filepath.Join(filepath.Dir(rootPath), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(outside) })

	targets := []string{
		"/v1/files?path=..%2Foutside.txt",
		"/v1/download?path=..%2Foutside.txt",
		"/v1/upload?path=..%2Foutside.txt",
		"/v1/download?path=C%3A%5Coutside.txt",
		"/v1/upload?path=folder%3Astream",
	}
	for _, target := range targets {
		method := http.MethodGet
		if strings.HasPrefix(target, "/v1/upload") {
			method = http.MethodPut
		}
		req := authorizedRequest(t, method, target, strings.NewReader("no"))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400; body: %s", target, rec.Code, rec.Body.String())
		}
	}

	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside test file was unexpectedly changed: %v", err)
	}
}

func TestFileShareEnforcesUploadLimitWithoutLeavingPartialFile(t *testing.T) {
	handler, rootPath := newTestHandler(t, 4)

	req := authorizedRequest(t, http.MethodPut, "/v1/upload?path=nested%2Ftoo-large.bin", strings.NewReader("12345"))
	req.ContentLength = -1
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("upload status = %d, want 413; body: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(rootPath, "nested", "too-large.bin")); !os.IsNotExist(err) {
		t.Fatalf("oversized upload left a destination file, stat error: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(rootPath, "nested"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("oversized upload left temporary files: %+v", entries)
	}
}

func TestFileShareRejectsSymlinkDownloadsAndUploads(t *testing.T) {
	handler, rootPath := newTestHandler(t, 1024)
	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(rootPath, "external")
	if err := os.Symlink(outsideDir, link); err != nil {
		t.Skipf("directory symlinks are unavailable: %v", err)
	}

	for _, tc := range []struct {
		method string
		target string
		body   string
	}{
		{http.MethodGet, "/v1/download?path=external%2Fsecret.txt", ""},
		{http.MethodPut, "/v1/upload?path=external%2Fnew.txt", "blocked"},
	} {
		req := authorizedRequest(t, tc.method, tc.target, strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK || rec.Code == http.StatusCreated {
			t.Errorf("%s unexpectedly followed an external symlink: status %d", tc.target, rec.Code)
		}
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("upload escaped the selected folder: %v", err)
	}
}

func TestFileShareMethodAndKeyGeneration(t *testing.T) {
	handler, _ := newTestHandler(t, 1024)
	req := authorizedRequest(t, http.MethodDelete, "/v1/files", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE status = %d, want 405", rec.Code)
	}

	first, err := newAccessKey()
	if err != nil {
		t.Fatal(err)
	}
	second, err := newAccessKey()
	if err != nil {
		t.Fatal(err)
	}
	if first == second || !strings.HasPrefix(first, "fileshare_") || len(strings.TrimPrefix(first, "fileshare_")) != 64 {
		t.Fatalf("unexpected generated keys: first %q, second %q", first, second)
	}
}
