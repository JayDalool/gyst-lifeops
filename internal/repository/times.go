package repository

import (
	"errors"

	"lifeops-tracker/internal/clock"
)

// ErrInvalidTime marks a learning-block start or end that breaks the block-time
// rule (GYST-254): exact HH:MM, an end only with a start, and an end after the
// start on the same day. Handlers check first; this is the last guard so no
// writer can store a bad time. The value is never echoed in the error.
var ErrInvalidTime = errors.New("block times must be valid HH:MM, end after start, same day")

func checkBlockTimes(start, end string) error {
	if _, err := clock.BlockEnd(start, end); err != nil {
		return ErrInvalidTime
	}
	return nil
}
