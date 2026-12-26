//go:build windows

package vault

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// On Windows, new vaults must use the portable cross-OS key file (never DPAPI)
// so a config directory can be moved to Linux, macOS, BSD, or containers.
// Legacy Windows DPAPI blobs remain readable for one-way migration.
func TestWindowsUsesPortableKeyFileAndMigratesLegacyDPAPI(t *testing.T) {
	t.Setenv(KeyPathEnv, "")
	dir := t.TempDir()
	resetKeys(t)

	sealed, err := SealInDir(dir, []byte("payload"))
	if err != nil {
		t.Fatal(err)
	}
	if tag := sealed[len(magic)+4]; tag != tagKeyFile {
		t.Fatalf("wrapped with method %d, want portable key file (%d)", tag, tagKeyFile)
	}
	if _, err := os.Stat(filepath.Join(dir, "vault.key")); err != nil {
		t.Fatalf("portable key file was not written beside config: %v", err)
	}
	opened, err := OpenInDir(dir, sealed)
	if err != nil || !bytes.Equal(opened, []byte("payload")) {
		t.Fatalf("round trip: %v", err)
	}

	// Verify a legacy DPAPI-wrapped blob still opens and reports NeedsMigration.
	dataKey := make([]byte, keySize)
	if _, err := rand.Read(dataKey); err != nil {
		t.Fatal(err)
	}
	dpapiBlob, err := protectDPAPI(dataKey)
	if err != nil {
		t.Skipf("DPAPI unavailable in this Windows session: %v", err)
	}
	wrapped := append([]byte{tagDPAPI}, dpapiBlob...)
	gcm, err := newGCM(dataKey)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, nonceSize)
	_, _ = rand.Read(nonce)
	legacy := append([]byte{}, magic...)
	legacy = binary.BigEndian.AppendUint32(legacy, uint32(len(wrapped)))
	legacy = append(legacy, wrapped...)
	legacy = append(legacy, nonce...)
	legacy = gcm.Seal(legacy, nonce, []byte("legacy-secret"), nil)

	if !NeedsMigration(dir, legacy) {
		t.Fatal("legacy DPAPI blob must report NeedsMigration=true")
	}
	got, err := OpenInDir(dir, legacy)
	if err != nil || string(got) != "legacy-secret" {
		t.Fatalf("legacy DPAPI open = %q, err = %v", got, err)
	}
}
