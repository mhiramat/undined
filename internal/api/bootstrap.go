package api

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

// DefaultBootstrapTTL is the default lifetime for single-use browser launch tokens.
const DefaultBootstrapTTL = 30 * time.Second

// BootstrapStore manages short-lived, single-use tokens for browser auto-launch.
type BootstrapStore struct {
	mu     sync.Mutex
	tokens map[string]time.Time
	now    func() time.Time
}

// NewBootstrapStore returns an initialized BootstrapStore using time.Now.
func NewBootstrapStore() *BootstrapStore {
	return &BootstrapStore{
		tokens: make(map[string]time.Time),
		now:    time.Now,
	}
}

// Issue creates a cryptographically secure 256-bit single-use token valid for ttl.
func (s *BootstrapStore) Issue(ttl time.Duration) (string, error) {
	if s == nil {
		return "", errors.New("bootstrap store is nil")
	}
	if ttl <= 0 {
		ttl = DefaultBootstrapTTL
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	token := hex.EncodeToString(buf)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens == nil {
		s.tokens = make(map[string]time.Time)
	}
	now := s.nowTime()
	s.pruneLocked(now)
	s.tokens[token] = now.Add(ttl)
	return token, nil
}

// Consume atomically validates and invalidates token.
// It returns true only if the token existed and had not expired.
func (s *BootstrapStore) Consume(token string) bool {
	if s == nil || token == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	expiry, ok := s.tokens[token]
	if !ok {
		return false
	}
	// Always delete on first lookup to enforce single-use semantics.
	delete(s.tokens, token)
	return !s.nowTime().After(expiry)
}

func (s *BootstrapStore) nowTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *BootstrapStore) pruneLocked(now time.Time) {
	for tok, exp := range s.tokens {
		if now.After(exp) {
			delete(s.tokens, tok)
		}
	}
}
