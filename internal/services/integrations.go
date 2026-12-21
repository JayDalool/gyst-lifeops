package services

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
)

// Integration gates, markers and revoke (GYST-201 K2, plan review C1, C2, C4).
//
// An integration is usable only while ALL of these hold, read fresh on every
// request, claim and lease renewal:
//   1. its gate row in the database says "on";
//   2. its marker file data/credentials/<integration>.revoked does not exist
//      (lstat; a restored older database can say "on" again, a marker
//      outside the database can't be restored by a backup);
//   3. no in-process latch is set;
//   4. while it holds stored credentials, the key folder is trusted.
// Any read error refuses. Revoke sets the latch and cancels running requests
// FIRST, then writes the marker, then commits the gate change; a marker or a
// commit that fails alone never leaves access on (the latch stays), and
// RetryPending tries again.

var (
	// ErrIntegrationRevoked is every refusal by the gate. One text.
	ErrIntegrationRevoked = userError("This integration is switched off.")
	// ErrIntegrationUnknown: not in the registry.
	ErrIntegrationUnknown = userError("Unknown integration.")
	// ErrKeysLeft: Turn on is refused while a key file of the integration is left.
	ErrKeysLeft = userError("A key file of this integration is still on disk, so it can't be switched on.")
	// ErrRevokeUnfinished: the local revoke did not finish; access stays off and
	// the revoke is retried.
	ErrRevokeUnfinished = userError("Switched off, but not everything could be saved yet. Trying again.")
)

// Integrations owns the gate checks and the revoke of every integration in
// its registry.
type Integrations struct {
	Repo  *repository.Repository
	Store *CredentialStore // key folder and stored credentials
	Dir   string           // folder of the markers: the same folder as Store.Dir
	Now   func() time.Time
	// Audit builds the audit row written inside the revoke transaction.
	Actor repository.AuditEvent
	// EndJobs ends the open jobs that depend on an integration (GYST-201 K4).
	// It is the job engine's EndJobsOfIntegration, set by SetEndJobs once the engine exists. It runs AFTER
	// the gate commit, in its own transaction, and a failure leaves the revoke
	// pending so RetryPending runs it again (plan review C4).
	endJobs func(ctx context.Context, integration string) error

	mu      sync.Mutex
	known   map[string]bool
	latched map[string]bool
	pending map[string]bool // revokes whose marker or commit failed
	actors  map[string]repository.AuditEvent
	next    int
	cancels map[string]map[int]context.CancelFunc
}

// NewIntegrations registers the integrations by name. Names follow the same
// pattern as the gate table.
func NewIntegrations(repo *repository.Repository, store *CredentialStore, names ...string) (*Integrations, error) {
	m := &Integrations{Repo: repo, Store: store, Dir: store.Dir, known: map[string]bool{}, latched: map[string]bool{},
		pending: map[string]bool{}, actors: map[string]repository.AuditEvent{}, cancels: map[string]map[int]context.CancelFunc{}}
	for _, n := range names {
		if !integrationNamePattern.MatchString(n) {
			return nil, ErrCredentialInvalid
		}
		m.known[n] = true
	}
	return m, nil
}

func (m *Integrations) nowInstant() string {
	if m.Now != nil {
		return clock.FormatInstant(m.Now())
	}
	return clock.FormatInstant(clock.System().Now())
}

func (m *Integrations) markerPath(integration string) string {
	return filepath.Join(m.Dir, integration+".revoked")
}

func (m *Integrations) markerExists(integration string) (bool, error) {
	_, err := os.Lstat(m.markerPath(integration))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return true, err // a read error counts as present
}

// Allowed is the gate. nil means the integration may make a request now.
func (m *Integrations) Allowed(ctx context.Context, integration string) error {
	if !m.known[integration] {
		return ErrIntegrationUnknown
	}
	m.mu.Lock()
	latched := m.latched[integration]
	m.mu.Unlock()
	if latched {
		return ErrIntegrationRevoked
	}
	if present, err := m.markerExists(integration); present || err != nil {
		return ErrIntegrationRevoked
	}
	g, err := m.Repo.GetGate(ctx, integration)
	if err != nil || g == nil || g.State != "on" {
		return ErrIntegrationRevoked
	}
	// A folder that can't be trusted turns off an integration that holds
	// stored credentials (C2). One that holds none needs no folder.
	rows, err := m.Repo.ListCredentials(ctx)
	if err != nil {
		return ErrIntegrationRevoked
	}
	for _, r := range rows {
		if r.Integration == integration && r.State == "active" {
			if sealbox.CheckKeyDir(m.Dir, false) != nil {
				return ErrIntegrationRevoked
			}
			break
		}
	}
	return nil
}

// Revoked says whether the integration is REALLY switched off: its latch is
// set, its marker exists, or its gate row says "revoked". A read error is
// neither: it returns (false, err), because Allowed refuses on a failed read
// (fail closed) but a failed read must never END anything (GYST-201 K4: only a
// real revoke ends the jobs; a read that fails is tried again).
func (m *Integrations) Revoked(ctx context.Context, integration string) (bool, error) {
	if !m.known[integration] {
		return false, ErrIntegrationUnknown
	}
	m.mu.Lock()
	latched := m.latched[integration]
	m.mu.Unlock()
	if latched {
		return true, nil
	}
	if _, err := os.Lstat(m.markerPath(integration)); err == nil {
		return true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	g, err := m.Repo.GetGate(ctx, integration)
	if err != nil {
		return false, err
	}
	if g == nil {
		return false, nil // no gate row yet: not revoked, and Allowed refuses meanwhile
	}
	return g.State == "revoked", nil
}

// Track registers a running request FIRST and then reads the gate, so a
// revoke that lands between the two cancels it (plan: track, then read).
// release must be called when the response body is closed (C8).
func (m *Integrations) Track(ctx context.Context, integration string) (context.Context, func(), error) {
	if !m.known[integration] {
		return nil, nil, ErrIntegrationUnknown
	}
	tctx, cancel := context.WithCancel(ctx)
	m.mu.Lock()
	m.next++
	id := m.next
	if m.cancels[integration] == nil {
		m.cancels[integration] = map[int]context.CancelFunc{}
	}
	m.cancels[integration][id] = cancel
	m.mu.Unlock()
	release := func() {
		m.mu.Lock()
		delete(m.cancels[integration], id)
		m.mu.Unlock()
		cancel()
	}
	if err := m.Allowed(tctx, integration); err != nil {
		release()
		return nil, nil, err
	}
	return tctx, release, nil
}

// Running is how many tracked requests the integration has.
func (m *Integrations) Running(integration string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.cancels[integration])
}

func (m *Integrations) latch(integration string) {
	m.mu.Lock()
	m.latched[integration] = true
	cancels := make([]context.CancelFunc, 0, len(m.cancels[integration]))
	for _, c := range m.cancels[integration] {
		cancels = append(cancels, c)
	}
	m.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

// RevokeResult says what happened. The provider is never told here: provider
// revoke stays off until a provider's page and a test show it ends no other
// grant (plan review C6).
type RevokeResult struct {
	Latched, Marker, Committed, KeysRemoved bool
	ProviderTold                            bool // always false in K2
}

// Revoke switches an integration off for good. The caller has checked the
// password. Order: latch and cancel, marker (fsynced), one transaction (gate,
// rows, audit), key files. Any step that fails leaves access off and the
// revoke pending; RetryPending finishes it.
func (m *Integrations) Revoke(ctx context.Context, integration string) (RevokeResult, error) {
	return m.RevokeAs(ctx, integration, m.Actor)
}

// RevokeAs is Revoke with the actor of the audit row (the signed-in session).
func (m *Integrations) RevokeAs(ctx context.Context, integration string, actor repository.AuditEvent) (RevokeResult, error) {
	var res RevokeResult
	if !m.known[integration] {
		return res, ErrIntegrationUnknown
	}
	m.latch(integration)
	res.Latched = true
	m.mu.Lock()
	m.pending[integration] = true
	m.actors[integration] = actor
	m.mu.Unlock()
	return m.finishRevoke(ctx, integration, res)
}

func (m *Integrations) finishRevoke(ctx context.Context, integration string, res RevokeResult) (RevokeResult, error) {
	res.Latched = true
	if err := m.writeMarker(integration); err != nil {
		return res, ErrRevokeUnfinished
	}
	res.Marker = true
	at := m.nowInstant()
	m.mu.Lock()
	ev, haveActor := m.actors[integration]
	m.mu.Unlock()
	if !haveActor {
		ev = m.Actor
	}
	ev.Action, ev.Outcome, ev.Detail = AuditActionCredentialRevoked, AuditOutcomeSuccess, "revoked"
	ev.TargetRef = "credential:" + integration
	if err := validateAudit(ev); err != nil {
		return res, ErrRevokeUnfinished
	}
	if _, err := m.Repo.SetGateStateAudited(context.WithoutCancel(ctx), integration, "revoked", at, ev); err != nil {
		return res, ErrRevokeUnfinished
	}
	res.Committed = true
	if _, err := m.Store.RemoveKeyFilesOf(integration); err != nil {
		return res, ErrRevokeUnfinished
	}
	res.KeysRemoved = true
	m.mu.Lock()
	endJobs := m.endJobs
	m.mu.Unlock()
	if endJobs != nil {
		if err := endJobs(context.WithoutCancel(ctx), integration); err != nil {
			return res, ErrRevokeUnfinished
		}
	}
	m.mu.Lock()
	delete(m.pending, integration)
	m.mu.Unlock()
	return res, nil
}

func (m *Integrations) writeMarker(integration string) error {
	if err := sealbox.CheckKeyDir(m.Dir, true); err != nil {
		return err
	}
	f, err := os.OpenFile(m.markerPath(integration), os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	werr := f.Sync()
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	return sealbox.SyncDir(m.Dir)
}

// RetryPending finishes every revoke that did not finish. Run it every 5 s.
func (m *Integrations) RetryPending(ctx context.Context) {
	m.mu.Lock()
	var names []string
	for n := range m.pending {
		names = append(names, n)
	}
	m.mu.Unlock()
	for _, n := range names {
		_, _ = m.finishRevoke(ctx, n, RevokeResult{})
	}
}

// Start runs before any loop: for every integration, an existing marker with
// a gate that says "on" (a restored older database) is revoked again, and key
// files named by revoked rows are swept. Files named by no row are listed,
// never deleted. It makes the gate row of each integration when absent.
func (m *Integrations) Start(ctx context.Context) (SweepReport, error) {
	for n := range m.known {
		if _, err := m.Repo.EnsureGate(ctx, n, m.nowInstant()); err != nil {
			return SweepReport{}, ErrCredentialStore
		}
		present, err := m.markerExists(n)
		// Revoke only when the marker is REALLY there. A read error (a folder that
		// can't be searched for a moment) is not a marker: Allowed already refuses
		// on it, and a revoke here would delete the credential's key file for good.
		if err == nil && present {
			if _, rerr := m.Revoke(ctx, n); rerr != nil && !errors.Is(rerr, ErrRevokeUnfinished) {
				return SweepReport{}, rerr
			}
		}
	}
	return m.Store.Sweep(ctx)
}

// TurnOn switches a revoked integration on again. The caller has checked the
// password. Refused while a key file of it is left. The gate change commits
// first, the marker is removed after, the latch is cleared last: a crash
// between leaves it revoked.
func (m *Integrations) TurnOn(ctx context.Context, integration string) error {
	return m.TurnOnAs(ctx, integration, m.Actor)
}

// TurnOnAs is TurnOn with the actor of the audit row.
func (m *Integrations) TurnOnAs(ctx context.Context, integration string, actor repository.AuditEvent) error {
	if !m.known[integration] {
		return ErrIntegrationUnknown
	}
	left, err := m.Store.KeyFilesOf(integration)
	if err != nil || len(left) > 0 {
		return ErrKeysLeft
	}
	m.mu.Lock()
	pending := m.pending[integration]
	m.mu.Unlock()
	if pending {
		return ErrRevokeUnfinished
	}
	at := m.nowInstant()
	ev := actor
	ev.Action, ev.Outcome, ev.Detail = AuditActionCredentialCreated, AuditOutcomeSuccess, "turned_on"
	ev.TargetRef = "credential:" + integration
	if err := validateAudit(ev); err != nil {
		return ErrCredentialStore
	}
	if _, err := m.Repo.SetGateStateAudited(ctx, integration, "on", at, ev); err != nil {
		return ErrCredentialStore
	}
	if err := os.Remove(m.markerPath(integration)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ErrRevokeUnfinished
	}
	_ = sealbox.SyncDir(m.Dir)
	m.mu.Lock()
	delete(m.latched, integration)
	m.mu.Unlock()
	return nil
}

// SetEndJobs wires the job engine's end of jobs into the revoke. Safe while
// requests run (the engine is built later than the gate).
func (m *Integrations) SetEndJobs(f func(ctx context.Context, integration string) error) {
	m.mu.Lock()
	m.endJobs = f
	m.mu.Unlock()
}

// RunRetry calls RetryPending every 5 s until ctx ends, so a revoke whose
// marker, key removal or job end failed finishes without a restart.
func (m *Integrations) RunRetry(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.RetryPending(ctx)
		}
	}
}

// Names lists the registered integrations, sorted.
func (m *Integrations) Names() []string {
	out := make([]string, 0, len(m.known))
	for n := range m.known {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// State is what the Settings page may show about one integration.
type IntegrationState struct {
	Name    string
	Gate    string // "on" or "revoked"
	Pending bool   // revoked here, local steps not finished yet
}

// States reads every registered integration's gate. A read error shows as
// revoked: when the gate can't be read it is off.
func (m *Integrations) States(ctx context.Context) []IntegrationState {
	var out []IntegrationState
	for _, n := range m.Names() {
		st := IntegrationState{Name: n, Gate: "revoked"}
		if m.Allowed(ctx, n) == nil {
			st.Gate = "on"
		}
		m.mu.Lock()
		st.Pending = m.pending[n]
		m.mu.Unlock()
		out = append(out, st)
	}
	return out
}

// CancelRunning cancels the tracked requests of an integration without
// switching it off (removing a saved AI key: a question already running with
// that key must not finish with it).
func (m *Integrations) CancelRunning(integration string) {
	m.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(m.cancels[integration]))
	for _, c := range m.cancels[integration] {
		cancels = append(cancels, c)
	}
	m.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}
