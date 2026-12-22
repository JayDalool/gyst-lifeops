package secretary_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/secretary/secretarytest"
)

type fakeAccounts map[string][]secretary.ConnectedAccount

func (f fakeAccounts) Accounts(_ context.Context, service string) ([]secretary.ConnectedAccount, error) {
	return f[service], nil
}

type failingAccounts struct{}

func (failingAccounts) Accounts(context.Context, string) ([]secretary.ConnectedAccount, error) {
	return nil, errors.New("planted address pat@example.com")
}

func accountsCatalogue(t *testing.T, e *secretarytest.Env, a secretary.AccountLister) *secretary.Catalogue {
	t.Helper()
	cat, err := secretary.New(secretary.Deps{Service: e.Svc, Health: secretarytest.FakeHealth{}, Accounts: a, Budget: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Wait)
	return cat
}

// Only service, label and the fixed state words come out: a label outside
// ^[a-z]{2,12}$, an unknown state and an unknown service are dropped, and nothing
// the lister carries beyond label and state exists in the answer.
func TestConnectedAccountsShowsLabelsOnly(t *testing.T) {
	e := secretarytest.New(t)
	cat := accountsCatalogue(t, e, fakeAccounts{
		"google_calendar": {{Label: "main", State: "connected"}},
		"google_mail":     {{Label: "main", State: "reconnect"}, {Label: "pat@example.com", State: "connected"}, {Label: "x", State: "connected"}, {Label: "second", State: "has a token"}},
		"zoho_mail":       {{Label: "company", State: "not_connected"}},
		"github":          {{Label: "main", State: "connected"}},
	})
	out, err := secretarytest.Run(t, cat, "get_connected_accounts", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Available bool `json:"available"`
		Services  []struct {
			Service  string `json:"service"`
			Accounts []struct{ Label, State string }
		}
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Available || len(got.Services) != 3 {
		t.Fatalf("%s", out)
	}
	want := map[string]string{"google_calendar": "main=connected", "google_mail": "main=reconnect", "zoho_mail": "company=not_connected"}
	for _, s := range got.Services {
		var parts []string
		for _, a := range s.Accounts {
			parts = append(parts, a.Label+"="+a.State)
		}
		if strings.Join(parts, ",") != want[s.Service] {
			t.Errorf("%s: %v", s.Service, parts)
		}
	}
	for _, bad := range []string{"pat@example.com", "github", "token", "ref", "client"} {
		if strings.Contains(out, bad) {
			t.Errorf("answer holds %q: %s", bad, out)
		}
	}
	// A service that is off says "off" (the adapter's word) and no time or id.
	cat = accountsCatalogue(t, e, fakeAccounts{"google_calendar": {{Label: "main", State: secretary.AccountOff}}})
	if out, _ := secretarytest.Run(t, cat, "get_connected_accounts", `{}`); !strings.Contains(out, `"state":"off"`) {
		t.Errorf("off service: %s", out)
	}
}

// No lister, or one that fails, lists every service with no accounts and says it
// is not available; the failure text never shows.
func TestConnectedAccountsWithoutAListerOrWithAFailingOne(t *testing.T) {
	e := secretarytest.New(t)
	for name, a := range map[string]secretary.AccountLister{"nil": nil, "failing": failingAccounts{}} {
		cat := accountsCatalogue(t, e, a)
		out, err := secretarytest.Run(t, cat, "get_connected_accounts", `{}`)
		if err != nil || !strings.Contains(out, `"available":false`) || strings.Contains(out, "pat@") {
			t.Errorf("%s: %v %s", name, err, out)
		}
		if strings.Count(out, `"accounts":[]`) != 3 {
			t.Errorf("%s: %s", name, out)
		}
	}
	// Bad input is refused with the fixed error.
	cat := accountsCatalogue(t, e, nil)
	if _, err := secretarytest.Run(t, cat, "get_connected_accounts", `{"x":`); err == nil {
		t.Error("bad input accepted")
	}
}

// The tool reads stored rows only: it takes no Sources (so no freshness check or
// sync can start for it) and never touches the Hevy copy.
func TestConnectedAccountsStartsNoSyncAndWritesNothing(t *testing.T) {
	e := secretarytest.New(t)
	before := secretarytest.DumpTables(t, e.DB)
	cat := accountsCatalogue(t, e, fakeAccounts{"google_calendar": {{Label: "main", State: "connected"}}})
	if _, err := secretarytest.Run(t, cat, "get_connected_accounts", `{}`); err != nil {
		t.Fatal(err)
	}
	cat.Wait()
	if changed := secretarytest.Changed(before, secretarytest.DumpTables(t, e.DB)); len(changed) != 0 {
		t.Errorf("the tool changed %v", changed)
	}
}
