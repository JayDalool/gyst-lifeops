package services

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
)

// The token calls of the OAuth flow, through golang.org/x/oauth2 (GYST-291,
// ADR 0017 sections 3 and 4; the library was vetted for M11: core package only,
// never oauth2/google, jws or jwt).
//
// Every token call gets GYST's own http.Client in its context, never the
// library's default: it allows only the registry's token operation (POST, exact
// host and path, no query), follows no redirect, times out after 15 s and reads
// at most 1 MiB. A transport error is replaced by a fixed text, because a
// *url.Error prints its URL.
//
// Nothing here returns or logs err.Error() of a token call: the provider's
// error body can echo anything, an address included. The only thing logged is
// the RetrieveError's ErrorCode, and only when it is one of a fixed list.

const (
	tokenCallTimeout = 15 * time.Second
	tokenBodyLimit   = 1 << 20
	accessSkew       = time.Minute
)

var (
	errTokenRequestFailed = errors.New("token request failed")
	errTokenBodyTooLarge  = errors.New("token response too large")
	// ErrProviderUnreachable: a network or 5xx error at the provider.
	ErrProviderUnreachable = userError("The provider couldn't be reached. Try again later.")
)

// knownTokenErrors are the codes of RFC 6749 section 5.2. Anything else a
// provider sends is logged as "token_error": the code is attacker-influenced
// text, so only a fixed list may reach a log line.
var knownTokenErrors = map[string]bool{
	"invalid_request": true, "invalid_client": true, "invalid_grant": true,
	"unauthorized_client": true, "unsupported_grant_type": true, "invalid_scope": true,
	"access_denied": true,
}

// zohoThrottleCode is the exact error Zoho documents for too many token requests.
const zohoThrottleCode = "Access Denied"

// isZohoThrottle is true only for a RetrieveError whose code is exactly Zoho's
// throttle word (case and spacing included, so the RFC access_denied is not it).
func isZohoThrottle(err error) bool {
	var re *oauth2.RetrieveError
	return errors.As(err, &re) && re.ErrorCode == zohoThrottleCode
}

// tokenErrorCode maps an error from a token call to a fixed code and whether
// the provider answered with a 5xx or not at all.
func tokenErrorCode(err error) (code string, unreachable bool) {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		if re.Response != nil && re.Response.StatusCode >= 500 {
			return "token_error", true
		}
		if knownTokenErrors[re.ErrorCode] {
			return re.ErrorCode, false
		}
		return "token_error", false
	}
	return "token_error", true
}

// oauthTokenTransport allows the registry's one token operation.
type oauthTokenTransport struct {
	gate    *Integrations
	clientG string
	tokenU  string // exact URL without query
	host    string
	path    string
	next    http.RoundTripper
}

func (t *oauthTokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	u := req.URL
	ok := req.Method == http.MethodPost && u != nil && u.Scheme == "https" && u.Host == t.host && u.EscapedPath() == t.path &&
		u.RawQuery == "" && u.User == nil && u.Fragment == "" && u.Opaque == ""
	if !ok {
		closeBody(req)
		return nil, ErrScopeRefused
	}
	// A client gate that is off ends the call before it leaves.
	if err := t.gate.Allowed(req.Context(), t.clientG); err != nil {
		closeBody(req)
		return nil, err
	}
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	resp, err := next.RoundTrip(req)
	if err != nil {
		return nil, errTokenRequestFailed // drops the *url.Error and its URL
	}
	resp.Body = &limitedBody{rc: resp.Body}
	return resp, nil
}

type limitedBody struct {
	rc   io.ReadCloser
	read int64
}

// Read fails once more than tokenBodyLimit bytes have come: a provider answer
// is a few hundred bytes, so anything past 1 MiB is not one.
func (b *limitedBody) Read(p []byte) (int, error) {
	if room := tokenBodyLimit - b.read + 1; int64(len(p)) > room {
		p = p[:room]
	}
	n, err := b.rc.Read(p)
	b.read += int64(n)
	if b.read > tokenBodyLimit {
		return 0, errTokenBodyTooLarge
	}
	return n, err
}

func (b *limitedBody) Close() error { return b.rc.Close() }

func (o *OAuthConnector) tokenClient(p OAuthProvider) *http.Client {
	u := mustParseURL(p.TokenURL)
	return &http.Client{
		Timeout: tokenCallTimeout,
		Transport: &oauthTokenTransport{gate: o.Svc.Gate, clientG: ClientGate(p.Grant), host: u.Host, path: u.EscapedPath(),
			next: o.Next},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// oauthConfig builds the library's Config for a grant. The secret is revealed
// here and nowhere else in the flow.
func (o *OAuthConnector) oauthConfig(p OAuthProvider, clientID string, secret sealbox.Secret, redirect string) *oauth2.Config {
	return &oauth2.Config{
		ClientID: clientID, ClientSecret: string(secret.Reveal()),
		Endpoint:    oauth2.Endpoint{AuthURL: p.AuthURL, TokenURL: p.TokenURL, AuthStyle: oauth2.AuthStyleInParams},
		RedirectURL: redirect, Scopes: p.ScopeParam,
	}
}

func (o *OAuthConnector) tokenContext(ctx context.Context, p OAuthProvider) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, o.tokenClient(p))
}

// grantedScopes reads the token answer's scope, space or comma separated.
func grantedScopes(tok *oauth2.Token) []string {
	s, _ := tok.Extra("scope").(string)
	return strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == ',' })
}

// exchange trades the code for tokens. The error is the library's, which the
// caller must never print: it maps it with tokenErrorCode.
func (o *OAuthConnector) exchange(ctx context.Context, p OAuthProvider, clientID string, secret sealbox.Secret, code string, rec OAuthStateRecord) (*oauth2.Token, error) {
	cfg := o.oauthConfig(p, clientID, secret, rec.RedirectURI)
	var opts []oauth2.AuthCodeOption
	if rec.Verifier != "" {
		opts = append(opts, oauth2.VerifierOption(rec.Verifier))
	}
	return cfg.Exchange(o.tokenContext(ctx, p), code, opts...)
}

// accessEntry is a cached access credential, valid for exactly one credential
// row: its uid, generation and gate epoch.
type accessEntry struct {
	uid        string
	generation int64
	epoch      int64
	token      string
	expiry     time.Time
}

type accessCache struct {
	mu      sync.Mutex
	entries map[string]accessEntry
	flights map[string]*sync.Mutex
}

func cacheKey(grant, ref string) string { return grant + "/" + ref }

func (c *accessCache) get(key string) (accessEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	return e, ok
}

func (c *accessCache) put(key string, e accessEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]accessEntry{}
	}
	c.entries[key] = e
}

func (c *accessCache) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, key)
}

func (c *accessCache) flight(key string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.flights == nil {
		c.flights = map[string]*sync.Mutex{}
	}
	m := c.flights[key]
	if m == nil {
		m = &sync.Mutex{}
		c.flights[key] = m
	}
	return m
}

// dropAccess forgets the cached access credential of one account.
func (o *OAuthConnector) dropAccess(grant, ref string) { o.cache.drop(cacheKey(grant, ref)) }

var tokenCodePattern = regexp.MustCompile(`^[a-z_]{2,32}$`)

// accessFor is the credential source of an account. It reads the active row on
// every call: a revoked or replaced row drops the cached access credential and
// returns ErrConnectAgain, so a disconnected account's next request fails even
// though the grant's gate is still on (Track and Allowed work per integration).
func (o *OAuthConnector) accessFor(ctx context.Context, grant, ref string) (sealbox.Secret, error) {
	key := cacheKey(grant, ref)
	store := o.Svc.Gate.Store
	opened, err := store.Open(ctx, grant, CredentialKindOAuthRefresh, ref)
	if err != nil {
		o.cache.drop(key)
		return sealbox.Secret{}, ErrConnectAgain
	}
	defer opened.Secret.Wipe()
	valid := func(e accessEntry) bool {
		return e.uid == opened.Row.UID && e.generation == opened.Row.Generation && e.epoch == opened.Row.Epoch &&
			o.Svc.Now().Before(e.expiry.Add(-accessSkew))
	}
	if e, ok := o.cache.get(key); ok && valid(e) {
		return sealbox.NewSecret([]byte(e.token)), nil
	}
	f := o.cache.flight(key)
	f.Lock()
	defer f.Unlock()
	// One refresh in flight per credential: the caller that waited finds the
	// answer of the one that ran.
	if e, ok := o.cache.get(key); ok && valid(e) {
		return sealbox.NewSecret([]byte(e.token)), nil
	}
	acct := o.accountByRef(ctx, grant, ref)
	if acct != nil && acct.LastTestOutcome == "reconnect" {
		// invalid_grant is final until the owner connects again: no retry loop.
		o.cache.drop(key)
		return sealbox.Secret{}, ErrConnectAgain
	}
	p, ok := o.Providers[grant]
	if !ok {
		return sealbox.Secret{}, ErrConnectAgain
	}
	clientID, clientSecret, err := o.clientPair(ctx, grant)
	if err != nil {
		return sealbox.Secret{}, ErrConnectAgain
	}
	defer clientSecret.Wipe()
	cfg := o.oauthConfig(p, clientID, clientSecret, "")
	oldRefresh := string(opened.Secret.Reveal())
	tok, err := cfg.TokenSource(o.tokenContext(ctx, p), &oauth2.Token{RefreshToken: oldRefresh}).Token()
	if err != nil {
		code, unreachable := tokenErrorCode(err)
		// GYST-308: Zoho answers a token throttle (10 refreshes in 10 minutes) with
		// the one non-RFC error "Access Denied". It passes by itself, so it is
		// unreachable and the next tick retries; any other non-RFC answer, and the
		// same words from another provider, still mean Connect again.
		if grant == IntegrationZohoMail && isZohoThrottle(err) {
			unreachable = true
		}
		label := ""
		if acct != nil {
			label = acct.Label
		}
		o.cache.drop(key)
		o.logTokenFailure("refresh", grant, label, code)
		if unreachable {
			o.setStatus(ctx, grant, acct, "unreachable", "provider_unreachable", "unreachable")
			return sealbox.Secret{}, ErrProviderUnreachable
		}
		word := "reconnect"
		o.setStatus(ctx, grant, acct, "reconnect", code, word)
		return sealbox.Secret{}, ErrConnectAgain
	}
	gen := opened.Row.Generation
	if tok.RefreshToken != "" && tok.RefreshToken != oldRefresh {
		// A rotated saved credential is committed BEFORE the new access
		// credential is used (generation + 1, same key).
		if err := store.CommitRefresh(ctx, opened, sealbox.NewSecret([]byte(tok.RefreshToken))); err != nil {
			o.cache.drop(key)
			return sealbox.Secret{}, ErrConnectAgain
		}
		gen++
	}
	if tok.AccessToken == "" {
		o.cache.drop(key)
		return sealbox.Secret{}, ErrConnectAgain
	}
	// GYST-270: a refresh answer that lists the granted scopes is checked with the
	// parser the connect uses. A registry scope absent from the list means the
	// owner took a permission away: scope_missing, nothing cached, no call made.
	// An answer with no scope field says nothing (Google's connect is strict, so
	// absent here means "not reported", never "missing"): the check is skipped and
	// an existing scope_missing is left alone below. This runs after the rotated
	// saved credential is committed, so a rotation is never lost.
	scopeReported := tok.Extra("scope") != nil
	if scopeReported && p.ScopesMissing(grantedScopes(tok)) {
		o.cache.drop(key)
		o.setStatus(ctx, grant, acct, testScope, "scope_missing", "scope_missing")
		return sealbox.Secret{}, ErrConnectAgain
	}
	// The library stamps Expiry on the real clock; the cache runs on the
	// service's clock (the same in production, pinned in tests), so keep the
	// remaining lifetime, not the instant.
	exp := o.Svc.Now().Add(5 * time.Minute)
	if !tok.Expiry.IsZero() {
		exp = o.Svc.Now().Add(time.Until(tok.Expiry))
	}
	o.cache.put(key, accessEntry{uid: opened.Row.UID, generation: gen, epoch: opened.Row.Epoch, token: tok.AccessToken, expiry: exp})
	// An answer with no scope field must not clear a scope_missing that an earlier
	// answer (or the connect) found: it proves nothing about the scopes.
	stillMissing := acct != nil && acct.LastTestOutcome == testScope && !scopeReported
	if acct != nil && acct.LastErrorCode != "" && acct.LastErrorCode != ErrCodeScopeUnreported && !stillMissing {
		o.setStatus(ctx, grant, acct, "ok", "", "ok")
	}
	return sealbox.NewSecret([]byte(tok.AccessToken)), nil
}

// tokenSource is the TokenSource of an account for NewScopedClient.
func (o *OAuthConnector) tokenSource(grant, ref string) TokenSource {
	return func(ctx context.Context) (sealbox.Secret, error) { return o.accessFor(ctx, grant, ref) }
}

// clientPair reads the grant's client ID and opens its client secret.
func (o *OAuthConnector) clientPair(ctx context.Context, grant string) (string, sealbox.Secret, error) {
	g, err := o.Svc.Repo.GetConnectionGrant(ctx, grant)
	if err != nil || g == nil || g.ClientID == "" {
		return "", sealbox.Secret{}, ErrConnectAgain
	}
	opened, err := o.Svc.Gate.Store.Open(ctx, ClientGate(grant), CredentialKindOAuthClient, "")
	if err != nil {
		return "", sealbox.Secret{}, ErrConnectAgain
	}
	return g.ClientID, opened.Secret, nil
}

// logTokenFailure logs the fixed code and the label, nothing else. The code
// comes from tokenErrorCode, never from the error's text.
func (o *OAuthConnector) logTokenFailure(op, grant, label, code string) {
	if !tokenCodePattern.MatchString(code) {
		code = "token_error"
	}
	o.log().Warn("oauth token call failed", slog.String("op", op), slog.String("grant", grant),
		slog.String("account", label), slog.String("code", code))
}

func (o *OAuthConnector) log() *slog.Logger {
	if o.Logger != nil {
		return o.Logger
	}
	return slog.Default()
}

// setStatus records a refresh or test outcome on an account row and writes one
// integration.refresh row when the status changed. word is the audit word.
func (o *OAuthConnector) setStatus(ctx context.Context, grant string, acct *repository.ConnectionAccount, outcome, code, word string) {
	if acct == nil {
		return
	}
	changed := acct.LastTestOutcome != outcome || acct.LastErrorCode != code
	at := clock.FormatInstant(o.Svc.Now())
	if err := o.Svc.Repo.SetAccountStatus(context.WithoutCancel(ctx), grant, acct.AccountRef, outcome, code, at); err != nil {
		return
	}
	if changed {
		o.audit(context.WithoutCancel(ctx), o.systemActor(), AuditActionIntegrationRefresh, grant, word, acct.Label)
	}
}

func (o *OAuthConnector) accountByRef(ctx context.Context, grant, ref string) *repository.ConnectionAccount {
	rows, err := o.Svc.Repo.ListAccounts(ctx, grant)
	if err != nil {
		return nil
	}
	for i := range rows {
		if rows[i].AccountRef == ref {
			return &rows[i]
		}
	}
	return nil
}
