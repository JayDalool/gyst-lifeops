package services

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
)

// OAuth connect (GYST-291, ADR 0017 sections 3 and 5). Start makes a state
// record and the consent URL; Callback finishes it. The rules, in the order the
// callback applies them:
//
//   state (single use, removed first) -> both gates -> Zoho data centre ->
//   code exchange -> scope check -> identity probe -> per-integration lock ->
//   duplicate check by HMAC -> account row -> sealed credential -> external_ref.
//
// The duplicate check (b) runs before any account row, account_ref, credential
// row or key file is created or changed, so a refused duplicate leaves every
// table and file as it was. The address (rule (d)) is held in memory from the
// probe to the HMAC and then dropped: it is never written, logged, audited or
// put in an error text.

// OAuthError is a refusal with a fixed code. Its text is the code, so nothing a
// provider sent can reach a log line, an audit row or a page through it.
type OAuthError struct{ Code string }

func (e *OAuthError) Error() string { return "oauth: " + e.Code }

// Codes (also the audit words and the page's fixed texts).
const (
	CodeOK            = "ok"
	CodeDenied        = "denied"
	CodeStateInvalid  = "state_invalid"
	CodeScopeMismatch = "scope_mismatch"
	// CodeScopeUnreported: the token answer left the scope field out and the
	// Zoho exception's conditions did not all hold. CodeTokenIncomplete: the
	// answer lacked the refresh or the access credential. Own codes, own page
	// texts; nothing from the provider's text goes into either.
	CodeScopeUnreported  = "scope_unreported"
	CodeTokenIncomplete  = "token_incomplete"
	CodeDuplicate        = "duplicate_account"
	CodeMatchUnavailable = "match_unavailable"
	CodeExchangeFailed   = "exchange_failed"
	CodeProbeFailed      = "probe_failed"
	CodeStoreFailed      = "store_failed"
	CodeNotConfigured    = "not_configured"
	CodeGateOff          = "gate_off"
	CodeBadAccount       = "unknown_account"
)

// OAuthConnector is the connect flow, the credential source and Disconnect.
type OAuthConnector struct {
	Svc       *Service
	Providers map[string]OAuthProvider
	BaseURL   string
	Logger    *slog.Logger
	// Next carries the token and probe calls: nil means http.DefaultTransport.
	// Tests put a fake provider here; nothing else sets it.
	Next   http.RoundTripper
	States *OAuthStates

	mu       sync.Mutex
	locks    map[string]*sync.Mutex
	lastTest map[string]time.Time
	cache    accessCache

	// afterRowInsert is a test seam run between the new account row and its
	// credential. Nil in production.
	afterRowInsert func()

	// onAccount is the one hook of GYST-270: app wiring sets it so an account's
	// stored provider copies (data/sync.db) go with the account. It is called with
	// the integration lock held, after the account row changed: "connect" (a new
	// row), "reconnect" (a label that already had a row, whose Google account may
	// be another one now) and "disconnect". Nil in tests that do not wire it.
	onAccount func(ctx context.Context, grant, ref, event string) error
}

// Account events passed to the hook.
const (
	AccountConnect    = "connect"
	AccountReconnect  = "reconnect"
	AccountDisconnect = "disconnect"
)

// SetAccountHook sets the hook. Call it before the server serves requests.
func (o *OAuthConnector) SetAccountHook(f func(ctx context.Context, grant, ref, event string) error) {
	o.onAccount = f
}

// accountEvent runs the hook. An error is a fixed log code: the connect or the
// disconnect itself has already succeeded, and the sweep finishes a purge that
// failed here.
func (o *OAuthConnector) accountEvent(ctx context.Context, grant, ref, event string) {
	if o.onAccount == nil {
		return
	}
	if err := o.onAccount(context.WithoutCancel(ctx), grant, ref, event); err != nil {
		o.log().Warn("account hook failed", slog.String("grant", grant), slog.String("event", event), slog.String("code", "account_hook_failed"))
	}
}

// NewOAuthConnector validates the registry and builds the connector.
func NewOAuthConnector(svc *Service, baseURL, zohoRegion string) (*OAuthConnector, error) {
	reg, err := NewOAuthRegistry(zohoRegion)
	if err != nil {
		return nil, err
	}
	return &OAuthConnector{Svc: svc, Providers: reg, BaseURL: baseURL, States: NewOAuthStates(svc.Now),
		locks: map[string]*sync.Mutex{}, lastTest: map[string]time.Time{}}, nil
}

// SessionBinding is what a state record keeps of the session that started it.
func SessionBinding(rawToken string) string { return hashSessionToken(rawToken) }

// lockFor is the one lock of an integration, covering every label: the steps
// from the probe to the final row update run under it, and Disconnect takes the
// same one, so two labels can never both pass the duplicate check at once and
// a Disconnect can never split a reconnect.
func (o *OAuthConnector) lockFor(grant string) func() {
	o.mu.Lock()
	l := o.locks[grant]
	if l == nil {
		l = &sync.Mutex{}
		o.locks[grant] = l
	}
	o.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (o *OAuthConnector) systemActor() repository.AuditEvent {
	return repository.AuditEvent{ActorType: AuditActorSystem, ActorRef: "system:oauth", Ingress: AuditIngressInternal}
}

// audit writes one row: detail is the fixed word and the label only.
func (o *OAuthConnector) audit(ctx context.Context, actor repository.AuditEvent, action, grant, word, label string) {
	actor.Action, actor.TargetRef = action, "credential:"+grant
	// "ok scope_unreported" is a success too (the Zoho exception); it was
	// audited as failed until the word got its own test.
	switch {
	case word == CodeOK || strings.HasPrefix(word, CodeOK+" "):
		actor.Outcome = AuditOutcomeSuccess
	case word == CodeDenied:
		actor.Outcome = AuditOutcomeDenied
	default:
		actor.Outcome = AuditOutcomeFailed
	}
	actor.Detail = word
	if label != "" {
		actor.Detail += " account=" + label
	}
	if err := o.Svc.RecordAudit(ctx, actor); err != nil {
		o.log().Error("audit write failed", slog.String("action", action))
	}
}

func mustParseURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		return &url.URL{}
	}
	return u
}

// RedirectURI is the base URL plus the registry's path: never from a request.
// RedirectURI joins the base and the path with exactly one slash: a base that
// still ends in "/" (config drops it, a test may not) must not give a double
// slash, which Google refuses as a redirect_uri.
func (o *OAuthConnector) RedirectURI(p OAuthProvider) string {
	return strings.TrimRight(o.BaseURL, "/") + p.CallbackPath
}

// StartInput is a connect request that already passed the handler's guards.
type StartInput struct {
	Grant, Label string
	SessionHash  string
	Actor        repository.AuditEvent
}

// Start makes the consent URL. Refused before any state record is made: an
// unknown grant, a label the grant does not accept, no base URL, a grant gate
// that is off, a client gate that is off or holds no secret.
func (o *OAuthConnector) Start(ctx context.Context, in StartInput) (string, error) {
	p, ok := o.Providers[in.Grant]
	if !ok || !p.HasLabel(in.Label) {
		return "", &OAuthError{Code: CodeBadAccount}
	}
	if o.BaseURL == "" {
		return "", &OAuthError{Code: CodeNotConfigured}
	}
	if o.Svc.Gate.Allowed(ctx, in.Grant) != nil || o.Svc.Gate.Allowed(ctx, ClientGate(in.Grant)) != nil {
		return "", &OAuthError{Code: CodeGateOff}
	}
	g, err := o.Svc.Repo.GetConnectionGrant(ctx, in.Grant)
	if err != nil || g == nil || g.ClientID == "" {
		return "", &OAuthError{Code: CodeNotConfigured}
	}
	if row, err := o.Svc.Repo.GetActiveCredential(ctx, ClientGate(in.Grant), CredentialKindOAuthClient, ""); err != nil || row == nil {
		return "", &OAuthError{Code: CodeNotConfigured}
	}
	rec := OAuthStateRecord{SessionHash: in.SessionHash, Grant: in.Grant, Label: in.Label, Family: p.Family, RedirectURI: o.RedirectURI(p)}
	opts := []oauth2.AuthCodeOption{oauth2.AccessTypeOffline, oauth2.SetAuthURLParam("prompt", "consent")}
	if p.PKCE {
		rec.Verifier = oauth2.GenerateVerifier()
		opts = append(opts, oauth2.S256ChallengeOption(rec.Verifier))
	}
	state, err := o.States.New(rec)
	if err != nil {
		return "", &OAuthError{Code: CodeStoreFailed}
	}
	cfg := &oauth2.Config{ClientID: g.ClientID, Endpoint: oauth2.Endpoint{AuthURL: p.AuthURL, TokenURL: p.TokenURL},
		RedirectURL: rec.RedirectURI, Scopes: p.ScopeParam}
	return cfg.AuthCodeURL(state, opts...), nil
}

// CallbackInput is what the callback request carries, already taken off the
// URL by the handler.
type CallbackInput struct {
	Family         string // the path segment: google or zoho
	State, Code    string
	ProviderError  string // the provider's error parameter, if any
	AccountsServer string // Zoho's accounts-server parameter
	SessionHash    string
	Actor          repository.AuditEvent
}

// CallbackResult names what connected.
type CallbackResult struct{ Grant, Label string }

// Callback finishes a connect. Every refusal is an *OAuthError with a fixed
// code, audited once.
func (o *OAuthConnector) Callback(ctx context.Context, in CallbackInput) (CallbackResult, error) {
	rec, ok := o.States.Take(in.State) // single use: gone before any other check
	if !ok || rec.SessionHash != in.SessionHash || rec.Family != in.Family {
		o.audit(ctx, in.Actor, AuditActionIntegrationConnect, grantOfFamily(in.Family, rec), CodeStateInvalid, "")
		return CallbackResult{}, &OAuthError{Code: CodeStateInvalid}
	}
	fail := func(code string) (CallbackResult, error) {
		word := code
		if code == CodeTokenIncomplete {
			// The audit sanitiser redacts any detail holding the word "token".
			word = "incomplete_answer"
		}
		o.audit(ctx, in.Actor, AuditActionIntegrationConnect, rec.Grant, word, rec.Label)
		return CallbackResult{}, &OAuthError{Code: code}
	}
	p, ok := o.Providers[rec.Grant]
	if !ok || !p.HasLabel(rec.Label) || rec.RedirectURI != o.RedirectURI(p) {
		return fail(CodeStateInvalid)
	}
	if in.ProviderError != "" {
		// Whatever the provider says besides access_denied, nothing is stored and
		// its text is not kept.
		return fail(CodeDenied)
	}
	if o.Svc.Gate.Allowed(ctx, rec.Grant) != nil || o.Svc.Gate.Allowed(ctx, ClientGate(rec.Grant)) != nil {
		return fail(CodeGateOff)
	}
	if p.AccountsServer != "" && in.AccountsServer != p.AccountsServer {
		return fail(CodeExchangeFailed)
	}
	if in.Code == "" {
		return fail(CodeExchangeFailed)
	}
	clientID, clientSecret, err := o.clientPair(ctx, rec.Grant)
	if err != nil {
		return fail(CodeNotConfigured)
	}
	defer clientSecret.Wipe()
	tok, err := o.exchange(ctx, p, clientID, clientSecret, in.Code, rec)
	if err != nil {
		code, _ := tokenErrorCode(err)
		o.logTokenFailure("exchange", rec.Grant, rec.Label, code)
		if answerLacksAccessToken(err) {
			return fail(CodeTokenIncomplete)
		}
		return fail(CodeExchangeFailed)
	}
	if tok.RefreshToken == "" || tok.AccessToken == "" {
		return fail(CodeTokenIncomplete)
	}
	// Zoho's token answer may leave the scope key out (GYST-291 deviation, CTO
	// ruling). A present key, even "", is checked as before; Google stays
	// strict. The exception also needs the probe below to return an accountId.
	unreported := false
	// Extra cannot tell a JSON null from an absent key, so "scope": null counts
	// as absent (TestNullScopeCountsAsAbsent pins it).
	if tok.Extra("scope") == nil {
		if !zohoMayOmitScope(p) {
			return fail(CodeScopeUnreported)
		}
		unreported = true
	} else if !p.ScopesEqual(grantedScopes(tok)) {
		return fail(CodeScopeMismatch)
	}
	refresh := sealbox.NewSecret([]byte(tok.RefreshToken))
	defer refresh.Wipe()

	unlock := o.lockFor(rec.Grant)
	defer unlock()
	status, identity, perr := o.probeCall(p, fixedAccess(tok.AccessToken))
	if perr != nil || status != http.StatusOK {
		if unreported {
			return fail(CodeScopeUnreported)
		}
		return fail(CodeProbeFailed)
	}
	if unreported && strings.TrimSpace(identity) == "" {
		return fail(CodeScopeUnreported)
	}
	if err := o.finishConnect(ctx, p, rec, identity, refresh, unreported); err != nil {
		var oe *OAuthError
		if errors.As(err, &oe) {
			return fail(oe.Code)
		}
		return fail(CodeStoreFailed)
	}
	word := CodeOK
	if unreported {
		word = CodeOK + " scope_unreported"
	}
	o.audit(ctx, in.Actor, AuditActionIntegrationConnect, rec.Grant, word, rec.Label)
	return CallbackResult{Grant: rec.Grant, Label: rec.Label}, nil
}

// answerLacksAccessToken: the oauth2 library refuses a 200 answer with no
// access_token before we see it, with a plain error (not a RetrieveError). Only
// that fixed library text is matched; the text itself is never shown or logged.
func answerLacksAccessToken(err error) bool {
	var re *oauth2.RetrieveError
	return !errors.As(err, &re) && strings.Contains(err.Error(), "missing access_token")
}

// zohoMayOmitScope: the scope key may be absent only for zoho_mail, and only
// when the consent URL carried the registry's exact four scopes (ScopeParam,
// not the request).
func zohoMayOmitScope(p OAuthProvider) bool {
	return p.Grant == IntegrationZohoMail && len(p.ScopeParam) == 1 &&
		p.ScopeParam[0] == strings.Join(scopesZohoMail, ",")
}

func grantOfFamily(family string, rec OAuthStateRecord) string {
	if rec.Grant != "" {
		return rec.Grant
	}
	if family == providerZoho {
		return IntegrationZohoMail
	}
	return IntegrationGoogleMail // the target names an integration; the family has no row, so one fixed name
}

// finishConnect runs with the integration's lock held: the duplicate check,
// then the writes, in the order that leaves no half state a reconnect can't
// repair.
func (o *OAuthConnector) finishConnect(ctx context.Context, p OAuthProvider, rec OAuthStateRecord, identity string, refresh sealbox.Secret, unreported bool) error {
	repo, store := o.Svc.Repo, o.Svc.Gate.Store
	rows, err := repo.ListAccounts(ctx, rec.Grant)
	if err != nil {
		return &OAuthError{Code: CodeStoreFailed}
	}
	holdsRef := false
	for _, r := range rows {
		if r.ExternalRef != "" {
			holdsRef = true
		}
	}
	// The match value may be made only while no row depends on the old one.
	key, err := store.matchKey(rec.Grant, !holdsRef)
	if err != nil {
		return &OAuthError{Code: CodeMatchUnavailable}
	}
	ext := identityRef(key, rec.Grant, normalizeIdentity(rec.Grant, identity))
	wipe(key)
	var own *repository.ConnectionAccount
	for i := range rows {
		if rows[i].Label == rec.Label {
			own = &rows[i]
			continue
		}
		if rows[i].ExternalRef == ext {
			return &OAuthError{Code: CodeDuplicate}
		}
	}
	at := clock.FormatInstant(o.Svc.Now())
	ref := ""
	if own != nil {
		ref = own.AccountRef // (a): a label with a row keeps its ref
	} else {
		if ref, err = NewAccountRef(); err != nil {
			return &OAuthError{Code: CodeStoreFailed}
		}
		if err := repo.InsertAccount(ctx, rec.Grant, ref, rec.Label, at); err != nil {
			return &OAuthError{Code: CodeStoreFailed}
		}
	}
	if o.afterRowInsert != nil {
		o.afterRowInsert()
	}
	// A failure from here on leaves the row without a live credential: it shows
	// "Not connected", and the next connect of the label reuses this ref.
	if err := store.Store(ctx, StoreInput{Integration: rec.Grant, Kind: CredentialKindOAuthRefresh, Account: ref,
		ScopeProfile: p.ScopeProfile, Secret: refresh}); err != nil {
		return &OAuthError{Code: CodeStoreFailed}
	}
	o.dropAccess(rec.Grant, ref)
	// One write: connected plus, for an unreported scope, the fixed note. A
	// passing connection test and a refresh keep the note (a working read proves
	// account access only); a failed test replaces it, and a new connect whose
	// answer lists the scope clears it.
	note := ""
	if unreported {
		note = ErrCodeScopeUnreported
	}
	if err := repo.SetAccountConnected(ctx, rec.Grant, ref, ext, note, at); err != nil {
		return &OAuthError{Code: CodeStoreFailed}
	}
	// GYST-270: a reconnect keeps the ref (rule a) but the Google account behind
	// it may be another one, so what was stored for that ref must not be shown.
	event := AccountConnect
	if own != nil {
		event = AccountReconnect
	}
	o.accountEvent(ctx, rec.Grant, ref, event)
	return nil
}

// Disconnect ends one account: its credential row and key file, then its
// account row. It takes the integration's lock, so it can't run between the
// steps of a reconnect. The grant's gate and the other account are not touched.
func (o *OAuthConnector) Disconnect(ctx context.Context, grant, label string, actor repository.AuditEvent) error {
	p, ok := o.Providers[grant]
	if !ok || !p.HasLabel(label) {
		return &OAuthError{Code: CodeBadAccount}
	}
	unlock := o.lockFor(grant)
	defer unlock()
	acct, err := o.Svc.Repo.GetAccountByLabel(ctx, grant, label)
	if err != nil {
		return &OAuthError{Code: CodeStoreFailed}
	}
	if acct == nil {
		return &OAuthError{Code: CodeBadAccount}
	}
	if err := o.Svc.Gate.Store.Remove(ctx, grant, CredentialKindOAuthRefresh, acct.AccountRef); err != nil {
		return &OAuthError{Code: CodeStoreFailed}
	}
	if err := o.Svc.Repo.DeleteAccount(ctx, grant, acct.AccountRef); err != nil {
		return &OAuthError{Code: CodeStoreFailed}
	}
	o.dropAccess(grant, acct.AccountRef)
	o.accountEvent(ctx, grant, acct.AccountRef, AccountDisconnect) // ADR 0002 M13: removed together
	actor.Action, actor.TargetRef, actor.Outcome = AuditActionCredentialRevoked, "credential:"+grant, AuditOutcomeSuccess
	actor.Detail = "account_removed account=" + label
	if err := o.Svc.RecordAudit(ctx, actor); err != nil {
		o.log().Error("audit write failed", slog.String("action", actor.Action))
	}
	return nil
}

// AccountState is what the card may show of an account: its label and one
// fixed word. Never an address, a ref or a time of a token.
type AccountState struct {
	Label string
	// State is "connected", "reconnect" (the provider refused the saved
	// credential), "unreachable" (the last call failed at the provider) or
	// "not_connected" (a row with no live credential).
	State string
	// ScopeUnreported: Zoho's token answer did not list the permissions.
	ScopeUnreported bool
	// WriteMode is the account's send permission, "off" or "ask" (GYST-325).
	WriteMode string
	// ScopeMissing: a permission is missing (the token answer or a read said so).
	// State is reconnect then, so the card and the Secretary say Connect again.
	ScopeMissing bool
}

// ErrCodeScopeUnreported is the fixed last_error_code of such an account.
const ErrCodeScopeUnreported = "scope_unreported"

// AccountStates lists the account rows of a grant.
func (o *OAuthConnector) AccountStates(ctx context.Context, grant string) []AccountState {
	rows, err := o.Svc.Repo.ListAccounts(ctx, grant)
	if err != nil {
		return nil
	}
	var out []AccountState
	for _, r := range rows {
		st := AccountState{Label: r.Label, State: "not_connected", WriteMode: r.WriteMode}
		if c, err := o.Svc.Repo.GetActiveCredential(ctx, grant, CredentialKindOAuthRefresh, r.AccountRef); err == nil && c != nil {
			switch {
			case r.LastTestOutcome == "reconnect":
				st.State = "reconnect"
			case r.LastTestOutcome == testScope:
				// GYST-308: scope_missing used to read as connected, so a mailbox
				// that Zoho refused looked fine and empty.
				st.State, st.ScopeMissing = "reconnect", true
			case r.LastErrorCode == "provider_unreachable":
				st.State = "unreachable"
			default:
				st.State = "connected"
			}
		}
		st.ScopeUnreported = st.State == "connected" && r.LastErrorCode == ErrCodeScopeUnreported
		out = append(out, st)
	}
	return out
}
