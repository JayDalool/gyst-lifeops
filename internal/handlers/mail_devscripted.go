//go:build devscripted

package handlers

import (
	"context"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// devScriptedMail is the synthetic mail source of the dev-only scripted build
// (GYST-323). The user check of the mail switch needs a connected mailbox, and
// the scripted build has no sign-in and must never get one. This stands in for
// the real ZohoMailSyncer, but its rows go through the REAL store path: the
// made-up headers are written by MailStore.ReplaceSnapshot, the same call the
// Zoho sync makes, into the run's own sync.db (mail_headers), with the same caps
// and the same four header-only columns. So the check can see the storage, the
// Off purge and the On restore. It reads no mailbox or credential and makes no
// network call; every value is made up (example.com, "Synthetic ..."). It exists
// only in a binary built with -tags devscripted (a guard test pins that), so a
// normal build has neither this type nor UseDevScriptedMail.
//
// It keeps the real rules the check is about: Off reads nothing (StoredHeaders
// answers ErrMailOff before it touches a row) and Off drops the stored rows at
// once, through MailStore.SetMailSwitch (the count stays). On puts the made-up
// rows back through ReplaceSnapshot, as the sync that On queues would. The
// switch starts On, as a first real connect does.
type devScriptedMail struct {
	now   func() time.Time
	store *repository.MailStore
}

// devScriptedRef is the made-up account the fixture rows belong to.
const devScriptedRef = "devscripted-account"

// newDevScriptedMail seeds the switch On (an explicit Off from an earlier run
// stays Off) and stores the fixture when the switch is On.
func newDevScriptedMail(ctx context.Context, store *repository.MailStore, now func() time.Time) (*devScriptedMail, error) {
	m := &devScriptedMail{now: now, store: store}
	if err := store.SeedMailSwitchOn(ctx, now()); err != nil {
		return nil, err
	}
	if err := m.storeFixture(ctx); err != nil {
		return nil, err
	}
	return m, nil
}

// storeFixture writes the count and the fixture headers in one ReplaceSnapshot; the
// store itself skips the headers when the switch is Off.
func (m *devScriptedMail) storeFixture(ctx context.Context) error {
	rows := m.fixtureRows()
	unread := 0
	for _, r := range rows {
		if r.Unread {
			unread++
		}
	}
	return m.store.ReplaceSnapshot(ctx, services.IntegrationZohoMail, devScriptedRef, unread, false, rows, m.now().Add(-time.Minute))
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

func (m *devScriptedMail) MailSwitch(ctx context.Context) bool {
	on, err := m.store.MailSwitchOn(ctx)
	return err == nil && on
}

func (m *devScriptedMail) SetMailSwitch(ctx context.Context, on bool) error {
	if err := m.store.SetMailSwitch(ctx, on, m.now()); err != nil {
		return err
	}
	if on {
		return m.storeFixture(ctx)
	}
	return nil
}

func (m *devScriptedMail) Stored(ctx context.Context) (repository.MailCount, bool, error) {
	return m.store.Count(ctx, services.IntegrationZohoMail, devScriptedRef)
}

func (m *devScriptedMail) StoredHeaders(ctx context.Context, limit int, unreadOnly bool) ([]repository.MailHeader, time.Time, bool, error) {
	if !m.MailSwitch(ctx) {
		return nil, time.Time{}, false, services.ErrMailOff
	}
	c, ok, err := m.store.Count(ctx, services.IntegrationZohoMail, devScriptedRef)
	if err != nil || !ok {
		return nil, time.Time{}, false, err
	}
	rows, err := m.store.ListHeaders(ctx, services.IntegrationZohoMail, devScriptedRef, limit, unreadOnly)
	return rows, c.At, err == nil, err
}

// UseDevScriptedMail replaces the mail source with the synthetic one, stored in
// the given sync.db store (GYST-323). The real mailbox is never read in a
// scripted build.
func (h *Handler) UseDevScriptedMail(ctx context.Context, store *repository.MailStore) error {
	now := clock.System().Now
	if h.Service != nil {
		now = h.Service.Now
	}
	m, err := newDevScriptedMail(ctx, store, now)
	if err != nil {
		return err
	}
	h.Mail = m
	return nil
}
