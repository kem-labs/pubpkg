package auth

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Password length limits. The upper one bounds the work a request can cause.
const (
	MinPasswordLength = 10
	MaxPasswordLength = 256
)

// pbkdf2Iterations follows OWASP's recommendation for PBKDF2-HMAC-SHA256.
// PBKDF2 is used because it is in the standard library; the stored format
// names the algorithm and its cost so both can change later.
const pbkdf2Iterations = 600_000

const passwordScheme = "pbkdf2-sha256"

// CheckPassword reports why a new password is not acceptable.
func CheckPassword(password string) error {
	n := utf8.RuneCountInString(password)
	switch {
	case n < MinPasswordLength:
		return fmt.Errorf("the password must be at least %d characters long", MinPasswordLength)
	case len(password) > MaxPasswordLength:
		return fmt.Errorf("the password must be at most %d bytes long", MaxPasswordLength)
	}
	return nil
}

// HashPassword returns the form in which a password is stored.
func HashPassword(password string) (string, error) {
	if err := CheckPassword(password); err != nil {
		return "", err
	}
	var salt [16]byte
	rand.Read(salt[:]) // never fails; see crypto/rand
	return hashPassword(password, salt[:], pbkdf2Iterations)
}

func hashPassword(password string, salt []byte, iterations int) (string, error) {
	key, err := pbkdf2.Key(sha256.New, password, salt, iterations, 32)
	if err != nil {
		return "", err
	}
	enc := base64.RawStdEncoding
	return fmt.Sprintf("%s$%d$%s$%s", passwordScheme, iterations, enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

// dummyHash is verified against when there is no user or no password, so
// that the response time does not reveal which email addresses exist.
var dummyHash, _ = hashPassword("a password nobody has", make([]byte, 16), pbkdf2Iterations)

// VerifyPassword reports whether password matches the stored hash. An empty
// or malformed hash never matches, and costs as much time as a real one.
func VerifyPassword(hash, password string) bool {
	if len(password) > MaxPasswordLength {
		return false
	}
	ok, err := verifyPassword(hash, password)
	if err != nil {
		verifyPassword(dummyHash, password)
		return false
	}
	return ok
}

func verifyPassword(hash, password string) (bool, error) {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != passwordScheme {
		return false, errors.New("unknown password hash format")
	}
	iterations, err := strconv.Atoi(parts[1])
	if err != nil || iterations < 1 || iterations > 10_000_000 {
		return false, errors.New("bad iteration count")
	}
	enc := base64.RawStdEncoding
	salt, err1 := enc.DecodeString(parts[2])
	want, err2 := enc.DecodeString(parts[3])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false, errors.New("bad password hash encoding")
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iterations, len(want))
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}
