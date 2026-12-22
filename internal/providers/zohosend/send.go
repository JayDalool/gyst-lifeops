// Package zohosend is the one place GYST writes to the Zoho Mail API
// (GYST-325, ADR 0017 section 8): one read of the accounts list and one
// plain-text POST of a message. It holds no credential: the *http.Client it is
// given is the services scoped client, whose transport allows exactly those two
// requests, adds the authorization header itself and follows no redirects.
//
// Nothing from an exchange is kept or returned. Every error is one of two fixed
// values, so no response text, address or subject can reach a log or an audit row.
package zohosend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// Host is the Canadian data centre of ADR 0017 section 3. The scoped profile
// refuses any other host before a connection is made.
const Host = "mail.zohocloud.ca"

const answerLimit = 64 << 10

var (
	// ErrRefused: Zoho definitely did not send the message (or the request was
	// not made). Nothing left.
	ErrRefused = errors.New("zoho refused the message")
	// ErrOneRecipient: this version sends to exactly one address. Zoho's page does
	// not say how several are written, so none is ever sent; nothing was requested.
	ErrOneRecipient = fmt.Errorf("%w: one recipient per send in this version", ErrRefused)
	// ErrUnknown: the POST may have been made and the outcome is not known.
	// The caller must never send again on its own.
	ErrUnknown = errors.New("zoho send outcome unknown")
)

// Account is the company mailbox as Zoho's own accounts answer describes it.
// It lives in memory for one send only.
type Account struct {
	ID      string // digits only
	Address string
}

// Message is what is posted. There is no From: it is the Account's address.
type Message struct {
	To, Cc, Bcc []string
	Subject     string
	Body        string
}

// Client makes the two calls.
type Client struct{ http *http.Client }

// New wraps a scoped client.
func New(h *http.Client) *Client { return &Client{http: h} }

var (
	idPattern   = regexp.MustCompile(`^[0-9]{1,30}$`)
	addrPattern = regexp.MustCompile(`^[^\s,;<>"@]+@[^\s,;<>"@]+$`)
)

// Account reads the accounts list and returns the first account, which is the
// one the connect step identified (probeIdentity reads the same entry). Every
// failure is ErrRefused: nothing has been posted.
func (c *Client) Account(ctx context.Context) (Account, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+Host+"/api/accounts", nil)
	if err != nil {
		return Account{}, ErrRefused
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return Account{}, ErrRefused
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, answerLimit+1))
	if err != nil || len(body) > answerLimit || resp.StatusCode != http.StatusOK {
		return Account{}, ErrRefused
	}
	return parseAccount(body)
}

// parseAccount reads the account id the way the connect step does (a JSON
// string or a number, trimmed) and then requires digits only, because the id
// becomes a path segment.
func parseAccount(body []byte) (Account, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v struct {
		Data []struct {
			AccountID    any    `json:"accountId"`
			PrimaryEmail string `json:"primaryEmailAddress"`
			Emails       []struct {
				MailID    string `json:"mailId"`
				IsPrimary bool   `json:"isPrimary"`
			} `json:"emailAddress"`
		} `json:"data"`
	}
	if dec.Decode(&v) != nil || len(v.Data) == 0 {
		return Account{}, ErrRefused
	}
	first := v.Data[0]
	var id string
	switch t := first.AccountID.(type) {
	case string:
		id = strings.TrimSpace(t)
	case json.Number:
		id = t.String()
	}
	addr := strings.TrimSpace(first.PrimaryEmail)
	if addr == "" {
		for _, e := range first.Emails {
			if e.IsPrimary {
				addr = strings.TrimSpace(e.MailID)
			}
		}
	}
	if !idPattern.MatchString(id) || !addrPattern.MatchString(addr) {
		return Account{}, ErrRefused
	}
	return Account{ID: id, Address: addr}, nil
}

type sendBody struct {
	From    string `json:"fromAddress"`
	To      string `json:"toAddress"`
	Subject string `json:"subject"`
	Content string `json:"content"`
	Format  string `json:"mailFormat"`
}

// Send makes exactly one POST, to exactly one recipient, and never retries. A failure before the request
// is built is ErrRefused; 400, 401, 403, 404 and 429 are ErrRefused (Zoho said
// no); anything else that is not a readable 200 or 201 is ErrUnknown. The caller may
// downgrade ErrUnknown when it knows the request never left.
func (c *Client) Send(ctx context.Context, a Account, m Message) error {
	if len(m.To) != 1 || len(m.Cc) != 0 || len(m.Bcc) != 0 {
		return ErrOneRecipient
	}
	if !idPattern.MatchString(a.ID) || !addrPattern.MatchString(a.Address) {
		return ErrRefused
	}
	payload, err := json.Marshal(sendBody{
		From: a.Address, To: m.To[0],
		Subject: m.Subject, Content: m.Body, Format: "plaintext",
	})
	if err != nil {
		return ErrRefused
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+Host+"/api/accounts/"+a.ID+"/messages", bytes.NewReader(payload))
	if err != nil {
		return ErrRefused
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return ErrUnknown
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests:
		return ErrRefused
	}
	// Zoho's page lists 200 and 201 as success codes and does not say which this
	// endpoint returns, nor show a success body (GYST-325 live check).
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return ErrUnknown
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, answerLimit+1))
	if err != nil || len(body) > answerLimit {
		return ErrUnknown
	}
	var ans map[string]any
	if json.Unmarshal(body, &ans) != nil {
		return ErrUnknown
	}
	return nil
}
