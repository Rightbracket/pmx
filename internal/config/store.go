package config

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Rightbracket/pmx/internal/keychain"
)

// Paths are the files pmx owns.
type Paths struct {
	ConfigDir  string
	ConfigFile string
	SealFile   string
	AuditFile  string
}

// DefaultPaths returns the standard locations under a home directory.
//
// The location is not a trust decision: a config is only accepted if its seal
// matches the key in the Keychain, wherever the file lives.
func DefaultPaths(home string) Paths {
	dir := filepath.Join(home, ".config", "pmx")
	return Paths{
		ConfigDir:  dir,
		ConfigFile: filepath.Join(dir, "config.toml"),
		SealFile:   filepath.Join(dir, "config.toml.seal"),
		AuditFile:  filepath.Join(home, ".local", "state", "pmx", "audit.jsonl"),
	}
}

var (
	// ErrUninitialized means `pmx init` has not been run: there is neither a
	// config file nor a seal key.
	ErrUninitialized = errors.New("pmx is not initialized")
	// ErrSealInvalid means config.toml does not match its seal.
	ErrSealInvalid = errors.New("config seal invalid")
)

const sealPrefix = "v1 "

func computeSeal(key, data []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("pmx-config-seal-v1\n"))
	mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}

func sealKey(kc keychain.Store) ([]byte, error) {
	v, err := kc.Get(keychain.SealKey)
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(v)
	if err != nil || len(key) != 32 {
		return nil, errors.New("seal key in Keychain is malformed")
	}
	return key, nil
}

// NewSealKey creates and stores a random seal key.
func NewSealKey(kc keychain.Store) error {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	return kc.Set(keychain.SealKey, hex.EncodeToString(key))
}

// Load reads config.toml, checks its seal and validates it.
//
// It fails closed: any state other than "never initialized" or "sealed and
// valid" is an error. When pmx was never initialized it returns the built-in
// config together with ErrUninitialized.
func Load(p Paths, kc keychain.Store) (*Config, error) {
	data, readErr := os.ReadFile(p.ConfigFile)
	key, keyErr := sealKey(kc)

	if errors.Is(readErr, os.ErrNotExist) && errors.Is(keyErr, keychain.ErrNotFound) {
		return Builtin(), ErrUninitialized
	}
	if keyErr != nil {
		return nil, fmt.Errorf("%w: cannot read the seal key: %v", ErrSealInvalid, keyErr)
	}
	if readErr != nil {
		return nil, fmt.Errorf("%w: cannot read %s: %v", ErrSealInvalid, p.ConfigFile, readErr)
	}
	sealData, err := os.ReadFile(p.SealFile)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read %s: %v", ErrSealInvalid, p.SealFile, err)
	}
	got, ok := strings.CutPrefix(strings.TrimSpace(string(sealData)), sealPrefix)
	if !ok || !hmac.Equal([]byte(got), []byte(computeSeal(key, data))) {
		return nil, fmt.Errorf("%w: %s was changed without `pmx config seal`", ErrSealInvalid, p.ConfigFile)
	}
	return Parse(data)
}

// LoadUnverified reads and validates config.toml without checking the seal.
// Only `pmx config seal` may use it, after the admin passphrase check.
func LoadUnverified(p Paths) (*Config, error) {
	data, err := os.ReadFile(p.ConfigFile)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// Save validates the config, writes it and seals it.
func Save(p Paths, kc keychain.Store, c *Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	data, err := c.Encode()
	if err != nil {
		return err
	}
	// Make sure what we wrote reads back as the same thing we validated.
	if _, err := Parse(data); err != nil {
		return fmt.Errorf("config does not survive encoding: %w", err)
	}
	if err := os.MkdirAll(p.ConfigDir, 0o700); err != nil {
		return err
	}
	if err := writeAtomic(p.ConfigFile, data); err != nil {
		return err
	}
	return sealBytes(p, kc, data)
}

// Seal writes a fresh seal for the config file as it is on disk.
func Seal(p Paths, kc keychain.Store) error {
	data, err := os.ReadFile(p.ConfigFile)
	if err != nil {
		return err
	}
	if _, err := Parse(data); err != nil {
		return err
	}
	return sealBytes(p, kc, data)
}

func sealBytes(p Paths, kc keychain.Store, data []byte) error {
	key, err := sealKey(kc)
	if err != nil {
		return fmt.Errorf("cannot read the seal key: %w", err)
	}
	return writeAtomic(p.SealFile, []byte(sealPrefix+computeSeal(key, data)+"\n"))
}

func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".pmx-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
