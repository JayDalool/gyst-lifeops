package assistant

import (
	"context"
	"time"

	"lifeops-tracker/internal/clock"
)

// pruneEvery is how often the loop looks. A variable so a test can shorten it.
var pruneEvery = 24 * time.Hour

// mailPruneEvery is how often replies built from mail headers are looked at: the
// daily look would let a 48 hour keep run to 72 hours (GYST-323).
var mailPruneEvery = time.Hour

// mailKeep is how long a reply built from mail headers is kept (Jay's Q485
// answer). The reply is never re-sent to the AI whatever its age.
const mailKeep = 48 * time.Hour

// maxClockSkew is how far the application clock may move against the process
// clock between two looks before the prune treats it as a jump.
const maxClockSkew = 2 * time.Hour

// Prune deletes questions, and their replies, older than 365 days (c7). It is the
// only thing here that deletes by age, and it touches assistant_turns alone.
//
// A clock that jumped forward would make every row look old and delete the whole
// chat, so a look whose app clock moved differently from the process clock since
// the last look (or any look at the first start with no mark to compare) only
// records the new mark; the next quiet look prunes. It returns how many questions
// were deleted.
func (s *Service) Prune() (int64, error) {
	if s == nil || s.Store == nil {
		return 0, ErrFailClosed
	}
	return s.pruneBy(&s.pruneMark, pruneAfter, s.Store.PruneAssistantTurns)
}

// PruneMail deletes the mail-built replies (and their questions) older than 48
// hours, behind a clock-jump guard of its own: a shared mark let this hourly look hide
// a forward jump from the daily 365-day prune.
func (s *Service) PruneMail() (int64, error) {
	if s == nil || s.Store == nil {
		return 0, ErrFailClosed
	}
	return s.pruneBy(&s.pruneMarkMail, mailKeep, s.Store.PruneMailAssistantTurns)
}

func (s *Service) pruneBy(mark *pruneMarkT, keep time.Duration, del func(time.Time) (int64, error)) (int64, error) {
	if s == nil || s.Store == nil || s.Now == nil {
		return 0, ErrFailClosed
	}
	// GYST-256 review: time.Now carries a monotonic reading, and Sub of two such
	// times ignores the wall clock, so both intervals below would be monotonic and
	// the skew always zero. Round(0) strips it from the app clock: that interval is
	// wall time. The process clock keeps its monotonic reading, which a wall-clock
	// jump cannot move, so it is the reference the wall interval is compared to.
	now, real := s.Now().Round(0), clock.System().Now()
	s.pruneMu.Lock()
	m := *mark
	mark.set, mark.wall, mark.real = true, now, real
	s.pruneMu.Unlock()
	if !m.set {
		return 0, nil
	}
	skew := now.Sub(m.wall) - real.Sub(m.real)
	if skew > maxClockSkew || skew < -maxClockSkew {
		return 0, nil
	}
	return del(now.Add(-keep))
}

// RunPrune looks once a day until ctx ends. The caller makes the first look
// (the mark) synchronously before starting it, so this goroutine never reads the
// service clock while a caller is still setting the service up (GYST-256, -race).
// Errors are not logged with content: there is none in this table's delete.
func (s *Service) RunPrune(ctx context.Context) {
	t := time.NewTicker(pruneEvery)
	defer t.Stop()
	mt := time.NewTicker(mailPruneEvery)
	defer mt.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Prune()
		case <-mt.C:
			s.PruneMail()
		}
	}
}
