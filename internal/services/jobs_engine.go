package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"sync"
	"time"

	"lifeops-tracker/internal/panicsafe"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services/jobpermit"
)

// The job engine (GYST-200 J1). One claimed job at a time per caller; the
// lanes, ticks and slots that call Process come in J2.
//
// The rule that matters: an external effect is committed as 'sending' and
// written to data/jobs.mark BEFORE the call, and it never goes back. A crash,
// timeout or paused owner leaves it 'unknown'. It is asked of the provider if
// the adapter has a query, else listed, and never sent again blind.

// SendResult is how an adapter reports one call.
type SendResult struct {
	State string // repository.EffectSent, EffectNotSent or EffectUnknown
	Code  string // a code word: ok, not_connected, rejected, refused, timeout, ...
}

// Adapter outcomes. Only NotConnected allows one new attempt: it means the
// call never reached the provider (a dial or TLS failure before any byte of
// the request could have left).
func SentOK() SendResult { return SendResult{State: repository.EffectSent, Code: "ok"} }
func NotConnected() SendResult {
	return SendResult{State: repository.EffectNotSent, Code: "not_connected"}
}
func Rejected() SendResult              { return SendResult{State: repository.EffectNotSent, Code: "rejected"} }
func Refused() SendResult               { return SendResult{State: repository.EffectNotSent, Code: "refused"} }
func UnknownResult(c string) SendResult { return SendResult{State: repository.EffectUnknown, Code: c} }

// QueryAnswer is what a provider query says about a client key.
type QueryAnswer int

const (
	QueryFound QueryAnswer = iota
	QueryAbsent
)

// ErrNoQuery: the adapter cannot ask the provider; the effect stays listed.
var ErrNoQuery = errors.New("adapter has no query")

// JobAdapter is one external system. Send must call p.Use() last, right before
// the provider call, and must not call the provider when Use fails.
type JobAdapter interface {
	Name() string
	Send(ctx context.Context, p *jobpermit.Permit, e repository.Effect) SendResult
	// Query asks the provider whether the client key arrived. An error keeps
	// the effect unknown (and is counted as a check).
	Query(ctx context.Context, e repository.Effect) (QueryAnswer, error)
}

// JobKind registers one kind of job.
type JobKind struct {
	Name    string
	Lane    string
	Class   string
	MaxRun  time.Duration // the context is cancelled and renewal stops (N11)
	Adapter string        // effect kinds: the adapter their effects name
	// Tx is the work of an internal (DB-only) job. It runs in the same
	// transaction as the end of the job: exactly once.
	Tx func(ctx context.Context, conn *sql.Conn, j *repository.Job) error
	// Run is the work of a read job (a provider read that is safe to repeat).
	Run func(ctx context.Context, j *repository.Job) error

	// ProviderWrite and Approval mark kinds the engine refuses to register (N5,
	// N13): a write to a provider and anything an approval gates are not built here.
	ProviderWrite bool
	Approval      bool

	// Integration names the one integration this kind calls (GYST-201 K4), or
	// "". A kind of a switched-off integration is not claimed, loses lease
	// renewal and its permit, and its open jobs are ended 'held' (see
	// EndJobsOfIntegration). The kind-to-integration link lives here, in code,
	// so the jobs table needs no new column.
	Integration string
}

// IntegrationGate is the part of *Integrations the engine needs: the same
// fresh read (database gate, marker file, latch) that every request makes.
type IntegrationGate interface {
	Allowed(ctx context.Context, integration string) error
	// Revoked is true only for a real revoke; a failed read is (false, err).
	Revoked(ctx context.Context, integration string) (bool, error)
	Names() []string
}

var kindName = regexp.MustCompile(`^[a-z0-9_.]{1,48}$`)

// JobEngine owns the kinds, the adapters and the gate.
type JobEngine struct {
	repo    *repository.Repository
	mark    *Mark
	now     func() time.Time
	lease   time.Duration
	renew   time.Duration
	allowAI bool
	integ   IntegrationGate

	mu       sync.Mutex
	kinds    map[string]JobKind
	adapters map[string]JobAdapter
	gate     SendsGate

	// Point is the crash-test hook; nil in production.
	Point func(string)
}

// NewJobEngine builds the engine. lease is 30 s in production; tests shorten it.
func NewJobEngine(repo *repository.Repository, mark *Mark, now func() time.Time, lease time.Duration) *JobEngine {
	return &JobEngine{repo: repo, mark: mark, now: now, lease: lease, renew: lease / 3,
		kinds: map[string]JobKind{}, adapters: map[string]JobAdapter{}}
}

// AllowAIKinds lets AI adapter kinds register. Production leaves it off until
// GYST-199 A2 is live (tech review GATE J2-2).
func (e *JobEngine) AllowAIKinds() { e.allowAI = true }

// SetIntegrations gives the engine the integration gate. A kind that names an
// integration can only be registered after this call (K4).
func (e *JobEngine) SetIntegrations(g IntegrationGate) {
	e.mu.Lock()
	e.integ = g
	e.mu.Unlock()
}

// Register refuses kinds the engine must not run (startup fails on the error).
func (e *JobEngine) Register(k JobKind) error {
	if !kindName.MatchString(k.Name) {
		return fmt.Errorf("job kind %q: bad name", k.Name)
	}
	if k.ProviderWrite || k.Approval {
		return fmt.Errorf("job kind %q: provider writes and approvals are not run by this engine", k.Name)
	}
	switch k.Lane {
	case repository.LaneCritical, repository.LaneNormal, repository.LaneAI:
	default:
		return fmt.Errorf("job kind %q: bad lane %q", k.Name, k.Lane)
	}
	if k.MaxRun <= 0 {
		return fmt.Errorf("job kind %q: no maximum run time", k.Name)
	}
	switch k.Class {
	case repository.ClassInternal:
		if k.Tx == nil {
			return fmt.Errorf("job kind %q: internal kind without Tx", k.Name)
		}
	case repository.ClassRead:
		if k.Run == nil {
			return fmt.Errorf("job kind %q: read kind without Run", k.Name)
		}
	case repository.ClassEffect:
		if k.Adapter == "" {
			return fmt.Errorf("job kind %q: effect kind without adapter", k.Name)
		}
		if k.Adapter == "ai" && !e.allowAI {
			return fmt.Errorf("job kind %q: AI kinds wait for GYST-199 A2", k.Name)
		}
	default:
		return fmt.Errorf("job kind %q: bad class %q", k.Name, k.Class)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if k.Integration != "" {
		// A kind that names an integration is only safe with the gate behind it,
		// and only for an integration the gate knows (a typo would never close).
		if e.integ == nil {
			return fmt.Errorf("job kind %q: names an integration but the engine has no integration gate", k.Name)
		}
		known := false
		for _, n := range e.integ.Names() {
			known = known || n == k.Integration
		}
		if !known {
			return fmt.Errorf("job kind %q: unknown integration %q", k.Name, k.Integration)
		}
	}
	if _, dup := e.kinds[k.Name]; dup {
		return fmt.Errorf("job kind %q registered twice", k.Name)
	}
	e.kinds[k.Name] = k
	return nil
}

// RegisterAdapter adds an adapter.
func (e *JobEngine) RegisterAdapter(a JobAdapter) {
	e.mu.Lock()
	e.adapters[a.Name()] = a
	e.mu.Unlock()
}

// SetGate records the start check's verdict. Closed sends: effect kinds are
// not claimable, DB-only and read kinds still run.
func (e *JobEngine) SetGate(g SendsGate) {
	e.mu.Lock()
	e.gate = g
	e.mu.Unlock()
}

// Gate returns the current verdict.
func (e *JobEngine) Gate() SendsGate {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.gate
}

func (e *JobEngine) point(p string) {
	if e.Point != nil {
		e.Point(p)
	}
}

// ClaimableKinds are the kinds of lane this binary knows, minus effect kinds
// while sends are closed (N8: a lane claims only kinds registered here).
func (e *JobEngine) ClaimableKinds(lane string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for n, k := range e.kinds {
		if k.Lane != lane || (k.Class == repository.ClassEffect && !e.gate.Open) {
			continue
		}
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// claimableNow is ClaimableKinds minus the kinds of an integration that is
// switched off (gate check 1 of 4: the claim).
func (e *JobEngine) claimableNow(ctx context.Context, lane string) []string {
	var out []string
	for _, n := range e.ClaimableKinds(lane) {
		e.mu.Lock()
		k := e.kinds[n]
		e.mu.Unlock()
		if e.integrationOpen(ctx, k) {
			out = append(out, n)
		}
	}
	return out
}

func token() string { return newMarkID() }

// integrationOpen is the gate read of a kind: true for a kind with no
// integration. Any refusal or read error is closed.
func (e *JobEngine) integrationOpen(ctx context.Context, k JobKind) bool {
	if k.Integration == "" {
		return true
	}
	e.mu.Lock()
	g := e.integ
	e.mu.Unlock()
	return g != nil && g.Allowed(ctx, k.Integration) == nil
}

// integrationRevoked is true only for a real revoke (Revoked says true with no
// error). A kind with no integration, a failed read and a gate that is merely
// closed for another reason are all false.
func (e *JobEngine) integrationRevoked(ctx context.Context, k JobKind) bool {
	if k.Integration == "" {
		return false
	}
	e.mu.Lock()
	g := e.integ
	e.mu.Unlock()
	if g == nil {
		return false
	}
	revoked, err := g.Revoked(ctx, k.Integration)
	return err == nil && revoked
}

// kindsOf lists the registered kinds of an integration.
func (e *JobEngine) kindsOf(integration string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for n, k := range e.kinds {
		if k.Integration == integration {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// EndJobsOfIntegration ends the open jobs of every kind of the integration
// (GYST-201 K4): ready ones 'held', planned effects not_sent 'held', running
// ones without a call in flight 'held'. It is the second, retried transaction
// of a revoke (never part of the gate commit) and is idempotent.
func (e *JobEngine) EndJobsOfIntegration(ctx context.Context, integration string) error {
	_, err := e.repo.EndJobsOfKinds(ctx, e.kindsOf(integration), e.now())
	return err
}

// endClosedIntegrations is the same end, for every integration whose gate is
// closed right now. It runs before each claim, so a job enqueued after the
// revoke (the next six-hour slot), a revoke made by another process and a
// restored database are all caught. One read per tick when nothing is open.
func (e *JobEngine) endClosedIntegrations(ctx context.Context) {
	e.mu.Lock()
	byInteg := map[string][]string{}
	for n, k := range e.kinds {
		if k.Integration != "" {
			byInteg[k.Integration] = append(byInteg[k.Integration], n)
		}
	}
	e.mu.Unlock()
	for integ, kinds := range byInteg {
		if e.integrationOpen(ctx, JobKind{Integration: integ}) {
			continue
		}
		// Closed is not the same as revoked: a gate read that failed refuses the
		// claim (fail closed) but ends nothing. Only a real revoke ends jobs; a
		// failed read is asked again on the next tick.
		e.mu.Lock()
		g := e.integ
		e.mu.Unlock()
		if revoked, err := g.Revoked(ctx, integ); err != nil || !revoked {
			continue
		}
		if n, err := e.repo.OpenJobsOfKinds(ctx, kinds); err != nil || n == 0 {
			continue
		}
		_, _ = e.repo.EndJobsOfKinds(ctx, kinds, e.now())
	}
}

// ClaimAndRun claims one job of lane and processes it. ran is false when
// nothing was due. An error is a store failure; a job's own failure is
// recorded in the row.
func (e *JobEngine) ClaimAndRun(ctx context.Context, lane string) (ran bool, err error) {
	e.point("before_claim")
	tok := token()
	e.endClosedIntegrations(ctx)
	j, err := e.repo.ClaimJob(ctx, e.now(), lane, e.claimableNow(ctx, lane), e.lease, tok)
	if err != nil || j == nil {
		return false, err
	}
	e.point("after_claim")
	e.Process(ctx, j)
	return true, nil
}

// Process runs one claimed job to its end or its next state. It renews the
// lease while the work runs, stops renewing at the kind's maximum run time,
// turns a panic into a failure and a lost claim into a quiet stop.
func (e *JobEngine) Process(ctx context.Context, j *repository.Job) {
	e.mu.Lock()
	kind, ok := e.kinds[j.Kind]
	gate := e.gate
	e.mu.Unlock()
	if !ok {
		return // claimed only by a kind this binary knows; defensive
	}
	runCtx, cancel := context.WithTimeout(ctx, kind.MaxRun)
	defer cancel()
	stopRenew := make(chan struct{})
	lost := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// The one panic rule for this goroutine (TestEveryGoStatementIsGuarded):
		// type and place only, never the value, then the lease simply ends.
		defer func() {
			if r := recover(); r != nil {
				typ, at := panicsafe.Describe(r)
				slog.Error("job renewal panicked", "event", "jobs.renew_panic", "type", typ, "at", at)
			}
		}()
		e.renewLoop(runCtx, j, kind, stopRenew, lost, cancel)
	}()
	defer func() { close(stopRenew); wg.Wait() }()

	defer func() {
		if r := recover(); r != nil {
			// No panic value is logged or stored: it may hold a secret.
			e.failTry(ctx, j, "panic")
		}
	}()
	// Gate check 2 of 4: a claim that slipped in before the revoke is ended
	// before any work. The kind is not run. A confirmed revoke ends the closed
	// integrations' jobs; a gate read that fails hands the job back to ready,
	// one tick later, and counts no failure.
	if !e.integrationOpen(ctx, kind) {
		e.closedOrUnreadable(ctx, j, kind)
		return
	}
	e.point("job_started")
	switch kind.Class {
	case repository.ClassInternal:
		err := e.repo.CompleteJob(ctx, j.ID, j.ClaimToken, e.now(), func(c context.Context, conn *sql.Conn) error {
			return kind.Tx(c, conn, j)
		})
		e.point("after_internal")
		e.afterWork(ctx, j, err)
	case repository.ClassRead:
		err := kind.Run(runCtx, j)
		if err == nil {
			err = e.repo.CompleteJob(ctx, j.ID, j.ClaimToken, e.now(), nil)
		}
		e.afterWork(ctx, j, err)
	case repository.ClassEffect:
		e.runEffects(ctx, runCtx, j, kind, gate)
	}
}

func (e *JobEngine) afterWork(ctx context.Context, j *repository.Job, err error) {
	switch {
	case err == nil, errors.Is(err, repository.ErrJobLost):
		// a lost owner stops and touches nothing else (C7)
	default:
		e.failTry(ctx, j, "error")
	}
}

func (e *JobEngine) failTry(ctx context.Context, j *repository.Job, code string) {
	if _, err := e.repo.FailJobTry(ctx, j.ID, j.ClaimToken, code, e.now()); err != nil {
		// ErrEffectOpen or ErrJobLost: the job ends through recovery or finish.
		_ = err
	}
}

// closedOrUnreadable handles a gate that says closed to a job already claimed.
// A real revoke ends the jobs of the integration. Anything else (a failed gate
// read) gives this job back to ready after one tick and counts no failure, so
// it is not left 'running' until its lease runs out (GYST-286). The claim's own
// +1 on attempts stays (accepted, no migration).
func (e *JobEngine) closedOrUnreadable(ctx context.Context, j *repository.Job, kind JobKind) {
	if e.integrationRevoked(ctx, kind) {
		e.endClosedIntegrations(ctx)
		return
	}
	_ = e.repo.ReleaseJob(ctx, j.ID, j.ClaimToken, e.now().Add(Tick))
}

// renewLoop keeps the lease until the work stops or the maximum run time ends
// (then the lease runs out 30 s later and recovery takes over, N11). A lost
// claim cancels the work.
func (e *JobEngine) renewLoop(runCtx context.Context, j *repository.Job, kind JobKind, stop <-chan struct{}, lost chan<- struct{}, cancel context.CancelFunc) {
	t := time.NewTicker(e.renew)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-runCtx.Done():
			return
		case <-t.C:
			// Gate check 3 of 4: a REVOKED integration loses its lease renewal and
			// its work is cancelled, so the job leaves 'running' within one lease
			// (30 s) and recovery turns a send in doubt into 'unknown'. A gate read
			// that fails is not a revoke: renewal goes on, so a brief read error
			// neither cancels the attempt nor counts a failure.
			if e.integrationRevoked(runCtx, kind) {
				cancel()
				return
			}
			ok, err := e.repo.RenewJob(context.WithoutCancel(runCtx), j.ID, j.ClaimToken, e.now(), e.lease)
			if err == nil && !ok {
				close(lost)
				cancel()
				return
			}
		}
	}
}

// runEffects sends the planned effects of j one by one.
func (e *JobEngine) runEffects(ctx, runCtx context.Context, j *repository.Job, kind JobKind, gate SendsGate) {
	if !gate.Open {
		// A claim slipped in before the gate closed: nothing is sent and the
		// job goes back to ready (it counts as one failure).
		e.failTry(ctx, j, "closed")
		return
	}
	adapter := e.adapter(kind.Adapter)
	for {
		if runCtx.Err() != nil {
			break // maximum run time or lost claim: the rest is for recovery
		}
		if !e.integrationOpen(ctx, kind) {
			// Switched off between effects: nothing more is committed as 'sending'.
			// The planned rest is held by the second transaction of the revoke.
			e.closedOrUnreadable(ctx, j, kind)
			return
		}
		eff, err := e.repo.BeginSend(ctx, j.ID, j.ClaimToken, e.now())
		if errors.Is(err, repository.ErrNoPlannedEffect) {
			break
		}
		if errors.Is(err, repository.ErrJobLost) {
			return
		}
		if err != nil {
			e.failTry(ctx, j, "store")
			return
		}
		e.point("after_sending")
		// The mark comes after the sending commit and before the call (N2).
		if err := e.mark.Raise(gate.ID, eff.Seq); err != nil {
			e.settle(ctx, j, eff, SendResult{State: repository.EffectUnknown, Code: "mark"})
			break
		}
		e.point("after_mark_file")
		permit := jobpermit.Mint(func() error {
			// Gate check 4 of 4: the last read before the provider call.
			if !e.integrationOpen(context.WithoutCancel(ctx), kind) {
				return jobpermit.ErrTooLate
			}
			ok, err := e.repo.PermitStillValid(context.WithoutCancel(ctx), j.ID, j.ClaimToken, e.now())
			if err != nil || !ok {
				return jobpermit.ErrTooLate
			}
			return nil
		})
		res := e.send(runCtx, adapter, permit, *eff)
		e.point("after_send")
		e.settle(ctx, j, eff, res)
		if res.Code == "not_connected" && eff.Attempt == 1 {
			// One new attempt, on the next claim after the backoff. The call
			// never reached the provider, so the same client key is safe.
			if err := e.repo.NewEffectAttempt(ctx, j.ID, j.ClaimToken, *eff); err == nil {
				e.failTry(ctx, j, "not_connected")
				return
			}
		}
		if res.State != repository.EffectSent {
			// Siblings of a send in doubt are cancelled by the end rule.
			break
		}
	}
	state, err := e.repo.FinishEffectJob(ctx, j.ID, j.ClaimToken, e.now())
	_ = state
	if err != nil && !errors.Is(err, repository.ErrJobLost) {
		e.failTry(ctx, j, "store")
	}
}

func (e *JobEngine) adapter(name string) JobAdapter {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.adapters[name]
}

// send calls the adapter; a panic or a missing adapter is 'unknown', never a
// guess that nothing was sent.
func (e *JobEngine) send(ctx context.Context, a JobAdapter, p *jobpermit.Permit, eff repository.Effect) (res SendResult) {
	defer func() {
		if r := recover(); r != nil {
			res = UnknownResult("panic")
		}
	}()
	if a == nil {
		return UnknownResult("adapter")
	}
	res = a.Send(ctx, p, eff)
	switch res.State {
	case repository.EffectSent, repository.EffectNotSent, repository.EffectUnknown:
	default:
		return UnknownResult("bad_result")
	}
	return res
}

// settle records the outcome. A refused permit is 'late'.
func (e *JobEngine) settle(ctx context.Context, j *repository.Job, eff *repository.Effect, res SendResult) {
	_, err := e.repo.SettleEffect(ctx, eff.ID, j.ClaimToken, res.State, res.Code, e.now())
	if err != nil {
		// The row stays 'sending'; recovery makes it unknown. Never retried.
		_ = err
	}
}

// adapterOpen is the gate check of reconciliation (GYST-201 K4). A query
// goes to the provider too, so an adapter that names its integration (an
// optional Integration() string) is asked only while that integration is on.
// An adapter that names none is not gated.
func (e *JobEngine) adapterOpen(ctx context.Context, a JobAdapter) bool {
	n, ok := a.(interface{ Integration() string })
	if !ok || n.Integration() == "" {
		return true
	}
	return e.integrationOpen(ctx, JobKind{Integration: n.Integration()})
}

// ---- reconciliation of unknown effects (c4) ----

// unknownCheckDue is the query schedule: at 1, 5 and 30 minutes after the
// send, then at each six-hour slot for 24 hours; after that the effect is
// only listed. checks is how many queries were already made.
func unknownCheckDue(checks int, age time.Duration) bool {
	schedule := []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 6 * time.Hour, 12 * time.Hour, 18 * time.Hour, 24 * time.Hour}
	return checks < len(schedule) && age >= schedule[checks]
}

// UnknownCheckDue reports whether any effect in doubt is due for a provider
// query now. The runner asks it on every tick so the 1, 5 and 30 minute checks
// happen on time and not only at the next six-hour slot (GYST-200 code review).
func (e *JobEngine) UnknownCheckDue(ctx context.Context) (bool, error) {
	rows, err := e.repo.UnknownEffects(ctx)
	if err != nil {
		return false, err
	}
	for _, eff := range rows {
		a := e.adapter(eff.Adapter)
		if a == nil {
			continue
		}
		// An adapter that cannot query must not make a recheck job every
		// minute for ever (GYST-200 security LOW): it is only listed.
		if q, ok := a.(interface{ CanQuery() bool }); ok && !q.CanQuery() {
			continue
		}
		if !e.adapterOpen(ctx, a) {
			continue // switched off: no recheck job is made for it either
		}
		if unknownCheckDue(eff.Checks, e.now().Sub(eff.SendingAt)) {
			return true, nil
		}
	}
	return false, nil
}

// ReconcileUnknown asks each adapter that can about each due effect in doubt.
// Found: sent. Absent: not_sent 'absent' (no new attempt, ever). A query
// error keeps it unknown and counts one check. Before an answer is written
// the mark is raised past the row's number, so a failed raise answers nothing
// (N2). It returns how many rows it answered.
func (e *JobEngine) ReconcileUnknown(ctx context.Context) (int, error) {
	rows, err := e.repo.UnknownEffects(ctx)
	if err != nil {
		return 0, err
	}
	gate := e.Gate()
	answered := 0
	for _, eff := range rows {
		age := e.now().Sub(eff.SendingAt)
		if !unknownCheckDue(eff.Checks, age) {
			continue
		}
		a := e.adapter(eff.Adapter)
		if a == nil {
			continue
		}
		if q, ok := a.(interface{ CanQuery() bool }); ok && !q.CanQuery() {
			continue // an adapter that cannot ask is only listed
		}
		if !e.adapterOpen(ctx, a) {
			// Switched off (or the gate can't be read): the provider is not asked,
			// and the check is not counted, so it is asked again once it is on.
			continue
		}
		// Take the check first: a second caller at the same moment (the
		// six-hour step and a recheck job) gets claimed == false and does not
		// ask the provider or count it again.
		claimed, err := e.repo.RecordEffectCheck(ctx, eff.ID, eff.Checks)
		if err != nil {
			return answered, err
		}
		if !claimed {
			continue
		}
		ans, qerr := a.Query(ctx, eff)
		if qerr != nil {
			continue
		}
		raise := func(seq int64) error {
			if !gate.Open {
				return ErrMarkMissing
			}
			return e.mark.Raise(gate.ID, seq)
		}
		if err := e.repo.AnswerUnknownEffect(ctx, eff.ID, ans == QueryFound, e.now(), raise); err != nil {
			continue // the row stays unknown and is asked again
		}
		answered++
	}
	return answered, nil
}
