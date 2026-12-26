//go:build !windows

package vault

import "fmt"

// Every OS wraps data keys using the portable cross-OS key file.
func wrapKeyInDir(dir string, key []byte) ([]byte, error) { return wrapWithKeyFileInDir(dir, key) }

func unwrapKeyInDir(dir string, blob []byte) ([]byte, error) {
	if len(blob) == 0 {
		return nil, fmt.Errorf("vault: wrapped key is missing")
	}
	switch blob[0] {
	case tagKeyFile:
		return unwrapWithKeyFileInDir(dir, blob[1:])
	case tagDPAPI:
		return nil, fmt.Errorf("vault: this legacy file was sealed by Windows DPAPI; load it once on Windows or export config before migrating")
	default:
		return nil, fmt.Errorf("vault: unknown key protection %d", blob[0])
	}
}
