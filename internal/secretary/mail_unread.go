package secretary

import (
	"context"
	"time"
)

// The mail slot of the brief (GYST-308). Q1 not yet answered by Jay; built to option A, the recommended default: the
// Secretary learns how many unread messages the company mailbox holds and when
// that was counted, and nothing else. No sender, subject, snippet or address
// reaches this package, so there is no mail text for a tool to wrap or for the
// model to read. A mail-text tool (list_mail) is not built and needs its own
// ruling (ADR 0009, ADR 0017 section 9) first.

// MailUnread is the stored count. Synced is false before the first sync.
type MailUnread struct {
	Count  int
	More   bool // the Inbox held more than Count, shown as "1000+"
	At     time.Time
	Synced bool
}

// MailSource is the stored count of the connected mailbox. An error means
// "unknown": the brief says unread: null, never 0.
type MailSource interface {
	Unread(ctx context.Context) (MailUnread, error)
}

// StoredMailSyncer is the mail slot of the freshness check. It has no Sync: a
// turn never starts a provider read, so the freshness lines are right
// (connected, as_of) and nothing is fetched during a turn (c11).
func StoredMailSyncer(src MailSource, connected func() bool) Syncer {
	return Syncer{
		Connected: connected,
		LastSync: func() (time.Time, error) {
			u, err := src.Unread(context.Background())
			if err != nil || !u.Synced {
				return time.Time{}, err
			}
			return u.At, nil
		},
	}
}

// briefUnread is the brief's unread value: a number, "1000+" when Zoho held more
// than were counted, or nil when the mail is not connected, was never synced or
// cannot be read. Nil is never shown as zero: an unknown mailbox is not an empty
// one.
func (c *Catalogue) briefUnread(connected bool) any {
	if !connected || c.deps.Mail == nil {
		return nil
	}
	u, err := c.deps.Mail.Unread(context.Background())
	if err != nil || !u.Synced {
		return nil
	}
	if u.More {
		return "1000+"
	}
	return u.Count
}
