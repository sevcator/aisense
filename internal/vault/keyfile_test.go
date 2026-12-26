package vault

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The sealing keys are cached per key-file identity; tests that want a clean
// cache reset both maps.
func resetKeys(t *testing.T) {
	t.Helper()
	keyMu.Lock()
	sealCache = map[string]cachedSeal{}
	keyMu.Unlock()
	openedKeys = sync.Map{}
	t.Cleanup(func() {
		keyMu.Lock()
		sealCache = map[string]cachedSeal{}
		keyMu.Unlock()
		openedKeys = sync.Map{}
	})
}

// Every OS uses the portable key file format so sealed vaults can move freely
// between Windows, Linux, macOS, BSD, and containers.
func TestKeyFileSealsAndOpensOnEverySystem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.key")
	t.Setenv(KeyPathEnv, path)
	resetKeys(t)

	plain := []byte(`{"api_keys":[{"key":"sk-secret-value"}]}`)
	sealed, err := Seal(plain)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("sk-secret-value")) {
		t.Fatal("the secret is readable in the sealed file")
	}
	if tag := sealed[len(magic)+4]; tag != tagKeyFile {
		t.Fatalf("wrapped with method %d, want the portable key file", tag)
	}
	if key, err := os.ReadFile(path); err != nil || len(key) != keySize {
		t.Fatalf("key file: %d bytes, err=%v", len(key), err)
	}
	opened, err := Open(sealed)
	if err != nil || !bytes.Equal(opened, plain) {
		t.Fatalf("round trip: %v", err)
	}
	other := filepath.Join(t.TempDir(), "vault.key")
	t.Setenv(KeyPathEnv, other)
	resetKeys(t)
	if _, err := Open(sealed); err == nil || !strings.Contains(err.Error(), "different key") {
		t.Fatalf("a foreign key file opened the file: %v", err)
	}
}

// SealInDir keeps vault.key directly beside the config so moving the directory
// to another operating system or machine requires no OS-specific keystore.
func TestSealInDirIsPortableAcrossDirectories(t *testing.T) {
	t.Setenv(KeyPathEnv, "")
	resetKeys(t)

	dirA := t.TempDir()
	plain := []byte(`{"api_keys":[{"key":"sk-portable"}]}`)
	sealed, err := SealInDir(dirA, plain)
	if err != nil {
		t.Fatal(err)
	}
	if tag := sealed[len(magic)+4]; tag != tagKeyFile {
		t.Fatalf("wrapped with method %d, want %d", tag, tagKeyFile)
	}
	keyData, err := os.ReadFile(filepath.Join(dirA, "vault.key"))
	if err != nil || len(keyData) != keySize {
		t.Fatalf("dirA vault.key: len=%d err=%v", len(keyData), err)
	}
	// Copying the sealed blob + vault.key into a brand new directory opens cleanly.
	dirB := t.TempDir()
	if err := os.WriteFile(filepath.Join(dirB, "vault.key"), keyData, 0o600); err != nil {
		t.Fatal(err)
	}
	resetKeys(t)
	opened, err := OpenInDir(dirB, sealed)
	if err != nil || !bytes.Equal(opened, plain) {
		t.Fatalf("copied directory failed to open: %v", err)
	}
	if NeedsMigration(dirB, sealed) {
		t.Fatal("fresh portable vault should not report NeedsMigration")
	}
}
