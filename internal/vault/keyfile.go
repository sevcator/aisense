package vault

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// How a data key was wrapped. All new files on every operating system use
// tagKeyFile so a config directory can move freely between Windows, Linux,
// macOS, BSD, and containers. tagDPAPI is kept read-only on Windows for
// automatic one-way migration of legacy files.
const (
	tagDPAPI   byte = 1 // legacy Windows DPAPI (read-only migration)
	tagKeyFile byte = 2 // portable cross-OS 32-byte master key file
)

// KeyPathEnv names an explicit file to keep the master key in. When set, it
// takes precedence on every operating system.
const KeyPathEnv = "AISENSE_VAULT_KEY"

var (
	keyFileMu sync.Mutex
	// fallbackDir is used when no explicit directory is provided and the
	// operating system reports no user config directory (e.g. containers).
	fallbackDir   string
	warnedNextTo  bool
	fallbackDirMu sync.RWMutex
)

// SetFallbackKeyDir names the directory to keep the master key in when the
// system has no user config directory and no explicit key directory was given.
func SetFallbackKeyDir(dir string) {
	fallbackDirMu.Lock()
	fallbackDir = dir
	fallbackDirMu.Unlock()
}

// keyFilePathInDir resolves the portable master key file location. When
// AISENSE_VAULT_KEY is set, it always wins. Otherwise, an explicit dir keeps
// vault.key right alongside the sealed data so the directory is portable across
// operating systems.
func keyFilePathInDir(dir string) (string, error) {
	if path := os.Getenv(KeyPathEnv); path != "" {
		return path, nil
	}
	if dir != "" {
		return filepath.Join(dir, "vault.key"), nil
	}
	if ucd, err := os.UserConfigDir(); err == nil {
		return filepath.Join(ucd, "aisense", "vault.key"), nil
	}
	fallbackDirMu.RLock()
	fb, warned := fallbackDir, warnedNextTo
	fallbackDirMu.RUnlock()
	if fb == "" {
		return "", fmt.Errorf("vault: no user config directory; set %s to a file only this account can read", KeyPathEnv)
	}
	if !warned {
		fallbackDirMu.Lock()
		warnedNextTo = true
		fallbackDirMu.Unlock()
		log.Printf("[vault] no user config directory: keeping the key in %s; set %s to choose another location.", fb, KeyPathEnv)
	}
	return filepath.Join(fb, "vault.key"), nil
}

func parseMasterKeyBytes(raw []byte) ([]byte, bool) {
	if len(raw) == keySize {
		return raw, true
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == keySize*2 {
		if decoded, err := hex.DecodeString(trimmed); err == nil && len(decoded) == keySize {
			return decoded, true
		}
	}
	return nil, false
}

// masterKeyAt loads the master key at path, creating it on first use.
func masterKeyAt(path string) ([]byte, error) {
	keyFileMu.Lock()
	defer keyFileMu.Unlock()
	switch raw, err := os.ReadFile(path); {
	case err == nil:
		key, ok := parseMasterKeyBytes(raw)
		if !ok {
			return nil, fmt.Errorf("vault: %s is not a %d-byte key", path, keySize)
		}
		restrictKeyFile(path)
		return key, nil
	case !os.IsNotExist(err):
		return nil, fmt.Errorf("vault: read key: %w", err)
	}
	key := make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("vault: random key: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("vault: create key directory: %w", err)
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return nil, fmt.Errorf("vault: write key: %w", err)
	}
	return key, nil
}

func readExistingMasterKey(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, ok := parseMasterKeyBytes(raw)
	if !ok {
		return nil, fmt.Errorf("vault: %s is not a %d-byte key", path, keySize)
	}
	restrictKeyFile(path)
	return key, nil
}

func wrapWithKeyFileInDir(dir string, key []byte) ([]byte, error) {
	path, err := keyFilePathInDir(dir)
	if err != nil {
		return nil, err
	}
	master, err := masterKeyAt(path)
	if err != nil {
		return nil, err
	}
	gcm, err := newGCM(master)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("vault: random nonce: %w", err)
	}
	out := append([]byte{tagKeyFile}, nonce...)
	return gcm.Seal(out, nonce, key, nil), nil
}

func unwrapWithMaster(master, blob []byte) ([]byte, error) {
	gcm, err := newGCM(master)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, blob[:nonceSize], blob[nonceSize:], nil)
}

func unwrapWithKeyFileInDir(dir string, blob []byte) ([]byte, error) {
	if len(blob) < nonceSize {
		return nil, errors.New("vault: wrapped key is damaged")
	}
	primary, err := keyFilePathInDir(dir)
	if err != nil {
		return nil, err
	}
	// When an explicit env key path is configured, strictly honor only that key.
	if os.Getenv(KeyPathEnv) != "" {
		master, err := masterKeyAt(primary)
		if err != nil {
			return nil, err
		}
		key, err := unwrapWithMaster(master, blob)
		if err != nil {
			return nil, fmt.Errorf("vault: this file was sealed with a different key (%s): %w", primary, err)
		}
		return key, nil
	}

	candidates := []string{primary}
	if dir != "" {
		if ucd, err := os.UserConfigDir(); err == nil {
			legacyPath := filepath.Join(ucd, "aisense", "vault.key")
			if legacyPath != primary {
				candidates = append(candidates, legacyPath)
			}
		}
	}

	var lastErr error
	for _, candidate := range candidates {
		master, readErr := readExistingMasterKey(candidate)
		if readErr != nil {
			if os.IsNotExist(readErr) {
				continue
			}
			lastErr = readErr
			continue
		}
		key, openErr := unwrapWithMaster(master, blob)
		if openErr == nil {
			return key, nil
		}
		lastErr = fmt.Errorf("vault: this file was sealed with a different key (%s): %w", candidate, openErr)
	}
	if lastErr != nil {
		return nil, lastErr
	}
	// No existing key file matched; create or surface error against primary.
	master, err := masterKeyAt(primary)
	if err != nil {
		return nil, err
	}
	key, err := unwrapWithMaster(master, blob)
	if err != nil {
		return nil, fmt.Errorf("vault: this file was sealed with a different key (%s): %w", primary, err)
	}
	return key, nil
}
