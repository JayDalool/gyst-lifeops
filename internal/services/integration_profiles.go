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
)

// GatedIntegrations is the registry in the order Settings lists it.
var GatedIntegrations = []string{IntegrationHevy, IntegrationGitHub, IntegrationJira, IntegrationSlack, IntegrationAnthropic, IntegrationOpenAI}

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
