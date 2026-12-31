package repository

import (
	"errors"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-254: CreateLearningBlock refuses a bad time pair before any write.
// Times are synthetic.
func TestCreateLearningBlockRefusesBadTimes(t *testing.T) {
	r := testRepository(t)
	course := models.Course{Name: "Keep", Status: "active"}
	if err := r.CreateCourse(&course); err != nil {
		t.Fatal(err)
	}
	bad := [][2]string{
		{"25:99", "14:00"}, {"24:00", ""}, {"9:00", ""}, {" 14:00", ""}, {"nope", "nah"},
		{"14:00\r\nX-INJECT:1", ""}, {"14:00 extra", ""}, {"", "15:00"},
		{"15:00", "14:00"}, {"14:00", "14:00"}, {"23:59", ""},
	}
	for _, p := range bad {
		err := r.CreateLearningBlock(&models.LearningBlock{CourseID: course.ID, Title: "B", StartTime: p[0], EndTime: p[1]})
		if !errors.Is(err, ErrInvalidTime) {
			t.Errorf("%q/%q: err = %v", p[0], p[1], err)
		}
	}
	if n := rowCount(t, r, "learning_blocks"); n != 0 {
		t.Fatalf("learning_blocks = %d, want 0", n)
	}
	for _, p := range [][2]string{{"14:00", "15:30"}, {"14:00", ""}, {"23:58", ""}, {"", ""}} {
		if err := r.CreateLearningBlock(&models.LearningBlock{CourseID: course.ID, Title: "B", StartTime: p[0], EndTime: p[1]}); err != nil {
			t.Errorf("%q/%q refused: %v", p[0], p[1], err)
		}
	}
}
