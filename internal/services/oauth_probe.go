package services

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
)

// The identity probe and the connection test (GYST-291, ADR 0017 sections 3
// and 5). Both make one read-only call through the scoped transport with the
// provider's own profile operation, so the request is exactly the one the
// profile lists. The answer is parsed for one field, held in memory and never
// written, logged or put in an error: on Google the address, on Zoho the
// account id.

const probeBodyLimit = 64 << 10

// probeURL is the one request per grant, a literal of the profile's operation.
func probeURL(grant string) string {
	switch grant {
	case IntegrationGoogleCalendar:
		return "https://www.googleapis.com/calendar/v3/users/me/calendarList/primary?fields=id"
	case IntegrationGoogleMail:
		return "https://gmail.googleapis.com/gmail/v1/users/me/profile?fields=emailAddress"
	case IntegrationZohoMail:
		return "https://mail.zohocloud.ca/api/accounts"
	}
	return ""
}

// probeCall makes the grant's read through the scoped client and returns the
// HTTP status and the identity field of a 200 answer. It never returns the
// body or an error that holds a URL.
func (o *OAuthConnector) probeCall(p OAuthProvider, src TokenSource) (status int, identity string, err error) {
	client, err := NewScopedClient(o.Svc.Gate, p.Profile, src, o.Next)
	if err != nil {
		return 0, "", errTokenRequestFailed
	}
	client.Timeout = tokenCallTimeout
	// client.Get, not Do: the provider guard keeps services from building a
	// plain request, and the 15 s timeout bounds the call. A revoke still cancels
	// it, because the scoped transport tracks every request it carries.
	resp, err := client.Get(probeURL(p.Grant))
	if err != nil {
		return 0, "", errTokenRequestFailed // drops the *url.Error and its URL
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, probeBodyLimit))
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, "", nil
	}
	if rerr != nil {
		return resp.StatusCode, "", errTokenRequestFailed
	}
	id, ok := probeIdentity(p.Grant, body)
	if !ok {
		return resp.StatusCode, "", errTokenRequestFailed
	}
	return resp.StatusCode, id, nil
}

// probeIdentity picks the one field: calendarList "id" (the primary calendar's
// id is the address), Gmail "emailAddress", Zoho the first account's id.
func probeIdentity(grant string, body []byte) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	switch grant {
	case IntegrationGoogleCalendar, IntegrationGoogleMail:
		var v map[string]any
		if dec.Decode(&v) != nil {
			return "", false
		}
		field := "id"
		if grant == IntegrationGoogleMail {
			field = "emailAddress"
		}
		s, _ := v[field].(string)
		return s, strings.TrimSpace(s) != ""
	case IntegrationZohoMail:
		var v struct {
			Data []map[string]any `json:"data"`
		}
		if dec.Decode(&v) != nil || len(v.Data) == 0 {
			return "", false
		}
		switch id := v.Data[0]["accountId"].(type) {
		case string:
			return id, strings.TrimSpace(id) != ""
		case json.Number:
			return id.String(), true
		}
	}
	return "", false
}

// fixedAccess is a TokenSource for one access credential held as text: each
// call gets its own copy, because the transport wipes what it is given.
func fixedAccess(token string) TokenSource {
	return func(context.Context) (sealbox.Secret, error) { return sealbox.NewSecret([]byte(token)), nil }
}

// TestOutcome words (stored in last_test_outcome).
const (
	testOK        = "ok"
	testReconnect = "reconnect"
	testScope     = "scope_missing"
	testUnreach   = "unreachable"
)

// ErrTestTooSoon: at most one connection test per grant every 10 seconds.
var ErrTestTooSoon = userError("Wait a few seconds before testing again.")

// TestAccount makes one read-only call for an account and stores one fixed
// outcome with the time. It keeps no content.
func (o *OAuthConnector) TestAccount(ctx context.Context, grant, label string, actor repository.AuditEvent) (string, error) {
	p, ok := o.Providers[grant]
	if !ok || !p.HasLabel(label) {
		return "", &OAuthError{Code: "unknown_account"}
	}
	o.mu.Lock()
	if last, seen := o.lastTest[grant]; seen && o.Svc.Now().Sub(last) < 10*time.Second {
		o.mu.Unlock()
		return "", ErrTestTooSoon
	}
	o.lastTest[grant] = o.Svc.Now()
	o.mu.Unlock()
	acct, err := o.Svc.Repo.GetAccountByLabel(ctx, grant, label)
	if err != nil || acct == nil {
		return "", &OAuthError{Code: "unknown_account"}
	}
	outcome, code := testUnreach, "provider_unreachable"
	status, _, perr := o.probeCall(p, o.tokenSource(grant, acct.AccountRef))
	switch {
	case perr == nil && status == http.StatusOK:
		outcome, code = testOK, ""
		// A passing test proves account access only: it keeps the note that
		// Zoho did not list its permissions.
		if acct.LastErrorCode == ErrCodeScopeUnreported {
			code = ErrCodeScopeUnreported
		}
	case perr == nil && status == http.StatusUnauthorized:
		outcome, code = testReconnect, "unauthorized"
	}
	// No 403 or 429 means a missing scope (GYST-270, Google's errors page: its 403s
	// are rate limits, quotas and a calendar rule). A missing scope is known only
	// from the granted-scope list, at connect and on each refresh. Every other
	// answer stays the default above: provider_unreachable, tried again on the
	// next test or sync.
	// A refresh that was refused (ErrConnectAgain) is the same word as a 401. A
	// refresh whose granted-scope list lacked a scope (accessFor) keeps its own word.
	if perr != nil {
		if fresh := o.accountByRef(ctx, grant, acct.AccountRef); fresh != nil && (fresh.LastTestOutcome == testReconnect || fresh.LastTestOutcome == testScope) {
			outcome, code = fresh.LastTestOutcome, fresh.LastErrorCode
		}
	}
	if err := o.Svc.Repo.SetAccountStatus(context.WithoutCancel(ctx), grant, acct.AccountRef, outcome, code, clock.FormatInstant(o.Svc.Now())); err != nil {
		return "", ErrCredentialStore
	}
	o.audit(ctx, actor, AuditActionIntegrationTest, grant, outcome, label)
	return outcome, nil
}
