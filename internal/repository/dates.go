package repository

import (
	"errors"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
)

// ErrInvalidDate marks a date column value that is not a real YYYY-MM-DD day
// (GYST-213). Handlers and importers check first; this is the last guard so no
// caller can store a padded, impossible or year-0000 date. The value is never
// echoed in the error.
var ErrInvalidDate = errors.New("date must be a real YYYY-MM-DD day")

// checkDates refuses any value that is not exactly empty or a canonical real
// date. It reads the exact value: padding is not trimmed away.
func checkDates(values ...string) error {
	for _, v := range values {
		if v == "" {
			continue
		}
		if _, err := clock.ParseLocalDate(v); err != nil {
			return ErrInvalidDate
		}
	}
	return nil
}

// checkRequiredDate is checkDates for a NOT NULL column: empty is refused too.
func checkRequiredDate(value string) error {
	if value == "" {
		return ErrInvalidDate
	}
	return checkDates(value)
}

// checkRoadmapPlanDates validates every date a roadmap import would write, so
// the import fails before its transaction begins and writes nothing.
func checkRoadmapPlanDates(plan models.RoadmapImportPlan) error {
	if err := checkDates(plan.ImportedDate, plan.Goal.Deadline); err != nil {
		return err
	}
	for _, p := range plan.Projects {
		if err := checkDates(p.Deadline); err != nil {
			return err
		}
		for _, m := range p.Milestones {
			if err := checkDates(m.DueDate); err != nil {
				return err
			}
		}
		for _, t := range p.Tasks {
			if err := checkDates(t.DueDate); err != nil {
				return err
			}
		}
	}
	return nil
}
