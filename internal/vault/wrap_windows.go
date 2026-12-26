//go:build windows

package vault

import (
	"fmt"
	"syscall"
	"unsafe"
)

// Legacy Windows DPAPI support is retained strictly for reading old vaults so
// they automatically migrate to the cross-OS portable key file on load. All new
// writes use wrapWithKeyFileInDir so vaults work identically across any OS.
var (
	crypt32           = syscall.NewLazyDLL("crypt32.dll")
	kernel32dll       = syscall.NewLazyDLL("kernel32.dll")
	procProtectData   = crypt32.NewProc("CryptProtectData")
	procUnprotectData = crypt32.NewProc("CryptUnprotectData")
	procLocalFree     = kernel32dll.NewProc("LocalFree")
)

const cryptProtectUIForbidden = 0x1

var appEntropy = []byte("aisense.vault.v1")

type dataBlob struct {
	size uint32
	data *byte
}

func newBlob(b []byte) dataBlob {
	if len(b) == 0 {
		return dataBlob{}
	}
	return dataBlob{size: uint32(len(b)), data: &b[0]}
}

func (b dataBlob) bytes() []byte {
	if b.data == nil || b.size == 0 {
		return nil
	}
	return append([]byte(nil), unsafe.Slice(b.data, b.size)...)
}

func (b dataBlob) free() {
	if b.data != nil {
		_, _, _ = procLocalFree.Call(uintptr(unsafe.Pointer(b.data)))
	}
}

func wrapKeyInDir(dir string, key []byte) ([]byte, error) {
	return wrapWithKeyFileInDir(dir, key)
}

func unwrapKeyInDir(dir string, blob []byte) ([]byte, error) {
	if len(blob) == 0 {
		return nil, fmt.Errorf("vault: wrapped key is missing")
	}
	switch blob[0] {
	case tagKeyFile:
		return unwrapWithKeyFileInDir(dir, blob[1:])
	case tagDPAPI:
		return unprotectDPAPI(blob[1:])
	default:
		return nil, fmt.Errorf("vault: unknown key protection %d", blob[0])
	}
}

func protectDPAPI(plain []byte) ([]byte, error) {
	in, entropy, out := newBlob(plain), newBlob(appEntropy), dataBlob{}
	ret, _, err := procProtectData.Call(
		uintptr(unsafe.Pointer(&in)), 0, uintptr(unsafe.Pointer(&entropy)), 0, 0,
		cryptProtectUIForbidden, uintptr(unsafe.Pointer(&out)),
	)
	if ret == 0 {
		return nil, fmt.Errorf("vault: windows could not protect the key: %w", err)
	}
	defer out.free()
	return out.bytes(), nil
}

func unprotectDPAPI(sealed []byte) ([]byte, error) {
	in, entropy, out := newBlob(sealed), newBlob(appEntropy), dataBlob{}
	ret, _, err := procUnprotectData.Call(
		uintptr(unsafe.Pointer(&in)), 0, uintptr(unsafe.Pointer(&entropy)), 0, 0,
		cryptProtectUIForbidden, uintptr(unsafe.Pointer(&out)),
	)
	if ret == 0 {
		return nil, fmt.Errorf("vault: this legacy file belongs to another Windows account or machine: %w", err)
	}
	defer out.free()
	return out.bytes(), nil
}
