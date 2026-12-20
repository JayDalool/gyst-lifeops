package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"lifeops-tracker/internal/repository"
)

// The webhook inbox (GYST-200 J3, c3). AcceptWebhook has no route: a route is a
// later ticket, and it may only call AcceptWebhook for a source registered
// here (guard test TestWebhookCallersRegisterASource).

var (
	ErrWebhookUnknownSource = errors.New("webhook source is not registered")
	ErrWebhookBadEventID    = errors.New("webhook event id must be 1 to 128 printable characters")
	// ErrWebhookNoSignedTime: a source with no signed time is refused until its
	// ticket says how a restore is handled (plan: unchanged rule).
	ErrWebhookNoSignedTime = errors.New("webhook event has no signed time")
	ErrWebhookFuture       = errors.New("webhook event is dated in the future")
)

// WebhookSource is one registered provider. The job it makes is due at the
// event's signed time, never at receipt, so a replay after a restore cannot
// look new.
type WebhookSource struct {
	Name   string // [a-z0-9_], at most 32
	Kind   string // a registered job kind
	Lane   string
	Class  string
	Expiry time.Duration // effect jobs only
	// Effects plans the effect rows of an effect job; nil for other classes.
	Effects func(eventHash string) []repository.EffectSpec
}

// JobInbox accepts provider events once.
type JobInbox struct {
	repo    *repository.Repository
	now     func() time.Time
	mu      sync.Mutex
	sources map[string]WebhookSource
}

// NewJobInbox builds an inbox with no sources.
func NewJobInbox(repo *repository.Repository, now func() time.Time) *JobInbox {
	return &JobInbox{repo: repo, now: now, sources: map[string]WebhookSource{}}
}

// RegisterWebhookSource must be called before the source's first event.
func (in *JobInbox) RegisterWebhookSource(s WebhookSource) error {
	if !kindName.MatchString(s.Name) || len(s.Name) > 32 || containsDot(s.Name) {
		return fmt.Errorf("webhook source %q: bad name", s.Name)
	}
	if s.Kind == "" || s.Lane == "" {
		return fmt.Errorf("webhook source %q: kind and lane are required", s.Name)
	}
	if s.Class == repository.ClassEffect && (s.Expiry <= 0 || s.Effects == nil) {
		return fmt.Errorf("webhook source %q: an effect source needs an expiry and its effects", s.Name)
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	if _, dup := in.sources[s.Name]; dup {
		return fmt.Errorf("webhook source %q registered twice", s.Name)
	}
	in.sources[s.Name] = s
	return nil
}

func containsDot(s string) bool {
	for _, r := range s {
		if r == '.' {
			return true
		}
	}
	return false
}

// WebhookEventHash is the stored form of a provider event id: sha256 of the
// source and the id, hex. The id itself is never stored.
func WebhookEventHash(source, providerEventID string) string {
	sum := sha256.Sum256([]byte(source + "\x00" + providerEventID))
	return hex.EncodeToString(sum[:])
}

// AcceptWebhook stores the event and makes its job, once. accepted is false
// for a repeat of an event already stored (the first job id is returned).
func (in *JobInbox) AcceptWebhook(ctx context.Context, source, providerEventID string, eventAt time.Time, subjectID int64) (jobID int64, accepted bool, err error) {
	in.mu.Lock()
	src, ok := in.sources[source]
	in.mu.Unlock()
	if !ok {
		return 0, false, ErrWebhookUnknownSource
	}
	if n := len(providerEventID); n == 0 || n > 128 {
		return 0, false, ErrWebhookBadEventID
	}
	for _, r := range providerEventID {
		if r < 0x20 || r > 0x7e {
			return 0, false, ErrWebhookBadEventID
		}
	}
	if eventAt.IsZero() {
		return 0, false, ErrWebhookNoSignedTime
	}
	now := in.now()
	if eventAt.After(now) {
		return 0, false, ErrWebhookFuture
	}
	hash := WebhookEventHash(source, providerEventID)
	spec := repository.WebhookSpec{Source: source, EventHash: hash, EventAt: eventAt, Now: now, Job: repository.JobSpec{
		Kind: src.Kind, Lane: src.Lane, Class: src.Class, DedupeKey: "wh:" + source + ":" + hash,
		SubjectID: subjectID, Origin: "webhook", Due: eventAt, Now: now,
	}}
	if src.Class == repository.ClassEffect {
		// The expiry and effects follow the signed time as well, never now.
		spec.Job.Expires = eventAt.Add(src.Expiry)
		spec.Job.Effects = src.Effects(hash)
	}
	return in.repo.AcceptWebhookEvent(ctx, spec)
}
