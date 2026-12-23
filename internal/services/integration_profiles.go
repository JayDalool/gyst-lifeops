package services

import "net/http"

// The integrations that have a gate today and the requests each may make
// (GYST-201 K2). A new outbound integration needs a line here, a profile with
// at least one operation, and a golden request test.
const (
	IntegrationHevy   = "hevy"
	IntegrationGitHub = "github"
	IntegrationJira   = "jira"
	IntegrationSlack  = "slack"
	// The AI providers share the names of the spend meter's routes.
	IntegrationAnthropic = "anthropic"
	IntegrationOpenAI    = "openai"

	// The OAuth grants of ADR 0017 (GYST-290). Each has its own gate, so
	// revoking mail never ends the calendar, and a <grant>_client gate for its
	// client secret (see CredentialKindOAuthClient).
	IntegrationGoogleCalendar = "google_calendar"
	IntegrationGoogleMail     = "google_mail"
	IntegrationZohoMail       = "zoho_mail"
)

// OAuthGrants lists the grant gates in the order Settings lists them.
var OAuthGrants = []string{IntegrationGoogleCalendar, IntegrationGoogleMail, IntegrationZohoMail}

// ClientGate is the gate that holds a grant's client secret.
func ClientGate(grant string) string { return grant + "_client" }

// GrantOfClientGate is the inverse of ClientGate; ok is false for any other name.
func GrantOfClientGate(name string) (string, bool) {
	for _, g := range OAuthGrants {
		if name == ClientGate(g) {
			return g, true
		}
	}
	return "", false
}

// ClientGates lists the three client gates.
func ClientGates() []string {
	out := make([]string, 0, len(OAuthGrants))
	for _, g := range OAuthGrants {
		out = append(out, ClientGate(g))
	}
	return out
}

// GatedIntegrations is the registry in the order Settings lists it: the older
// integrations, the three OAuth grants, then their client gates (which the
// Settings card does not list as rows of their own).
var GatedIntegrations = append(append([]string{IntegrationHevy, IntegrationGitHub, IntegrationJira, IntegrationSlack, IntegrationAnthropic, IntegrationOpenAI},
	OAuthGrants...), ClientGates()...)

// HevyProfile is the three reads the sync makes today and nothing else. The
// key travels in the api-key header, as the Hevy API wants.
func HevyProfile() Profile {
	h := HeaderPlace{Name: "api-key"}
	q := []string{"page", "pageSize"}
	return Profile{Integration: IntegrationHevy, Ops: []Operation{
		{Method: http.MethodGet, Host: "api.hevyapp.com", Path: "/v1/workouts", Query: q, Header: h},
		{Method: http.MethodGet, Host: "api.hevyapp.com", Path: "/v1/routines", Query: q, Header: h},
		{Method: http.MethodGet, Host: "api.hevyapp.com", Path: "/v1/exercise_templates", Query: q, Header: h},
	}}
}

// GoogleCalendarProfile holds the read-only connection test of ADR 0017
// section 5 and the one events read of GYST-270. calendar.events alone does not
// cover calendarList, which is why the registry also asks for
// calendar.calendarlist.readonly. The events path is a literal ("primary"), not
// a template, so no calendar id is ever sent. Writes are added by the tickets
// that need them, where they are reviewed; none is here.
func GoogleCalendarProfile() Profile {
	return Profile{Integration: IntegrationGoogleCalendar, Ops: []Operation{
		{Method: http.MethodGet, Host: "www.googleapis.com", Path: "/calendar/v3/users/me/calendarList/primary",
			Query: []string{"fields"}, Header: HeaderPlace{Name: "Authorization", Prefix: "Bearer "}},
		{Method: http.MethodGet, Host: "www.googleapis.com", Path: "/calendar/v3/calendars/primary/events",
			Query:  []string{"timeMin", "timeMax", "singleEvents", "orderBy", "maxResults", "pageToken", "fields"},
			Header: HeaderPlace{Name: "Authorization", Prefix: "Bearer "}},
	}}
}

// GoogleMailProfile is the Gmail profile read used as the connection test.
func GoogleMailProfile() Profile {
	return Profile{Integration: IntegrationGoogleMail, Ops: []Operation{
		{Method: http.MethodGet, Host: "gmail.googleapis.com", Path: "/gmail/v1/users/me/profile",
			Query: []string{"fields"}, Header: HeaderPlace{Name: "Authorization", Prefix: "Bearer "}},
	}}
}

// ZohoMailProfile is the Zoho accounts read used as the connection test, plus the
// two reads of GYST-308: the folder list and the message list. Reads only: no
// send, move, delete or mark-read, and not the content endpoint. The host is the
// Canadian data centre of ADR 0017 section 3; the region table moves it when
// another region is configured.
func ZohoMailProfile() Profile {
	h := HeaderPlace{Name: "Authorization", Prefix: "Zoho-oauthtoken "}
	return Profile{Integration: IntegrationZohoMail, Ops: []Operation{
		{Method: http.MethodGet, Host: "mail.zohocloud.ca", Path: "/api/accounts", Header: h},
		{Method: http.MethodGet, Host: "mail.zohocloud.ca", Path: "/api/accounts/{accountId}/folders", Header: h},
		{Method: http.MethodGet, Host: "mail.zohocloud.ca", Path: "/api/accounts/{accountId}/messages/view",
			Query: []string{"folderId", "start", "limit", "status"}, Header: h},
	}}
}

// ZohoMailSendProfile is the two requests the send engine makes (GYST-325): one
// read of the accounts list, to learn the company mailbox's own id and address,
// and one POST of a message to that account. It is a separate profile from
// ZohoMailProfile on purpose: that one, and the reader that builds on it, stay
// read-only. No query name is allowed, so nothing can ask for a schedule or a
// folder through the URL. Both operations use the host of ZohoMailProfile.
func ZohoMailSendProfile() Profile {
	h := HeaderPlace{Name: "Authorization", Prefix: "Zoho-oauthtoken "}
	return Profile{Integration: IntegrationZohoMail, Ops: []Operation{
		{Method: http.MethodGet, Host: "mail.zohocloud.ca", Path: "/api/accounts", Header: h},
		{Method: http.MethodPost, Host: "mail.zohocloud.ca", Path: "/api/accounts/{accountId}/messages", Header: h},
	}}
}
