package admin

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"strconv"
	"strings"
)

// The admin password only ever needs to be verified, never recovered for use
// elsewhere (unlike an upstream API key, which the vault stores reversibly so
// it can be put on the wire). Storing it as a one-way hash means someone who
// reads the credential files directly (a backup, a misconfigured share, a
// forensic image) cannot recover the admin's actual password for reuse
// elsewhere, as a reversible-encryption-only store would allow.
const passwordHashAlgo = "pbkdf2-sha256"

// pbkdf2Iterations follows the OWASP (2023) recommendation for
// PBKDF2-HMAC-SHA256: high enough to meaningfully slow offline cracking,
// low enough to stay well under a human-noticeable delay on a single login.
const pbkdf2Iterations = 210000

// HashPassword turns a plaintext admin password into its stored form:
// algo$iterations$salt$hash, salt and hash base64-encoded. Called whenever
// the admin password is set or changed (first run, migration, the settings
// panel) so a plaintext value is never written to config.
func HashPassword(plain string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	sum := pbkdf2SHA256([]byte(plain), salt, pbkdf2Iterations, sha256.Size)
	return strings.Join([]string{
		passwordHashAlgo,
		strconv.Itoa(pbkdf2Iterations),
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(sum),
	}, "$"), nil
}

// isHashedPassword reports whether stored is already HashPassword's output,
// as opposed to a legacy plaintext value awaiting migration.
func isHashedPassword(stored string) bool {
	return strings.HasPrefix(stored, passwordHashAlgo+"$")
}

// verifyHashedPassword checks candidate against a HashPassword-produced
// value. stored must already satisfy isHashedPassword.
func verifyHashedPassword(stored, candidate string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != passwordHashAlgo {
		return false
	}
	iterations, err := strconv.Atoi(parts[1])
	if err != nil || iterations <= 0 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(want) == 0 {
		return false
	}
	got := pbkdf2SHA256([]byte(candidate), salt, iterations, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// pbkdf2SHA256 implements PBKDF2 (RFC 8018) with HMAC-SHA256 as the PRF.
// Hand-rolled, not imported, because this repo has no third-party
// dependencies (bcrypt/scrypt/argon2/pbkdf2 all live outside the standard
// library); PBKDF2 itself is a short, precisely specified composition of
// crypto/hmac and crypto/sha256, both of which are stdlib.
func pbkdf2SHA256(password, salt []byte, iterations, keyLen int) []byte {
	hashLen := sha256.Size
	numBlocks := (keyLen + hashLen - 1) / hashLen
	dk := make([]byte, 0, numBlocks*hashLen)
	var blockIndex [4]byte
	for block := 1; block <= numBlocks; block++ {
		binary.BigEndian.PutUint32(blockIndex[:], uint32(block))
		h := hmac.New(sha256.New, password)
		h.Write(salt)
		h.Write(blockIndex[:])
		u := h.Sum(nil)
		t := make([]byte, len(u))
		copy(t, u)
		for i := 1; i < iterations; i++ {
			h = hmac.New(sha256.New, password)
			h.Write(u)
			u = h.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}
