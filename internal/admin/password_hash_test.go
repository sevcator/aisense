package admin

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"testing"
)

// PBKDF2 (RFC 8018) defines each block, at iteration count 1, as exactly
// HMAC(password, salt || BE32(blockIndex)), blocks concatenated and
// truncated to keyLen. Checking pbkdf2SHA256 against that definition
// computed directly with crypto/hmac — rather than against a memorized
// external hex vector, which risks a transcription error — exercises the
// block-index, concatenation and truncation logic independently.
func TestPBKDF2SHA256SingleIterationMatchesDefinition(t *testing.T) {
	password, salt := []byte("password"), []byte("salt")
	const keyLen = 40 // > sha256.Size, forcing two blocks
	got := pbkdf2SHA256(password, salt, 1, keyLen)

	var want []byte
	for block := uint32(1); len(want) < keyLen; block++ {
		h := hmac.New(sha256.New, password)
		h.Write(salt)
		var idx [4]byte
		binary.BigEndian.PutUint32(idx[:], block)
		h.Write(idx[:])
		want = append(want, h.Sum(nil)...)
	}
	want = want[:keyLen]
	if !bytes.Equal(got, want) {
		t.Fatalf("pbkdf2SHA256 iterations=1 mismatch:\n got  %x\n want %x", got, want)
	}
}

func TestPBKDF2SHA256IteratesAndRespondsToEveryInput(t *testing.T) {
	password, salt := []byte("password"), []byte("salt")
	a := pbkdf2SHA256(password, salt, 1000, 32)
	if b := pbkdf2SHA256(password, salt, 1000, 32); !bytes.Equal(a, b) {
		t.Fatal("not deterministic for identical inputs")
	}
	if one := pbkdf2SHA256(password, salt, 1, 32); bytes.Equal(a, one) {
		t.Fatal("iteration count had no effect on the output")
	}
	if diff := pbkdf2SHA256(password, []byte("salt2"), 1000, 32); bytes.Equal(a, diff) {
		t.Fatal("salt had no effect on the output")
	}
	if diff := pbkdf2SHA256([]byte("password2"), salt, 1000, 32); bytes.Equal(a, diff) {
		t.Fatal("password had no effect on the output")
	}
}

func TestHashPasswordRoundTrip(t *testing.T) {
	hash, err := HashPassword("correct-horse")
	if err != nil {
		t.Fatal(err)
	}
	if !isHashedPassword(hash) {
		t.Fatalf("HashPassword output not recognised as hashed: %s", hash)
	}
	if !verifyHashedPassword(hash, "correct-horse") {
		t.Fatal("correct password rejected")
	}
	if verifyHashedPassword(hash, "wrong") {
		t.Fatal("wrong password accepted")
	}
	other, err := HashPassword("correct-horse")
	if err != nil {
		t.Fatal(err)
	}
	if hash == other {
		t.Fatal("two hashes of the same password must differ (distinct salts)")
	}
}

func TestIsHashedPasswordRejectsLegacyPlaintext(t *testing.T) {
	for _, v := range []string{"", "admin", "correct-horse", "pbkdf2-sha", "pbkdf2-sha256"} {
		if isHashedPassword(v) {
			t.Fatalf("plaintext value misidentified as hashed: %q", v)
		}
	}
}

func TestVerifyHashedPasswordRejectsMalformed(t *testing.T) {
	for _, v := range []string{
		"pbkdf2-sha256$notanumber$c2FsdA$c2FsdA",
		"pbkdf2-sha256$1$not-base64!!$c2FsdA",
		"pbkdf2-sha256$1$c2FsdA$not-base64!!",
		"pbkdf2-sha256$1$c2FsdA",
	} {
		if verifyHashedPassword(v, "anything") {
			t.Fatalf("malformed stored hash accepted: %q", v)
		}
	}
}
