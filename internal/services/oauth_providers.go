package services

import (
	"errors"
	"net/url"
	"sort"
	"strings"
)

// The provider registry (GYST-291, ADR 0017 section 2c). One entry per OAuth
// grant: its exact scopes, callback path, consent and token URLs, the labels
// an account may take and the profile of its connection test. The scopes are
// in code, never from the request, and Validate refuses a registry that holds
// a send or full-mail scope other than the one Zoho scope the ADR allows.

const (
	providerGoogle = "google"
	providerZoho   = "zoho"

	// LabelMain and LabelSecond name a Google account on a grant; LabelCompany
	// names the one company mailbox on Zoho. Labels are all that tickets, logs,
	// audit rows and the card ever carry about an account.
	LabelMain    = "main"
	LabelSecond  = "second"
	LabelCompany = "company"
)

// OAuthProvider is one grant's fixed OAuth facts.
type OAuthProvider struct {
	Grant        string
	Family       string // providerGoogle or providerZoho: the callback path segment
	CallbackPath string
	ScopeProfile string
	Scopes       []string
	// ScopeParam is the scope parameter of the consent URL. Google joins with
	// spaces; Zoho takes one comma-joined element (x/oauth2 joins with spaces,
	// so Zoho's scopes travel as one list item).
	ScopeParam []string
	Labels     []string
	AuthURL    string
	TokenURL   string
	// AccountsServer is what Zoho's callback must name; empty on Google.
	AccountsServer string
	PKCE           bool
	Profile        Profile
}

// Scope sets, verbatim from ADR 0017 "Scopes".
var (
	scopesGoogleCalendar = []string{
		"https://www.googleapis.com/auth/calendar.events",
		"https://www.googleapis.com/auth/calendar.calendarlist.readonly",
	}
	scopesGoogleMail = []string{"https://www.googleapis.com/auth/gmail.readonly"}
	scopesZohoMail   = []string{
		"ZohoMail.messages.CREATE", "ZohoMail.accounts.READ", "ZohoMail.messages.READ", "ZohoMail.folders.READ",
	}
)

// refusedScopes are send, compose, modify and full-mail scopes. A registry that
// holds one fails Validate, so start stops (c1). ZohoMail.messages.CREATE is
// the one exception, for zoho_mail only, and cites ADR 0017 section 2e.
var refusedScopes = []string{
	"gmail.send", "gmail.compose", "gmail.modify", "gmail.insert", "gmail.metadata", "mail.google.com",
	"ZohoMail.messages.ALL", "ZohoMail.messages.UPDATE", "ZohoMail.messages.DELETE", "ZohoMail.accounts.ALL",
}

var (
	// ErrOAuthProvider: the registry failed validation.
	ErrOAuthProvider = errors.New("oauth provider registry invalid")
	// ErrOAuthRegion: the Zoho region is not in the table.
	ErrOAuthRegion = errors.New("oauth zoho region unknown")
)

// zohoRegions is the data-centre table. ca is the only one the owner uses
// (ADR 0017 section 3); the mail API host of ZohoMailProfile is fixed to it.
var zohoRegions = map[string]struct{ accounts string }{
	"ca": {accounts: "https://accounts.zohocloud.ca"},
}

// NewOAuthRegistry builds and validates the three grants' providers.
func NewOAuthRegistry(zohoRegion string) (map[string]OAuthProvider, error) {
	if zohoRegion == "" {
		zohoRegion = "ca"
	}
	reg, ok := zohoRegions[zohoRegion]
	if !ok {
		return nil, ErrOAuthRegion
	}
	google := func(grant, scopeProfile string, scopes []string, p Profile) OAuthProvider {
		return OAuthProvider{
			Grant: grant, Family: providerGoogle, CallbackPath: "/integrations/google/callback",
			ScopeProfile: scopeProfile, Scopes: scopes, ScopeParam: scopes,
			// C1a lists "main" only; GYST-291 C1b adds LabelSecond with the picker.
			Labels:  []string{LabelMain},
			AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: "https://oauth2.googleapis.com/token",
			PKCE: true, Profile: p,
		}
	}
	out := map[string]OAuthProvider{
		IntegrationGoogleCalendar: google(IntegrationGoogleCalendar, "google_calendar.v1", scopesGoogleCalendar, GoogleCalendarProfile()),
		IntegrationGoogleMail:     google(IntegrationGoogleMail, "google_mail.v1", scopesGoogleMail, GoogleMailProfile()),
		IntegrationZohoMail: {
			Grant: IntegrationZohoMail, Family: providerZoho, CallbackPath: "/integrations/zoho/callback",
			ScopeProfile: "zoho_mail.v1", Scopes: scopesZohoMail, ScopeParam: []string{strings.Join(scopesZohoMail, ",")},
			Labels:  []string{LabelCompany},
			AuthURL: reg.accounts + "/oauth/v2/auth", TokenURL: reg.accounts + "/oauth/v2/token", AccountsServer: reg.accounts,
			// Zoho's documentation does not confirm PKCE for server-side clients,
			// so the state alone binds the flow (ADR 0017 section 2c).
			PKCE: false, Profile: ZohoMailProfile(),
		},
	}
	for _, p := range out {
		if err := p.Validate(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Validate is the start-time check of one entry.
func (p OAuthProvider) Validate() error {
	if len(p.Scopes) == 0 || len(p.Labels) == 0 || !isOAuthGrant(p.Grant) || p.Profile.Integration != p.Grant ||
		p.Profile.Validate() != nil || !scopeProfilePattern.MatchString(p.ScopeProfile) {
		return ErrOAuthProvider
	}
	for _, s := range p.Scopes {
		for _, bad := range refusedScopes {
			if strings.Contains(s, bad) {
				return ErrOAuthProvider
			}
		}
		// Zoho's one send scope belongs to zoho_mail alone (ADR 0017 section 2e).
		if s == "ZohoMail.messages.CREATE" && p.Grant != IntegrationZohoMail {
			return ErrOAuthProvider
		}
		if strings.ContainsAny(s, " ,") || s == "openid" || s == "email" || s == "profile" {
			return ErrOAuthProvider
		}
	}
	for _, raw := range []string{p.AuthURL, p.TokenURL} {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.Port() != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return ErrOAuthProvider
		}
	}
	if p.Family == providerZoho && p.AccountsServer == "" {
		return ErrOAuthProvider
	}
	if p.Family != providerZoho && p.AccountsServer != "" {
		return ErrOAuthProvider
	}
	return nil
}

// HasLabel reports whether the provider accepts the label.
func (p OAuthProvider) HasLabel(label string) bool {
	for _, l := range p.Labels {
		if l == label {
			return true
		}
	}
	return false
}

// scopeSet is the granted-scope comparison form: sorted, unique.
func scopeSet(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// ScopesMissing reports whether any scope the registry asks for is absent from
// the granted list. Extra scopes are not a problem here: a refresh answer lists
// what the grant holds, and only a registry scope that is gone stops the reads.
func (p OAuthProvider) ScopesMissing(granted []string) bool {
	have := map[string]bool{}
	for _, s := range granted {
		have[s] = true
	}
	for _, s := range p.Scopes {
		if !have[s] {
			return true
		}
	}
	return false
}

// ScopesEqual reports whether the granted scopes equal the registry's exactly.
func (p OAuthProvider) ScopesEqual(granted []string) bool {
	a, b := scopeSet(granted), scopeSet(p.Scopes)
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
