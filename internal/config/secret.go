package config

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// HashParams are argon2id cost parameters.
type HashParams struct {
	MemoryKiB uint32
	Time      uint32
	Threads   uint8
}

// DefaultHashParams makes one verification take roughly 100 ms, which is
// negligible per CLI call and makes guessing impractical (DESIGN.md §7.3).
var DefaultHashParams = HashParams{MemoryKiB: 64 * 1024, Time: 3, Threads: 2}

const (
	hashKeyLen  = 32
	hashSaltLen = 16
	// CodePrefix marks an access code so it is recognisable in a file or log.
	CodePrefix = "pmc_"
)

var b32 = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// GenerateCode returns a fresh 128-bit access code.
func GenerateCode() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return CodePrefix + b32.EncodeToString(raw), nil
}

// HashSecret returns an argon2id hash in PHC string format.
func HashSecret(secret string, p HashParams) (string, error) {
	salt := make([]byte, hashSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(secret), salt, p.Time, p.MemoryKiB, p.Threads, hashKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, p.MemoryKiB, p.Time, p.Threads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

func parsePHC(phc string) (HashParams, []byte, []byte, error) {
	var p HashParams
	parts := strings.Split(phc, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return p, nil, nil, errors.New("not an argon2id hash")
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return p, nil, nil, errors.New("unsupported argon2 version")
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.MemoryKiB, &p.Time, &p.Threads); err != nil {
		return p, nil, nil, errors.New("bad argon2 parameters")
	}
	// Bounds keep a damaged hash from asking for absurd amounts of work.
	if p.MemoryKiB < 8 || p.MemoryKiB > 1<<21 || p.Time < 1 || p.Time > 16 || p.Threads < 1 {
		return p, nil, nil, errors.New("argon2 parameters out of range")
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < 8 {
		return p, nil, nil, errors.New("bad argon2 salt")
	}
	key, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(key) < 16 {
		return p, nil, nil, errors.New("bad argon2 hash")
	}
	return p, salt, key, nil
}

// VerifySecret reports whether secret matches the PHC hash.
// A malformed hash never matches.
func VerifySecret(phc, secret string) bool {
	p, salt, want, err := parsePHC(phc)
	if err != nil {
		return false
	}
	got := argon2.IDKey([]byte(secret), salt, p.Time, p.MemoryKiB, p.Threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// CleanCode removes what copy and paste adds around an access code: leading
// and trailing whitespace, and the bracketed-paste markers a terminal wraps a
// paste in. A code never contains either, so this cannot make a wrong code
// right.
func CleanCode(code string) string {
	code = strings.ReplaceAll(code, "\x1b[200~", "")
	code = strings.ReplaceAll(code, "\x1b[201~", "")
	return strings.TrimSpace(code)
}
