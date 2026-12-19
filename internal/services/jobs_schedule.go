package services

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"lifeops-tracker/internal/repository"
)

// The six-hour reconciliation job (GYST-200 c6). Slots are 00:00, 06:00,
// 12:00 and 18:00 in the application's zone (clock.Location, pinned tzdb).
// The key is the civil date and hour, the due time is that wall time. A wall
// time that does not exist (Cairo's 00:00 on its spring day) runs at Go's
// normalised instant; one that happens twice (Havana) runs once, at the first.
// After downtime only the newest missed slot is made, once, and it records how
// many it stands in for.

// SlotKind is the job kind of the six-hour run.
const SlotKind = repository.SlotKind

var slotHours = []int{0, 6, 12, 18}

// Slot is one scheduled run.
type Slot struct {
	Key string // recon.six_hour:2026-03-07t06
	At  time.Time
}

// SlotsBetween lists the slots with from < At <= to, oldest first.
func SlotsBetween(loc *time.Location, from, to time.Time) []Slot {
	var out []Slot
	seen := map[string]bool{}
	start := from.In(loc).AddDate(0, 0, -1)
	end := to.In(loc).AddDate(0, 0, 1)
	for d := time.Date(start.Year(), start.Month(), start.Day(), 12, 0, 0, 0, loc); !d.After(end); d = d.AddDate(0, 0, 1) {
		for _, h := range slotHours {
			at := time.Date(d.Year(), d.Month(), d.Day(), h, 0, 0, 0, loc)
			key := fmt.Sprintf("%s:%04d-%02d-%02dt%02d", SlotKind, d.Year(), d.Month(), d.Day(), h)
			if seen[key] {
				continue
			}
			seen[key] = true
			if at.After(from) && !at.After(to) {
				out = append(out, Slot{Key: key, At: at})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// maxMissedSlots bounds the count of a very long downtime (about 7 years).
const maxMissedSlots = 10000

// EnsureSlot makes the newest due slot's job if it does not exist yet. It is
// cheap and safe to call every tick and at start. It returns the slot key and
// whether a job was made.
func EnsureSlot(ctx context.Context, repo *repository.Repository, loc *time.Location, now time.Time) (string, bool, error) {
	last, ok, err := repo.NewestJobOfKind(ctx, SlotKind)
	if err != nil {
		return "", false, err
	}
	from := now.Add(-24 * time.Hour) // the newest slot is always within a day
	if ok {
		from = last
		if from.Before(now.Add(-time.Duration(maxMissedSlots) * 6 * time.Hour)) {
			from = now.Add(-time.Duration(maxMissedSlots) * 6 * time.Hour)
		}
	}
	slots := SlotsBetween(loc, from, now)
	if len(slots) == 0 {
		return "", false, nil
	}
	newest := slots[len(slots)-1]
	missed := 0
	if ok {
		missed = len(slots) - 1
	}
	origin := "schedule"
	if missed > 0 || now.Sub(newest.At) > time.Minute {
		origin = "catch_up"
	}
	_, created, err := repo.EnqueueJob(ctx, repository.JobSpec{
		Kind: SlotKind, Lane: repository.LaneNormal, Class: repository.ClassInternal, DedupeKey: newest.Key,
		Origin: origin, Due: newest.At, Now: now, Missed: missed,
	})
	return newest.Key, created, err
}

// slotStepKinds are the steps the slot job enqueues each time (c6): the effect
// checks, the training sync and the stored-data freshness check. Each later
// ticket adds its own step here.
var slotStepKinds = []struct {
	Kind, Suffix, Class string
}{
	{ReconEffectsKind, "effects", repository.ClassRead},
	{ReconTrainingKind, "training", repository.ClassRead},
	{ReconFreshnessKind, "freshness", repository.ClassInternal},
}

// slotJob is the Tx of the six-hour kind: it enqueues the steps in the same
// transaction that ends the slot job, so each step exists exactly once even
// when the process dies between the slot job and its steps.
func slotJob(ctx context.Context, conn *sql.Conn, j *repository.Job) error {
	for _, s := range slotStepKinds {
		if _, _, err := repository.EnqueueJobTx(ctx, conn, repository.JobSpec{
			Kind: s.Kind, Lane: repository.LaneNormal, Class: s.Class, DedupeKey: j.DedupeKey + ":" + s.Suffix,
			Origin: "schedule", Due: j.DueAt, Now: j.DueAt,
		}); err != nil {
			return err
		}
	}
	return nil
}
