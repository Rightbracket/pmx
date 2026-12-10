// Package keychain stores pmx secrets: Bridge passwords, the config seal key
// and the admin passphrase hash. The real store is the macOS Keychain; tests
// use the in-memory one.
package keychain

import (
	"errors"
	"sync"

	"github.com/zalando/go-keyring"
)

// Service is the Keychain service name for every pmx item.
const Service = "pmx"

// Item names.
const (
	SealKey         = "config-seal-key"
	AdminPassphrase = "admin-passphrase"
)

// BridgePassword is the item name for an account's Bridge password.
func BridgePassword(account string) string { return "bridge/" + account }

// ErrNotFound is returned when an item does not exist.
var ErrNotFound = errors.New("keychain item not found")

// Store is a secret store.
type Store interface {
	Get(key string) (string, error)
	Set(key, value string) error
	Delete(key string) error
}

// System is the operating system keychain.
type System struct{}

func (System) Get(key string) (string, error) {
	v, err := keyring.Get(Service, key)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", ErrNotFound
	}
	return v, err
}

func (System) Set(key, value string) error { return keyring.Set(Service, key, value) }

func (System) Delete(key string) error {
	err := keyring.Delete(Service, key)
	if errors.Is(err, keyring.ErrNotFound) {
		return ErrNotFound
	}
	return err
}

// Mem is an in-memory Store for tests.
type Mem struct {
	mu    sync.Mutex
	items map[string]string
}

// NewMem returns an empty in-memory store.
func NewMem() *Mem { return &Mem{items: map[string]string{}} }

func (m *Mem) Get(key string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.items[key]
	if !ok {
		return "", ErrNotFound
	}
	return v, nil
}

func (m *Mem) Set(key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[key] = value
	return nil
}

func (m *Mem) Delete(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.items[key]; !ok {
		return ErrNotFound
	}
	delete(m.items, key)
	return nil
}
