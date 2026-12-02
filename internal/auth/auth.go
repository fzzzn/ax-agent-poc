// Package auth provides a thread-safe, JSON-persisted tenant and credit store.
package auth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// Tenant is a billing account identified by an API key.
type Tenant struct {
	APIKey   string `json:"apiKey"`
	Tenant   string `json:"tenant"`
	Atespace string `json:"atespace"`
	Credits  int    `json:"credits"`
}

var (
	// ErrUnknownKey is returned when no tenant owns the API key.
	ErrUnknownKey = errors.New("auth: unknown api key")
	// ErrInsufficientCredits is returned when a deduction exceeds the balance.
	ErrInsufficientCredits = errors.New("auth: insufficient credits")
)

// Store keeps tenants in memory and persists them to <dataDir>/tenants.json.
type Store struct {
	mu      sync.Mutex
	path    string
	tenants []*Tenant
	byKey   map[string]*Tenant
}

// Open loads the tenant store, seeding demo tenants when it is empty or missing.
func Open(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("auth: create data dir: %w", err)
	}
	s := &Store{
		path:  filepath.Join(dataDir, "tenants.json"),
		byKey: make(map[string]*Tenant),
	}
	raw, err := os.ReadFile(s.path)
	switch {
	case err == nil && len(bytes.TrimSpace(raw)) > 0:
		if err := json.Unmarshal(raw, &s.tenants); err != nil {
			return nil, fmt.Errorf("auth: parse %s: %w", s.path, err)
		}
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("auth: read %s: %w", s.path, err)
	}
	for _, t := range s.tenants {
		if t == nil || t.APIKey == "" {
			return nil, fmt.Errorf("auth: invalid tenant in %s", s.path)
		}
		s.byKey[t.APIKey] = t
	}
	if len(s.tenants) == 0 {
		s.tenants = seedTenants()
		for _, t := range s.tenants {
			s.byKey[t.APIKey] = t
		}
		if err := s.persistLocked(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// GetByKey returns a copy of the tenant owning key.
func (s *Store) GetByKey(key string) (Tenant, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.byKey[key]
	if !ok {
		return Tenant{}, false
	}
	return *t, true
}

// DeductCredit removes n credits from key, failing when the balance is too low.
func (s *Store) DeductCredit(key string, n int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.byKey[key]
	if !ok {
		return ErrUnknownKey
	}
	if n < 0 {
		return errors.New("auth: negative deduction")
	}
	if t.Credits < n {
		return ErrInsufficientCredits
	}
	t.Credits -= n
	return s.persistLocked()
}

// RefundCredit returns n credits to key.
func (s *Store) RefundCredit(key string, n int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.byKey[key]
	if !ok {
		return ErrUnknownKey
	}
	if n < 0 {
		return errors.New("auth: negative refund")
	}
	t.Credits += n
	return s.persistLocked()
}

// persistLocked writes the store atomically. Callers must hold s.mu.
func (s *Store) persistLocked() error {
	raw, err := json.MarshalIndent(s.tenants, "", "  ")
	if err != nil {
		return fmt.Errorf("auth: encode tenants: %w", err)
	}
	raw = append(raw, '\n')
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return fmt.Errorf("auth: write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("auth: rename %s: %w", tmp, err)
	}
	return nil
}

func seedTenants() []*Tenant {
	return []*Tenant{
		{APIKey: "af_demo_key_001", Tenant: "demo", Atespace: "default", Credits: 10},
		{APIKey: "af_pro_key_002", Tenant: "acme", Atespace: "default", Credits: 25},
	}
}
