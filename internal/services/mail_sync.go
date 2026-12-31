package services

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"lifeops-tracker/internal/providers/zoho"
	"lifeops-tracker/internal/repository"
)

// The Zoho Mail sync of GYST-308 (ADR 0017 sections 3 and 5, ADR 0002): a job that
// reads the company mailbox's Inbox through GYST-306's scoped client and stores
// the unread count in data/sync.db. Since GYST-323 (ADR 0017 section 9) it also
// stores the sender, subject, received time and read state of the latest 50 Inbox
// messages, but only while the Settings mail switch is On, and nothing else. The
// bytes of a list page pass through memory, but no body, snippet, recipient or
// message id is decoded, stored or logged. It never runs inside an assistant
// turn, holds no credential (the connector's
// token source hands one to each request) and logs and audits fixed words and
// counts only. The pattern is calendar_sync.go.

// MailSyncKind is the job kind. It names its integration, so the engine does not
// claim it once Zoho Mail is switched off (ADR 0017 :359-363).
const MailSyncKind = "zoho_mail.sync"

const (
	// MailTick is how often the tick enqueues a sync (M26: every 3 minutes).
	MailTick = 3 * time.Minute
	// mailMaxPages pages of zoho.PageSize unread messages are counted; a full last
	// page stores MailCountCap with "more" set, shown as "1000+".
	mailMaxPages = 5
	MailCountCap = mailMaxPages * zoho.PageSize
)

// ErrMailNotConnected: no company Zoho Mail account with a saved credential, the
// grant is off, or Zoho asked for a new sign-in or a missing permission.
var ErrMailNotConnected = errors.New("mail not connected")

// ZohoMailSyncer is the sync, the purge and the stored read. One sync or purge
// runs at a time.
type ZohoMailSyncer struct {
	Conn  *OAuthConnector
	Store *repository.MailStore
	// mu orders a sync against a purge: a purge waits for the sync in flight, so a
	// sync can never write a count for an account that was just removed.
	mu sync.Mutex
	// accountRef and accountID hold Zoho's account id in memory for one process, for
	// one account_ref. It is never stored: it is re-read after a restart.
	accountRef, accountID string
}

// NewZohoMailSyncer builds the syncer.
func NewZohoMailSyncer(conn *OAuthConnector, store *repository.MailStore) *ZohoMailSyncer {
	return &ZohoMailSyncer{Conn: conn, Store: store}
}

func (s *ZohoMailSyncer) log() *slog.Logger { return s.Conn.log() }

// account is the company account: label company, with a saved credential.
func (s *ZohoMailSyncer) account(ctx context.Context) *repository.ConnectionAccount {
	o := s.Conn
	rows, err := o.Svc.Repo.ListAccounts(ctx, IntegrationZohoMail)
	if err != nil {
		return nil
	}
	for i := range rows {
		if rows[i].Label != LabelCompany {
			continue
		}
		c, err := o.Svc.Repo.GetActiveCredential(ctx, IntegrationZohoMail, CredentialKindOAuthRefresh, rows[i].AccountRef)
		if err != nil || c == nil {
			return nil
		}
		return &rows[i]
	}
	return nil
}

// Connected is true when the grant is on, the company account has a saved
// credential and Zoho has not asked for a new sign-in or a permission the account
// lacks. The brief then says connected:true; otherwise it says false and shows no
// count, so a refused mailbox never reads as an empty one.
func (s *ZohoMailSyncer) Connected(ctx context.Context) bool {
	return s.connectedAccount(ctx) != nil
}

// connectedAccount is the company account when Connected would be true, else nil.
// Stored and StoredHeaders use it once and pass the ref on: two lookups around a
// Disconnect could see the account and then nothing (GYST-321).
func (s *ZohoMailSyncer) connectedAccount(ctx context.Context) *repository.ConnectionAccount {
	if s.Conn.Svc.Gate.Allowed(ctx, IntegrationZohoMail) != nil {
		return nil
	}
	a := s.account(ctx)
	if a == nil || a.LastTestOutcome == testReconnect || a.LastTestOutcome == testScope {
		return nil
	}
	return a
}

// Stored returns the company account's stored count; ok is false when it never
// synced. The account_ref is looked up now, so a row of any other ref (an old
// account, a restore) is never returned.
func (s *ZohoMailSyncer) Stored(ctx context.Context) (c repository.MailCount, ok bool, err error) {
	a := s.connectedAccount(ctx)
	if a == nil {
		return repository.MailCount{}, false, ErrMailNotConnected
	}
	return s.Store.Count(ctx, IntegrationZohoMail, a.AccountRef)
}

// Sync counts the Inbox's unread messages and replaces the stored count. A
// failure at the provider keeps the old count and synced-at and sets a status; the
// next 3-minute tick is the retry, so Sync returns nil for those (a job that
// failed would add its own retry on top). Nothing here returns or logs provider
// text.
func (s *ZohoMailSyncer) Sync(ctx context.Context) error {
	if !s.mu.TryLock() {
		return nil // one sync at a time
	}
	defer s.mu.Unlock()
	o := s.Conn
	if o.Svc.Gate.Allowed(ctx, IntegrationZohoMail) != nil {
		return nil
	}
	acct := s.account(ctx)
	if acct == nil {
		return nil
	}
	client, err := NewScopedClient(o.Svc.Gate, ZohoMailProfile(), o.tokenSource(IntegrationZohoMail, acct.AccountRef), o.Next)
	if err != nil {
		s.log().Warn("zoho mail sync failed", slog.String("code", "client"))
		return nil
	}
	// Fail closed: a switch that cannot be read is Off, so no header is asked for.
	headersOn, _ := s.Store.MailSwitchOn(ctx)
	unread, more, headers, err := s.read(ctx, zoho.NewMail(client), acct.AccountRef, headersOn)
	if err != nil {
		s.fail(ctx, acct, err)
		return nil
	}
	// The account may have been removed or replaced while the read ran.
	if cur := s.account(ctx); cur == nil || cur.AccountRef != acct.AccountRef {
		return nil
	}
	// Count and headers go in one transaction. The store reads the switch again
	// inside it, so an Off that landed during the read leaves no header behind.
	if err := s.Store.ReplaceSnapshot(ctx, IntegrationZohoMail, acct.AccountRef, unread, more, headers, o.Svc.Now()); err != nil {
		s.log().Warn("zoho mail sync failed", slog.String("code", "store"))
		return nil
	}
	// Reached only when the folder list and every message page answered 200, so
	// this is the one place a good sync clears an unreachable or scope_missing
	// status, through the one place that writes it.
	if fresh := o.accountByRef(ctx, IntegrationZohoMail, acct.AccountRef); fresh != nil &&
		(fresh.LastTestOutcome == testUnreach || fresh.LastTestOutcome == testScope) {
		o.setStatus(ctx, IntegrationZohoMail, fresh, "ok", "", "ok")
	}
	s.log().Info("zoho mail sync done", slog.String("event", "zoho_mail.sync"), slog.Int("unread", unread), slog.Bool("more", more))
	return nil
}

// read asks Zoho for the account, the folders and up to mailMaxPages pages of
// unread Inbox messages, and, only when withHeaders (the switch is On), one more
// page of the latest Inbox headers. The Sent folder must exist (a half-known
// mailbox is a bad answer) but is never listed. headers is nil when not asked for.
func (s *ZohoMailSyncer) read(ctx context.Context, m *zoho.Mail, ref string, withHeaders bool) (unread int, more bool, headers []repository.MailHeader, err error) {
	if s.accountRef != ref || s.accountID == "" {
		id, err := m.Account(ctx)
		if err != nil {
			return 0, false, nil, err
		}
		s.accountRef, s.accountID = ref, id
	}
	folders, err := m.Folders(ctx, s.accountID)
	if err != nil {
		return 0, false, nil, err
	}
	counted := false
	for page := 0; page < mailMaxPages && !counted; page++ {
		n, err := m.Count(ctx, s.accountID, folders.Inbox, "unread", page*zoho.PageSize+1, zoho.PageSize)
		if err != nil {
			return 0, false, nil, err
		}
		unread += n
		counted = n < zoho.PageSize
	}
	if !counted {
		// A full fifth page: there may be more, so say "1000+" and not a wrong number.
		unread, more = MailCountCap, true
	}
	if !withHeaders {
		return unread, more, nil, nil
	}
	rows, err := m.Headers(ctx, s.accountID, folders.Inbox, zoho.HeaderLimit)
	if err != nil {
		return 0, false, nil, err
	}
	headers = make([]repository.MailHeader, 0, len(rows))
	for _, r := range rows {
		headers = append(headers, repository.MailHeader{Sender: r.Sender, Subject: r.Subject, Received: r.Received, Unread: r.Unread})
	}
	return unread, more, headers, nil
}

// fail records why a read did not finish. The count and synced-at stay as they
// were. A refused permission is scope_missing (Connect again); a 401 only drops the
// cached access credential so the next tick renews it; everything else is
// provider_unreachable and the next tick tries again.
func (s *ZohoMailSyncer) fail(ctx context.Context, acct *repository.ConnectionAccount, err error) {
	o := s.Conn
	code := "unreachable"
	switch {
	case ctx.Err() != nil:
		return
	case errors.Is(err, ErrConnectAgain), errors.Is(err, ErrIntegrationRevoked), errors.Is(err, ErrProviderUnreachable):
		// accessFor already wrote the status (reconnect, scope_missing or
		// unreachable), or the grant is off: nothing to write over it.
		s.log().Warn("zoho mail sync stopped", slog.String("code", "no_access"))
		return
	case errors.Is(err, zoho.ErrUnauthorized):
		o.dropAccess(IntegrationZohoMail, acct.AccountRef)
		s.accountID = ""
		s.log().Warn("zoho mail sync failed", slog.String("code", "unauthorized"))
		return
	case errors.Is(err, zoho.ErrScopeRefused):
		s.log().Warn("zoho mail sync failed", slog.String("code", "scope_refused"))
		if fresh := o.accountByRef(ctx, IntegrationZohoMail, acct.AccountRef); fresh != nil && fresh.LastTestOutcome != testReconnect {
			o.setStatus(ctx, IntegrationZohoMail, fresh, testScope, "scope_missing", "scope_missing")
		}
		return
	case errors.Is(err, zoho.ErrRateLimited):
		code = "rate_limited"
	case errors.Is(err, zoho.ErrServer):
		code = "server"
	case errors.Is(err, zoho.ErrBadAnswer):
		code = "bad_answer"
	}
	s.log().Warn("zoho mail sync failed", slog.String("code", code))
	// A refused grant (reconnect) or scope_missing is the more specific word:
	// unreachable never overwrites it.
	if fresh := o.accountByRef(ctx, IntegrationZohoMail, acct.AccountRef); fresh != nil &&
		fresh.LastTestOutcome != testReconnect && fresh.LastTestOutcome != testScope {
		o.setStatus(ctx, IntegrationZohoMail, fresh, testUnreach, "provider_unreachable", "unreachable")
	}
}

// PurgeIntegration removes every stored row of an integration (a revoke). It waits
// for a sync in flight, so none can write after it.
func (s *ZohoMailSyncer) PurgeIntegration(ctx context.Context, integration string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accountRef, s.accountID = "", ""
	return s.Store.PurgeIntegration(ctx, integration)
}

// PurgeAccount removes the stored rows of one account_ref.
func (s *ZohoMailSyncer) PurgeAccount(ctx context.Context, integration, ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accountRef, s.accountID = "", ""
	return s.Store.PurgeAccount(ctx, integration, ref)
}

// Sweep finishes what a purge could not: it removes the rows of an integration
// whose gate is revoked and of every account_ref that has no account row. A read
// that fails deletes nothing.
func (s *ZohoMailSyncer) Sweep(ctx context.Context) error {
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

// MailSwitch is the Settings mail switch. Off when it was never written or cannot
// be read (GYST-323).
func (s *ZohoMailSyncer) MailSwitch(ctx context.Context) bool {
	on, err := s.Store.MailSwitchOn(ctx)
	return err == nil && on
}

// SetMailSwitch writes the switch. Off deletes every stored header at once; it
// does not wait for a sync in flight, because the store reads the switch inside
// the write that stores headers.
func (s *ZohoMailSyncer) SetMailSwitch(ctx context.Context, on bool) error {
	if err := s.Store.SetMailSwitch(ctx, on, s.Conn.Svc.Now()); err != nil {
		return err
	}
	if on {
		// The switch is already On and is the owner's choice, so a sync that could
		// not be queued must not fail the request or leave a failed audit row next
		// to an On switch (GYST-323 security review). The 3-minute tick is the retry.
		if err := EnqueueMailSyncNow(ctx, s.Conn.Svc.Repo, s.Conn.Svc.Now()); err != nil {
			s.log().Warn("zoho mail sync not queued", slog.String("code", "enqueue"))
		}
	}
	return nil
}

// ErrMailOff: the mail switch is Off, so nothing is read.
var ErrMailOff = errors.New("mail switch is off")

// StoredHeaders returns the company account's stored headers for the Secretary's
// list_mail. It is the ONE reader of the stored headers (a guard test pins its
// callers): it refuses unless the mail is connected and the switch is On, before
// any store read. at is when the copy was made; ok is false before the first sync.
func (s *ZohoMailSyncer) StoredHeaders(ctx context.Context, limit int, unreadOnly bool) (rows []repository.MailHeader, at time.Time, ok bool, err error) {
	a := s.connectedAccount(ctx)
	if a == nil {
		return nil, time.Time{}, false, ErrMailNotConnected
	}
	if !s.MailSwitch(ctx) {
		return nil, time.Time{}, false, ErrMailOff
	}
	return s.Store.ListHeaders(ctx, IntegrationZohoMail, a.AccountRef, limit, unreadOnly)
}

// OnAccount is the hook app wiring gives the connector (through the fan-out):
// a Disconnect or a reconnect purges that account_ref's count and headers (ADR
// 0002 M13 "removed together"), and a connect or reconnect queues a sync so
// reading starts when the account connects. A FIRST connect also writes the mail
// switch On when no switch row exists ("keep it on", GYST-323); a reconnect or a
// later connect never changes an existing row, so an explicit Off stays Off. A
// purge that fails is finished by the sweep.
func (s *ZohoMailSyncer) OnAccount(ctx context.Context, grant, ref, event string) error {
	if grant != IntegrationZohoMail {
		return nil
	}
	var err error
	if event != AccountConnect {
		err = s.PurgeAccount(ctx, grant, ref)
	}
	if event == AccountConnect {
		err = errors.Join(err, s.seedSwitch(ctx))
	}
	if event != AccountDisconnect {
		err = errors.Join(err, EnqueueMailSyncNow(ctx, s.Conn.Svc.Repo, s.Conn.Svc.Now()))
	}
	return err
}

// seedSwitch turns the switch On for a first connect and leaves an existing row
// alone, with one internal audit row only when it wrote something.
func (s *ZohoMailSyncer) seedSwitch(ctx context.Context) error {
	if _, has, err := s.Store.MailSwitchRow(ctx); err != nil || has {
		return err
	}
	if err := s.Store.SeedMailSwitchOn(ctx, s.Conn.Svc.Now()); err != nil {
		return err
	}
	return s.Conn.Svc.RecordAudit(ctx, repository.AuditEvent{
		ActorType: AuditActorSystem, ActorRef: "mail:first_connect", Ingress: AuditIngressInternal,
		Action: AuditActionSecretaryMailOn, TargetRef: "settings:secretary_mail", Outcome: AuditOutcomeSuccess,
	})
}

// EnqueueMailSync makes the zoho_mail.sync job for the current 3-minute slot; a
// second call in the same slot changes nothing (the dedupe key).
func EnqueueMailSync(ctx context.Context, repo *repository.Repository, now time.Time) error {
	key := MailSyncKind + ":" + strconv.FormatInt(now.Unix()/int64(MailTick/time.Second), 10)
	_, _, err := repo.EnqueueJob(ctx, repository.JobSpec{Kind: MailSyncKind, Lane: repository.LaneNormal, Class: repository.ClassRead,
		DedupeKey: key, Origin: "schedule", Due: now, Now: now})
	return err
}

// EnqueueMailSyncNow makes one extra job right after a connect, so reading starts
// when the account connects and not at the next slot.
func EnqueueMailSyncNow(ctx context.Context, repo *repository.Repository, now time.Time) error {
	_, _, err := repo.EnqueueJob(ctx, repository.JobSpec{Kind: MailSyncKind, Lane: repository.LaneNormal, Class: repository.ClassRead,
		DedupeKey: MailSyncKind + ":connect:" + strconv.FormatInt(now.UnixNano(), 10), Origin: "schedule", Due: now, Now: now})
	return err
}

// Tick is one pass of the 3-minute loop: sweep, then enqueue a sync when the
// mailbox is connected. It runs whether or not the job runner started.
func (s *ZohoMailSyncer) Tick(ctx context.Context) {
	if err := s.Sweep(ctx); err != nil && ctx.Err() == nil {
		s.log().Warn("zoho mail sweep failed", slog.String("code", "sweep"))
	}
	if s.Connected(ctx) {
		if err := EnqueueMailSync(ctx, s.Conn.Svc.Repo, s.Conn.Svc.Now()); err != nil && ctx.Err() == nil {
			s.log().Warn("zoho mail sync not queued", slog.String("code", "enqueue"))
		}
	}
}

// RunTick runs Tick every 3 minutes until ctx ends.
func (s *ZohoMailSyncer) RunTick(ctx context.Context) {
	t := time.NewTicker(MailTick)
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

// RegisterMailKind registers zoho_mail.sync on the engine.
func RegisterMailKind(e *JobEngine, s *ZohoMailSyncer) error {
	return e.Register(JobKind{Name: MailSyncKind, Lane: repository.LaneNormal, Class: repository.ClassRead,
		MaxRun: 2 * time.Minute, Integration: IntegrationZohoMail,
		Run: func(ctx context.Context, _ *repository.Job) error { return s.Sync(ctx) }})
}
