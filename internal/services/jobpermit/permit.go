// Package jobpermit holds the one object that lets an adapter call a provider:
// a Permit (GYST-200 N9, N10). It lives in its own package so that an adapter,
// which is another package's code, cannot build one with a struct literal: the
// fields are unexported. Mint is the only constructor and the engine's sending
// step is its only caller (an AST guard test in internal/services fails when
// any other file calls it).
package jobpermit

import (
	"errors"
	"sync/atomic"
)

// ErrTooLate: the lease, the claim or the expiry ended between the sending
// commit and the call. The adapter must not call the provider; the effect
// stays 'unknown' (the provider was not called, but it is never re-sent).
var ErrTooLate = errors.New("permit: too late to send")

// ErrNoPermit: Use on a nil or zero Permit.
var ErrNoPermit = errors.New("permit: none")

// Permit is single use. The zero value refuses.
type Permit struct {
	recheck func() error
	used    atomic.Bool
}

// Mint makes a permit whose Use runs recheck against wall time. Engine only.
func Mint(recheck func() error) *Permit { return &Permit{recheck: recheck} }

// Use must be the last call before the provider call. It works once; it
// re-reads token, lease and expiry against wall time, so a process that was
// paused after the commit and woke up late sends nothing. A read error is no.
func (p *Permit) Use() error {
	if p == nil || p.recheck == nil {
		return ErrNoPermit
	}
	if !p.used.CompareAndSwap(false, true) {
		return errors.New("permit: already used")
	}
	return p.recheck()
}
