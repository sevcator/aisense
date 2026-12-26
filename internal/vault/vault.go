// Package vault keeps aisense's files encrypted with AES-256-GCM using a
// portable, OS-independent key file so installations work identically on
// Windows, Linux, macOS, BSD, and containers.
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// magic marks a sealed file and carries the format version.
const magic = "AISENSE\x01"

const (
	keySize   = 32
	nonceSize = 12
	// A wrapped key stays small; anything larger is a damaged or foreign file.
	maxWrappedKey = 8 << 10
)

// ErrNotSealed reports a file that was not written by this package.
var ErrNotSealed = errors.New("not a sealed aisense file")

// IsSealed reports whether data was written by Seal.
func IsSealed(data []byte) bool {
	return len(data) >= len(magic) && string(data[:len(magic)]) == magic
}

type cachedSeal struct {
	key     []byte
	wrapped []byte
}

// Data keys are cached per resolved master-key identity so repeated saves
// avoid re-wrapping while different config directories or env overrides remain
// completely isolated.
var (
	keyMu      sync.Mutex
	sealCache  = map[string]cachedSeal{}
	openedKeys sync.Map // cacheKey(dir, wrapped) -> unwrapped key
)

func sealCacheID(dir string) (string, error) {
	path, err := keyFilePathInDir(dir)
	if err != nil {
		return "", err
	}
	master, err := masterKeyAt(path)
	if err != nil {
		return "", err
	}
	return path + "\x00" + string(master), nil
}

func sealingKeyInDir(dir string) (key, wrapped []byte, err error) {
	cacheID, err := sealCacheID(dir)
	if err != nil {
		return nil, nil, err
	}
	keyMu.Lock()
	defer keyMu.Unlock()
	if entry, ok := sealCache[cacheID]; ok {
		return entry.key, entry.wrapped, nil
	}
	key = make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		return nil, nil, fmt.Errorf("vault: random key: %w", err)
	}
	if wrapped, err = wrapKeyInDir(dir, key); err != nil {
		return nil, nil, err
	}
	if len(wrapped) > maxWrappedKey {
		return nil, nil, errors.New("vault: wrapped key is too large")
	}
	sealCache[cacheID] = cachedSeal{key: key, wrapped: wrapped}
	openedKeys.Store(cacheID+"\x00"+string(wrapped), key)
	return key, wrapped, nil
}

// Seal encrypts plain using the default cross-OS key file.
func Seal(plain []byte) ([]byte, error) {
	return SealInDir("", plain)
}

// SealInDir encrypts plain using the portable key file in dir (or
// AISENSE_VAULT_KEY when set). The result is verified before returning.
func SealInDir(dir string, plain []byte) ([]byte, error) {
	key, wrapped, err := sealingKeyInDir(dir)
	if err != nil {
		return nil, err
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("vault: random nonce: %w", err)
	}
	out := make([]byte, 0, len(magic)+4+len(wrapped)+nonceSize+len(plain)+gcm.Overhead())
	out = append(out, magic...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(wrapped)))
	out = append(out, wrapped...)
	out = append(out, nonce...)
	out = gcm.Seal(out, nonce, plain, nil)
	if check, err := OpenInDir(dir, out); err != nil {
		return nil, fmt.Errorf("vault: sealed data failed verification: %w", err)
	} else if string(check) != string(plain) {
		return nil, errors.New("vault: sealed data did not verify")
	}
	return out, nil
}

// Open decrypts data written by Seal.
func Open(data []byte) ([]byte, error) {
	return OpenInDir("", data)
}

// OpenInDir decrypts data using the portable key file in dir (or legacy
// fallback locations for seamless migration).
func OpenInDir(dir string, data []byte) ([]byte, error) {
	if !IsSealed(data) {
		return nil, ErrNotSealed
	}
	rest := data[len(magic):]
	if len(rest) < 4 {
		return nil, errors.New("vault: file is truncated")
	}
	size := binary.BigEndian.Uint32(rest[:4])
	rest = rest[4:]
	if size > maxWrappedKey || len(rest) < int(size)+nonceSize {
		return nil, errors.New("vault: file is damaged")
	}
	key, err := openKeyInDir(dir, rest[:size])
	if err != nil {
		return nil, err
	}
	rest = rest[size:]
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, rest[:nonceSize], rest[nonceSize:], nil)
	if err != nil {
		return nil, fmt.Errorf("vault: file was changed or sealed with another key: %w", err)
	}
	return plain, nil
}

// OpenOrPlain reads both sealed files and plain text files.
func OpenOrPlain(data []byte) (plain []byte, sealed bool, err error) {
	return OpenOrPlainInDir("", data)
}

// OpenOrPlainInDir reads both sealed files (using dir's portable key) and plain
// text files.
func OpenOrPlainInDir(dir string, data []byte) (plain []byte, sealed bool, err error) {
	if !IsSealed(data) {
		return data, false, nil
	}
	plain, err = OpenInDir(dir, data)
	return plain, true, err
}

// NeedsMigration reports whether sealed data still uses legacy OS-specific
// protection (Windows DPAPI) or a legacy user-config-dir key instead of the
// portable key file beside the config in dir.
func NeedsMigration(dir string, data []byte) bool {
	if !IsSealed(data) {
		return false
	}
	rest := data[len(magic):]
	if len(rest) < 4 {
		return false
	}
	size := binary.BigEndian.Uint32(rest[:4])
	rest = rest[4:]
	if size == 0 || size > maxWrappedKey || len(rest) < int(size) {
		return false
	}
	wrapped := rest[:size]
	if wrapped[0] == tagDPAPI {
		return true
	}
	if wrapped[0] != tagKeyFile || dir == "" || os.Getenv(KeyPathEnv) != "" {
		return false
	}
	localKey := filepath.Join(dir, "vault.key")
	master, err := readExistingMasterKey(localKey)
	if err != nil {
		return true
	}
	_, err = unwrapWithMaster(master, wrapped[1:])
	return err != nil
}

func openKeyInDir(dir string, wrapped []byte) ([]byte, error) {
	cachePrefix := dir + "\x00" + os.Getenv(KeyPathEnv)
	if path, err := keyFilePathInDir(dir); err == nil {
		if master, err := readExistingMasterKey(path); err == nil {
			cachePrefix = path + "\x00" + string(master)
		}
	}
	cacheKey := cachePrefix + "\x00" + string(wrapped)
	if cached, ok := openedKeys.Load(cacheKey); ok {
		return cached.([]byte), nil
	}
	key, err := unwrapKeyInDir(dir, wrapped)
	if err != nil {
		return nil, err
	}
	openedKeys.Store(cacheKey, key)
	return key, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("vault: cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("vault: gcm: %w", err)
	}
	return gcm, nil
}
