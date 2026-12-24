//go:build devscripted

package handlers

import (
	"context"
	"sync"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// devScriptedMail is the synthetic mail source of the dev-only scripted build
// (GYST-323). The user check of the mail switch needs a connected mailbox, and
// the scripted build has no sign-in and must never get one. This stands in for
// the real ZohoMailSyncer: it is held in memory only, reads no database, mailbox
// or credential, and holds made-up addresses and subjects. It exists only in a
// binary built with -tags devscripted (a guard test pins that), so a normal
// build has neither this type nor UseDevScriptedMail.
//
// It keeps the real rules the check is about: Off reads nothing (StoredHeaders
// answers ErrMailOff before it touches a row) and Off drops the stored rows at
// once, as MailStore.SetMailSwitch does. On puts the made-up rows back, as the
// sync that On queues would. The switch starts On, as a first real connect does.
type devScriptedMail struct {
	now func() time.Time
	mu  sync.Mutex
	on  bool
	// rows is nil while Off.
	rows []repository.MailHeader
}

func newDevScriptedMail(now func() time.Time) *devScriptedMail {
	m := &devScriptedMail{now: now, on: true}
	m.rows = m.fixtureRows()
	return m
}

// fixtureRows are made up: example.com addresses, invented subjects, times
// relative to now so the Secretary shows them as recent.
func (m *devScriptedMail) fixtureRows() []repository.MailHeader {
	n := m.now()
	return []repository.MailHeader{
		{Sender: "pat@example.com", Subject: "Synthetic invoice 42", Received: n.Add(-time.Hour), Unread: true},
		{Sender: "lee@example.com", Subject: "Synthetic lunch plan", Received: n.Add(-3 * time.Hour), Unread: true},
		{Sender: "sam@example.com", Subject: "Synthetic meeting notes", Received: n.Add(-26 * time.Hour)},
	}
}

func (m *devScriptedMail) Connected(context.Context) bool { return true }

func (m *devScriptedMail) MailSwitch(context.Context) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.on
}

func (m *devScriptedMail) SetMailSwitch(_ context.Context, on bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.on = on
	if on {
		m.rows = m.fixtureRows()
	} else {
		m.rows = nil
	}
	return nil
}

func (m *devScriptedMail) Stored(context.Context) (repository.MailCount, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// The count is kept while Off, like the real table: two unread in the fixture.
	return repository.MailCount{Unread: 2, At: m.now().Add(-time.Minute)}, true, nil
}

func (m *devScriptedMail) StoredHeaders(_ context.Context, limit int, unreadOnly bool) ([]repository.MailHeader, time.Time, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.on {
		return nil, time.Time{}, false, services.ErrMailOff
	}
	var out []repository.MailHeader
	for _, r := range m.rows {
		if unreadOnly && !r.Unread {
			continue
		}
		if len(out) == limit {
			break
		}
		out = append(out, r)
	}
	return out, m.now().Add(-time.Minute), true, nil
}

// UseDevScriptedMail replaces the mail source with the synthetic one (GYST-323).
// The real mailbox is never read in a scripted build.
func (h *Handler) UseDevScriptedMail() {
	now := clock.System().Now
	if h.Service != nil {
		now = h.Service.Now
	}
	h.Mail = newDevScriptedMail(now)
}
