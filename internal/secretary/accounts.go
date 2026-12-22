package secretary

import (
	"context"
	"encoding/json"
	"regexp"
)

// get_connected_accounts (GYST-270): which accounts are connected, as a label and
// one state word each. It reads stored rows only (no sign-in, no token, no
// refresh, no provider call, no write) and never returns an address, an
// account_ref, an id, an error code or a time. This package names none of the
// connector types; handlers adapt the connector to AccountLister.

// The three services, in the order they are listed, and the state words.
var accountServices = []string{"google_calendar", "google_mail", "zoho_mail"}

const (
	AccountConnected    = "connected"
	AccountReconnect    = "reconnect"
	AccountUnreachable  = "unreachable"
	AccountNotConnected = "not_connected"
	AccountOff          = "off"
)

var accountStates = map[string]bool{AccountConnected: true, AccountReconnect: true, AccountUnreachable: true, AccountNotConnected: true, AccountOff: true}

// accountLabel is what a label may look like; anything else is dropped, so a
// future change that put an address in a label could not reach the model.
var accountLabel = regexp.MustCompile(`^[a-z]{2,12}$`)

// ConnectedAccount is one account's label and state word.
type ConnectedAccount struct{ Label, State string }

// AccountLister gives the accounts of a service (one of the three names). It
// must return the state "off" for every account of a service that is switched off.
type AccountLister interface {
	Accounts(ctx context.Context, service string) ([]ConnectedAccount, error)
}

func accountsBuilder(c *Catalogue) []ToolSpec {
	return []ToolSpec{{
		Name:        "get_connected_accounts",
		Description: "Which mail and calendar accounts are connected: for each service (google_calendar, google_mail, zoho_mail) its accounts as a label and one state word (connected, reconnect, unreachable, not_connected or off). Takes no input. Never an address, ID or time.",
		Run:         c.connectedAccounts,
	}}
}

func (c *Catalogue) connectedAccounts(ctx context.Context, input json.RawMessage) (any, error) {
	if err := decode(input, &struct{}{}); err != nil {
		return nil, err
	}
	type account struct {
		Label string `json:"label"`
		State string `json:"state"`
	}
	type entry struct {
		Service  string    `json:"service"`
		Accounts []account `json:"accounts"`
	}
	out := make([]entry, 0, len(accountServices))
	available := c.deps.Accounts != nil
	for _, svc := range accountServices {
		e := entry{Service: svc, Accounts: []account{}}
		if c.deps.Accounts != nil {
			rows, err := c.deps.Accounts.Accounts(ctx, svc)
			if err != nil {
				available = false
			}
			for _, r := range rows {
				if accountLabel.MatchString(r.Label) && accountStates[r.State] {
					e.Accounts = append(e.Accounts, account{Label: r.Label, State: r.State})
				}
			}
		}
		out = append(out, e)
	}
	return map[string]any{"services": out, "available": available}, nil
}
