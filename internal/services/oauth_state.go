package services

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"sync"
	"time"
)

// OAuth state records (GYST-291, ADR 0017 section 3). The state is 32 random
// bytes, base64url, held only by the browser: the map is keyed by its SHA-256,
// so the raw value is nowhere in memory after the redirect. A restart drops
// every record ("try again"). Single use: Take removes the record before
// anything else is checked, so a replay or a second tab always fails.

const (
	oauthStateTTL = 10 * time.Minute
	oauthStateMax = 16
)

// OAuthStateRecord is what a started connect remembers.
type OAuthStateRecord struct {
	SessionHash string // SHA-256 of the session token that started it
	Grant       string
	Label       string
	Family      string // the callback path segment: google or zoho
	RedirectURI string // sent byte for byte at consent and at the exchange
	Verifier    string // PKCE verifier; "" when the provider has no PKCE
	created     time.Time
}

// OAuthStates is the in-memory store of started connects.
type OAuthStates struct {
	mu      sync.Mutex
	now     func() time.Time
	records map[[32]byte]OAuthStateRecord
	order   [][32]byte // oldest first
}

// NewOAuthStates builds the store on the service's clock (tests pin it; no
// raw time.Now outside internal/clock).
func NewOAuthStates(now func() time.Time) *OAuthStates {
	return &OAuthStates{now: now, records: map[[32]byte]OAuthStateRecord{}}
}

// New stores a record and returns the raw state for the consent URL.
func (s *OAuthStates) New(rec OAuthStateRecord) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	state := base64.RawURLEncoding.EncodeToString(raw)
	key := sha256.Sum256([]byte(state))
	rec.created = s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropExpiredLocked()
	for len(s.order) >= oauthStateMax {
		delete(s.records, s.order[0])
		s.order = s.order[1:]
	}
	s.records[key] = rec
	s.order = append(s.order, key)
	return state, nil
}

// Take removes the record named by state and returns it when it is still
// valid. The removal happens first, whatever the outcome.
func (s *OAuthStates) Take(state string) (OAuthStateRecord, bool) {
	key := sha256.Sum256([]byte(state))
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[key]
	if !ok {
		return OAuthStateRecord{}, false
	}
	delete(s.records, key)
	for i, k := range s.order {
		if k == key {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	if s.now().Sub(rec.created) > oauthStateTTL {
		return OAuthStateRecord{}, false
	}
	return rec, true
}

// Len is how many records are held (tests).
func (s *OAuthStates) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.records)
}

func (s *OAuthStates) dropExpiredLocked() {
	cut := s.now().Add(-oauthStateTTL)
	kept := s.order[:0]
	for _, k := range s.order {
		if s.records[k].created.Before(cut) {
			delete(s.records, k)
			continue
		}
		kept = append(kept, k)
	}
	s.order = kept
}
