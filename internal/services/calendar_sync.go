package services

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"lifeops-tracker/internal/providers/google"
	"lifeops-tracker/internal/repository"
)

// The calendar sync of GYST-270 (ADR 0017 sections 3 and 5, ADR 0002): a job that
// reads the main account's PRIMARY Google calendar through GYST-306's scoped
// client and replaces its stored copy in data/sync.db. It never runs inside an
// assistant turn, holds no credential (the connector's token source hands one to
// each request) and logs and audits ids, counts and fixed words only.

// CalendarSyncKind is the job kind. It names its integration, so the engine does
// not claim it once Google Calendar is switched off (ADR 0017 :359-363).
const CalendarSyncKind = "calendar.sync"

// The window: 14 days back to 120 days ahead (C4), whole local days.
const (
	calendarDaysBack  = 14
	calendarDaysAhead = 120
	calendarTitleCap  = 1024
	calendarIDCap     = 1024
	// CalendarTick is how often the tick sweeps and enqueues a sync.
	CalendarTick = 15 * time.Minute
)

// ErrCalendarNotConnected: no main Google Calendar account with a saved
// credential, or the grant is off.
var ErrCalendarNotConnected = errors.New("calendar not connected")

// CalendarSyncer is the sync, the purge and the stored read. One sync or purge
// runs at a time.
type CalendarSyncer struct {
	Conn  *OAuthConnector
	Store *repository.CalendarStore
	// mu orders a sync against a purge: a purge waits for the sync in flight, so
	// a sync can never write rows for an account that was just removed.
	mu sync.Mutex
}

// NewCalendarSyncer builds the syncer.
func NewCalendarSyncer(conn *OAuthConnector, store *repository.CalendarStore) *CalendarSyncer {
	return &CalendarSyncer{Conn: conn, Store: store}
}

func (s *CalendarSyncer) log() *slog.Logger { return s.Conn.log() }

// mainAccount is the account the sync reads: label main of the grant. Nil when
// there is none or no saved credential.
func (s *CalendarSyncer) mainAccount(ctx context.Context) *repository.ConnectionAccount {
	o := s.Conn
	rows, err := o.Svc.Repo.ListAccounts(ctx, IntegrationGoogleCalendar)
	if err != nil {
		return nil
	}
	for i := range rows {
		if rows[i].Label != LabelMain {
			continue
		}
		c, err := o.Svc.Repo.GetActiveCredential(ctx, IntegrationGoogleCalendar, CredentialKindOAuthRefresh, rows[i].AccountRef)
		if err != nil || c == nil {
			return nil
		}
		return &rows[i]
	}
	return nil
}

// Connected is true when the grant is on and the main account has a saved
// credential: the condition for the brief to say connected:true.
func (s *CalendarSyncer) Connected(ctx context.Context) bool {
	return s.Conn.Svc.Gate.Allowed(ctx, IntegrationGoogleCalendar) == nil && s.mainAccount(ctx) != nil
}

// Stored returns the main account's stored events that overlap [from, to) and
// the time of the sync they came from, in one read. The account_ref is looked up
// now, so rows of any other ref (an old account, a restore) are never returned.
func (s *CalendarSyncer) Stored(ctx context.Context, from, to time.Time) ([]repository.CalendarRow, time.Time, error) {
	acct := s.mainAccount(ctx)
	if acct == nil || s.Conn.Svc.Gate.Allowed(ctx, IntegrationGoogleCalendar) != nil {
		return nil, time.Time{}, ErrCalendarNotConnected
	}
	return s.Store.Day(ctx, IntegrationGoogleCalendar, acct.AccountRef, from, to)
}

// window is the fetch window: whole local days from 14 days back to 120 ahead.
func calendarWindow(now time.Time, loc *time.Location) (from, to time.Time) {
	y, m, d := now.In(loc).Date()
	from = time.Date(y, m, d-calendarDaysBack, 0, 0, 0, 0, loc)
	to = time.Date(y, m, d+calendarDaysAhead+1, 0, 0, 0, 0, loc)
	return from, to
}

// capTitle keeps at most 1 KiB of valid UTF-8, cut at a character boundary. The
// text stays raw (not Cleaned) so the read side's Guard sees what Google sent.
func capTitle(s string) string {
	s = strings.ToValidUTF8(s, "")
	if len(s) <= calendarTitleCap {
		return s
	}
	cut := calendarTitleCap
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// calendarRows turns Google's events into stored rows. Cancelled events and
// events without usable times are skipped; an all-day date is local midnight to
// local midnight (end exclusive) in the pinned zone (C13); busy is "not
// transparent" and tentative counts as busy (C6, C7). Only events overlapping
// [from, to) are kept.
func calendarRows(events []google.Event, loc *time.Location, from, to time.Time) []repository.CalendarRow {
	out := make([]repository.CalendarRow, 0, len(events))
	for _, e := range events {
		if e.Status == "cancelled" || e.ID == "" || len(e.ID) > calendarIDCap {
			continue
		}
		var start, end time.Time
		allDay := false
		var err1, err2 error
		switch {
		case e.Start.DateTime != "" && e.End.DateTime != "":
			start, err1 = time.Parse(time.RFC3339, e.Start.DateTime)
			end, err2 = time.Parse(time.RFC3339, e.End.DateTime)
		case e.Start.Date != "" && e.End.Date != "":
			allDay = true
			start, err1 = time.ParseInLocation("2006-01-02", e.Start.Date, loc)
			end, err2 = time.ParseInLocation("2006-01-02", e.End.Date, loc)
		default:
			continue
		}
		if err1 != nil || err2 != nil || end.Before(start) {
			continue
		}
		start, end = start.UTC(), end.UTC()
		if !start.Before(to) || (!end.After(from) && !start.Equal(end)) {
			continue
		}
		out = append(out, repository.CalendarRow{ID: e.ID, Start: start, End: end, AllDay: allDay,
			Busy: e.Transparency != "transparent", Title: capTitle(e.Summary)})
	}
	return out
}

// Sync reads the primary calendar and replaces the stored window. A failure at
// the provider keeps the old rows and synced-at and sets provider_unreachable;
// the next 15-minute tick is the retry, so Sync returns nil for those (a job
// that failed would add its own retry on top). Nothing here returns or logs
// provider text.
func (s *CalendarSyncer) Sync(ctx context.Context) error {
	if !s.mu.TryLock() {
		return nil // one sync at a time
	}
	defer s.mu.Unlock()
	o := s.Conn
	if o.Svc.Gate.Allowed(ctx, IntegrationGoogleCalendar) != nil {
		return nil
	}
	acct := s.mainAccount(ctx)
	if acct == nil {
		return nil
	}
	client, err := NewScopedClient(o.Svc.Gate, GoogleCalendarProfile(), o.tokenSource(IntegrationGoogleCalendar, acct.AccountRef), o.Next)
	if err != nil {
		s.log().Warn("calendar sync failed", slog.String("code", "client"))
		return nil
	}
	loc := o.Svc.Location()
	now := o.Svc.Now()
	from, to := calendarWindow(now, loc)
	events, err := google.NewCalendar(client).Events(ctx, from, to)
	if err != nil {
		s.fail(ctx, acct, err)
		return nil
	}
	// The account may have been removed or replaced while the read ran.
	if cur := s.mainAccount(ctx); cur == nil || cur.AccountRef != acct.AccountRef {
		return nil
	}
	rows := calendarRows(events, loc, from, to)
	if err := s.Store.ReplaceWindow(ctx, IntegrationGoogleCalendar, acct.AccountRef, rows, now); err != nil {
		s.log().Warn("calendar sync failed", slog.String("code", "store"))
		return nil
	}
	// A good sync clears a stale status through the one place that writes it.
	if fresh := o.accountByRef(ctx, IntegrationGoogleCalendar, acct.AccountRef); fresh != nil &&
		(fresh.LastTestOutcome == testUnreach || fresh.LastTestOutcome == testScope) {
		o.setStatus(ctx, IntegrationGoogleCalendar, fresh, "ok", "", "ok")
	}
	s.log().Info("calendar sync done", slog.String("event", "calendar.sync"), slog.Int("events", len(rows)))
	return nil
}

// fail records why a read did not finish. Rows and synced-at stay as they were.
// The status words follow the Google errors page: no 403 means a missing scope
// (they are rate limits, quotas and a calendar rule), so every 403, 429 or 5xx is
// provider_unreachable and the next tick tries again.
func (s *CalendarSyncer) fail(ctx context.Context, acct *repository.ConnectionAccount, err error) {
	o := s.Conn
	code := "unreachable"
	switch {
	case ctx.Err() != nil:
		return
	case errors.Is(err, ErrConnectAgain), errors.Is(err, ErrIntegrationRevoked), errors.Is(err, ErrProviderUnreachable):
		// accessFor already wrote the status (reconnect, scope_missing or
		// unreachable), or the grant is off: nothing to write over it.
		s.log().Warn("calendar sync stopped", slog.String("code", "no_access"))
		return
	case errors.Is(err, google.ErrUnauthorized):
		// The cached short-lived credential was refused: drop it so the next tick
		// renews it.
		o.dropAccess(IntegrationGoogleCalendar, acct.AccountRef)
		code = "unauthorized"
	case errors.Is(err, google.ErrForbidden):
		code = "forbidden"
	case errors.Is(err, google.ErrRateLimited):
		code = "rate_limited"
	case errors.Is(err, google.ErrServer):
		code = "server"
	case errors.Is(err, google.ErrBadAnswer):
		code = "bad_answer"
	}
	s.log().Warn("calendar sync failed", slog.String("code", code))
	// A refused grant (reconnect) or a refresh-time scope_missing is the more
	// specific word: unreachable never overwrites it.
	if fresh := o.accountByRef(ctx, IntegrationGoogleCalendar, acct.AccountRef); fresh != nil &&
		fresh.LastTestOutcome != testReconnect && fresh.LastTestOutcome != testScope {
		o.setStatus(ctx, IntegrationGoogleCalendar, fresh, testUnreach, "provider_unreachable", "unreachable")
	}
}

// PurgeIntegration removes every stored row of an integration (a revoke). It
// waits for a sync in flight, so none can write after it.
func (s *CalendarSyncer) PurgeIntegration(ctx context.Context, integration string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Store.PurgeIntegration(ctx, integration)
}

// PurgeAccount removes the stored rows of one account_ref.
func (s *CalendarSyncer) PurgeAccount(ctx context.Context, integration, ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Store.PurgeAccount(ctx, integration, ref)
}

// Sweep finishes what a purge could not: it removes the rows of an integration
// whose gate is revoked and of every account_ref that has no account row (a
// Disconnect whose purge failed, a revoke while the job runner never started, a
// restored database). A read that fails deletes nothing.
func (s *CalendarSyncer) Sweep(ctx context.Context) error {
	keys, err := s.Store.Keys(ctx)
	if err != nil {
		return err
	}
	gate := s.Conn.Svc.Gate
	revoked := map[string]bool{}
	refs := map[string]map[string]bool{}
	var first error
	for _, k := range keys {
		r, seen := revoked[k.Integration]
		if !seen {
			var rerr error
			r, rerr = gate.Revoked(ctx, k.Integration)
			if errors.Is(rerr, ErrIntegrationUnknown) {
				r, rerr = true, nil // a name the gate does not know has no owner
			}
			if rerr != nil {
				continue
			}
			revoked[k.Integration] = r
			if r {
				if err := s.PurgeIntegration(ctx, k.Integration); err != nil && first == nil {
					first = err
				}
			}
		}
		if r {
			continue
		}
		have, ok := refs[k.Integration]
		if !ok {
			rows, lerr := s.Conn.Svc.Repo.ListAccounts(ctx, k.Integration)
			if lerr != nil {
				continue
			}
			have = map[string]bool{}
			for _, a := range rows {
				have[a.AccountRef] = true
			}
			refs[k.Integration] = have
		}
		if !have[k.AccountRef] {
			if err := s.PurgeAccount(ctx, k.Integration, k.AccountRef); err != nil && first == nil {
				first = err
			}
		}
	}
	return first
}

// OnAccount is the hook app wiring gives the connector (SetAccountHook): a
// Disconnect or a reconnect purges that account_ref's rows (ADR 0002 M13 "removed
// together"; on a reconnect the Google account behind the ref may be another one),
// and a connect or reconnect queues a sync so reading starts when the account
// connects. A purge that fails is finished by the sweep.
func (s *CalendarSyncer) OnAccount(ctx context.Context, grant, ref, event string) error {
	if grant != IntegrationGoogleCalendar {
		return nil
	}
	var err error
	if event != AccountConnect {
		err = s.PurgeAccount(ctx, grant, ref)
	}
	if event != AccountDisconnect {
		err = errors.Join(err, EnqueueCalendarSyncNow(ctx, s.Conn.Svc.Repo, s.Conn.Svc.Now()))
	}
	return err
}

// EnqueueCalendarSync makes the calendar.sync job for the current quarter hour;
// a second call in the same quarter changes nothing (the dedupe key).
func EnqueueCalendarSync(ctx context.Context, repo *repository.Repository, now time.Time) error {
	// Lower-case digits only: the jobs table's dedupe_key CHECK allows no capital letter.
	key := CalendarSyncKind + ":" + strconv.FormatInt(now.Unix()/int64(CalendarTick/time.Second), 10)
	_, _, err := repo.EnqueueJob(ctx, repository.JobSpec{Kind: CalendarSyncKind, Lane: repository.LaneNormal, Class: repository.ClassRead,
		DedupeKey: key, Origin: "schedule", Due: now, Now: now})
	return err
}

// EnqueueCalendarSyncNow makes one extra job right after a connect, so reading
// starts when the account connects and not at the next quarter hour.
func EnqueueCalendarSyncNow(ctx context.Context, repo *repository.Repository, now time.Time) error {
	_, _, err := repo.EnqueueJob(ctx, repository.JobSpec{Kind: CalendarSyncKind, Lane: repository.LaneNormal, Class: repository.ClassRead,
		DedupeKey: CalendarSyncKind + ":connect:" + strconv.FormatInt(now.UnixNano(), 10), Origin: "schedule", Due: now, Now: now})
	return err
}

// Tick is one pass of the 15-minute loop: sweep, then enqueue a sync when the
// calendar is connected. It runs whether or not the job runner started (the
// jobs just wait, then, as every read job does).
func (s *CalendarSyncer) Tick(ctx context.Context) {
	if err := s.Sweep(ctx); err != nil && ctx.Err() == nil {
		s.log().Warn("calendar sweep failed", slog.String("code", "sweep"))
	}
	if s.Connected(ctx) {
		if err := EnqueueCalendarSync(ctx, s.Conn.Svc.Repo, s.Conn.Svc.Now()); err != nil && ctx.Err() == nil {
			s.log().Warn("calendar sync not queued", slog.String("code", "enqueue"))
		}
	}
}

// RunTick runs Tick every 15 minutes until ctx ends.
func (s *CalendarSyncer) RunTick(ctx context.Context) {
	t := time.NewTicker(CalendarTick)
	defer t.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// RegisterCalendarKind registers calendar.sync on the engine.
func RegisterCalendarKind(e *JobEngine, s *CalendarSyncer) error {
	return e.Register(JobKind{Name: CalendarSyncKind, Lane: repository.LaneNormal, Class: repository.ClassRead,
		MaxRun: 2 * time.Minute, Integration: IntegrationGoogleCalendar,
		Run: func(ctx context.Context, _ *repository.Job) error { return s.Sync(ctx) }})
}
