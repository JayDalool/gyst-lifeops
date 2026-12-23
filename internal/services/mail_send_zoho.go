package services

import (
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/providers/zohosend"
	"lifeops-tracker/internal/repository"
)

// The Zoho Mail transport of the send engine (GYST-325, ADR 0017 section 8).
// It plugs into PR1's MailSender and MailGate and reuses the company mailbox's
// saved sign-in (integration zoho_mail, kind oauth_refresh, label company): no
// new credential, no environment name. The access value never leaves the scoped
// transport; this file only ever sees the client that carries it.
//
// A send is: find the company account, read Zoho's accounts list through the
// scoped send profile, check that the account id is the one connected as
// "company" (its HMAC against the stored external_ref), then one POST from that
// mailbox's own address. Everything before the POST is a definite refusal.

// ZohoMailSender is the MailSender and the MailGate for the company mailbox.
type ZohoMailSender struct{ conn *OAuthConnector }

// NewZohoMailSender builds the sender on the OAuth connector, which owns the
// refresh of the saved sign-in and the (test-only) Next transport.
func NewZohoMailSender(conn *OAuthConnector) *ZohoMailSender { return &ZohoMailSender{conn: conn} }

// ErrMailOneRecipient is a definite refusal (it wraps ErrMailRefused): this
// version sends to exactly one address.
var ErrMailOneRecipient = fmt.Errorf("%w: one recipient per send in this version", ErrMailRefused)

var errMailUnknown = errors.New("mail send outcome unknown")

// postWatch records whether a POST reached the network transport. Wrapped
// around the connector's transport, it tells "the scoped client refused the
// request before it left" (a gate revoked, a failed sign-in refresh) from "the
// request left and the answer was lost". Only the first may be called refused.
type postWatch struct {
	next   http.RoundTripper
	posted atomic.Bool
}

func (w *postWatch) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		w.posted.Store(true)
	}
	return transportOrDefault(w.next).RoundTrip(req)
}

// companyAccount is the company row that still has a live saved sign-in.
func (z *ZohoMailSender) companyAccount(ctx context.Context) (ref, externalRef, outcome, mode string, ok bool) {
	rows, err := z.conn.Svc.Repo.ListAccounts(ctx, IntegrationZohoMail)
	if err != nil {
		return "", "", "", "", false
	}
	for _, a := range rows {
		if a.Label != LabelCompany {
			continue
		}
		c, err := z.conn.Svc.Repo.GetActiveCredential(ctx, IntegrationZohoMail, CredentialKindOAuthRefresh, a.AccountRef)
		if err != nil || c == nil {
			return "", "", "", "", false
		}
		return a.AccountRef, a.ExternalRef, a.LastTestOutcome, a.WriteMode, true
	}
	return "", "", "", "", false
}

// Allowed is the MailGate: the grant is on, the company account has a live
// sign-in that is not asking to reconnect or missing its send permission, and
// Jay set "Ask every time" on it.
func (z *ZohoMailSender) Allowed(ctx context.Context) bool {
	if z.conn.Svc.Gate == nil || z.conn.Svc.Gate.Allowed(ctx, IntegrationZohoMail) != nil {
		return false
	}
	_, _, outcome, mode, ok := z.companyAccount(ctx)
	return ok && mode == "ask" && outcome != testReconnect && outcome != testScope
}

// Send implements MailSender.
func (z *ZohoMailSender) Send(ctx context.Context, m MailMessage) error {
	if len(m.To) != 1 || len(m.Cc) != 0 || len(m.Bcc) != 0 {
		return ErrMailOneRecipient // before any request: Zoho's separator for several is not documented
	}
	ref, stored, _, _, ok := z.companyAccount(ctx)
	if !ok || stored == "" {
		return ErrMailRefused
	}
	watch := &postWatch{next: z.conn.Next}
	client, err := NewScopedClient(z.conn.Svc.Gate, ZohoMailSendProfile(), z.conn.tokenSource(IntegrationZohoMail, ref), watch)
	if err != nil {
		return ErrMailRefused
	}
	zc := zohosend.New(client)
	acct, err := zc.Account(ctx)
	if err != nil {
		return ErrMailRefused
	}
	key, err := z.conn.Svc.Gate.Store.matchKey(IntegrationZohoMail, false)
	if err != nil {
		return ErrMailRefused
	}
	got := identityRef(key, IntegrationZohoMail, normalizeIdentity(IntegrationZohoMail, acct.ID))
	wipe(key)
	if !hmac.Equal([]byte(got), []byte(stored)) {
		return ErrMailRefused // the mailbox behind the sign-in is not the one connected as company
	}
	err = zc.Send(ctx, acct, zohosend.Message{To: m.To, Cc: m.Cc, Bcc: m.Bcc, Subject: m.Subject, Body: m.Body})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, zohosend.ErrRefused):
		return ErrMailRefused
	case !watch.posted.Load():
		return ErrMailRefused // refused inside the scoped client: the POST never left
	default:
		return errMailUnknown
	}
}

// ErrSendModeNoAccount: there is no connected company account to give the
// permission to.
var ErrSendModeNoAccount = errors.New("no company account")

// SetCompanySendMode sets the company mailbox's send permission to "off" or
// "ask" and writes one integration.permission.set audit row with fixed words
// (the label only; no address). "off" is allowed whatever the account's state,
// "ask" only while the company account is connected and not asking to reconnect.
// It reports whether the row changed.
func (s *Service) SetCompanySendMode(ctx context.Context, conn *OAuthConnector, mode string, actor repository.AuditEvent) (bool, error) {
	if conn == nil {
		return false, ErrSendModeNoAccount
	}
	unlock := conn.lockFor(IntegrationZohoMail) // not between the steps of a reconnect
	defer unlock()
	acct, err := s.Repo.GetAccountByLabel(ctx, IntegrationZohoMail, LabelCompany)
	if err != nil {
		return false, err
	}
	if acct == nil {
		return false, ErrSendModeNoAccount
	}
	if mode == "ask" {
		c, err := s.Repo.GetActiveCredential(ctx, IntegrationZohoMail, CredentialKindOAuthRefresh, acct.AccountRef)
		if err != nil || c == nil || acct.ExternalRef == "" || acct.LastTestOutcome == testReconnect {
			return false, ErrSendModeNoAccount
		}
	}
	changed, err := s.Repo.SetAccountWriteMode(ctx, IntegrationZohoMail, acct.AccountRef, mode, clock.FormatInstant(s.Now()))
	if err != nil || !changed {
		return false, err
	}
	actor.Action, actor.TargetRef, actor.Outcome = AuditActionIntegrationPermissionSet, "credential:"+IntegrationZohoMail, AuditOutcomeSuccess
	actor.Detail = "send_" + mode + " account=" + LabelCompany
	if err := s.RecordAudit(ctx, actor); err != nil {
		conn.log().Error("audit write failed", slog.String("action", actor.Action))
	}
	return true, nil
}
