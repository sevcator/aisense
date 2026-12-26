package responsehistory

import (
	"bytes"
	"encoding/binary"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"aisense/internal/config"
)

func testRecord() Record {
	return Record{Upstream: &config.Upstream{ID: "up", BaseURL: "https://fixture.invalid/v1", APIKeys: []string{"synthetic-private-key", "other-key"}}, Model: "m", Protocol: "openai", UsedKey: "synthetic-private-key", KeyFingerprint: config.KeyFingerprint("synthetic-private-key"), Status: 200, Headers: http.Header{"Content-Type": []string{"text/event-stream"}}}
}

func TestFullResponseSurvivesEncryptedStreamingWithoutExpiry(t *testing.T) {
	writer, err := Begin(filepath.Join(t.TempDir(), "config.json"), testRecord())
	if err != nil {
		t.Fatal(err)
	}
	output := bytes.Repeat([]byte("full reasoning and response\n"), 150_000)
	for offset := 0; offset < len(output); offset += 8192 {
		writer.Write(output[offset:min(offset+8192, len(output))])
	}
	if err := writer.Commit(1234 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	encrypted, err := os.ReadFile(writer.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"synthetic-private-key", "full reasoning", "fixture.invalid"} {
		if bytes.Contains(encrypted, []byte(secret)) {
			t.Fatal("private response metadata was written in plaintext")
		}
	}
	old := time.Now().AddDate(-5, 0, 0)
	if err := os.Chtimes(writer.path, old, old); err != nil {
		t.Fatal(err)
	}
	var restored bytes.Buffer
	record, err := Read(writer.path, &restored)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restored.Bytes(), output) || record.BodyBytes != int64(len(output)) || record.StartMS != 1234 || record.CompletedAt.IsZero() || record.UsedKey != testRecord().UsedKey || len(record.Upstream.APIKeys) != 2 {
		t.Fatal("full output, timing or credential/upstream metadata did not survive")
	}
}

func TestFailedResponseIsNotPublished(t *testing.T) {
	writer, err := Begin(filepath.Join(t.TempDir(), "config.json"), testRecord())
	if err != nil {
		t.Fatal(err)
	}
	writer.Write([]byte("incomplete reply"))
	writer.Abort()
	for _, path := range []string{writer.path, writer.path + ".tmp"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("aborted response was retained as verified")
		}
	}
}

func TestResponseHistoryRejectsTruncatedModifiedAndReorderedFrames(t *testing.T) {
	writer, err := Begin(filepath.Join(t.TempDir(), "config.json"), testRecord())
	if err != nil {
		t.Fatal(err)
	}
	writer.Write([]byte("first"))
	writer.Write([]byte("second"))
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(writer.path)
	if err != nil {
		t.Fatal(err)
	}
	headerSize := len(magic) + 16
	var frames [][]byte
	for rest := original[headerSize:]; len(rest) > 0; {
		n := 4 + int(binary.BigEndian.Uint32(rest[:4]))
		frames = append(frames, rest[:n])
		rest = rest[n:]
	}
	modified := append([]byte(nil), original...)
	modified[len(modified)-2] ^= 1
	reordered := append([]byte(nil), original[:headerSize]...)
	for _, index := range []int{0, 2, 1, 3} {
		reordered = append(reordered, frames[index]...)
	}
	for name, data := range map[string][]byte{"truncated": original[:len(original)-1], "modified": modified, "reordered": reordered} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "damaged.vault")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Read(path, io.Discard); err == nil {
				t.Fatal("invalid response history accepted")
			}
		})
	}
}
