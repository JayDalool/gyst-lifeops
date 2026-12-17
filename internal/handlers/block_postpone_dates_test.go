package handlers

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-213: Later never guesses a new date for a block with a bad one.

func postponeWithDue(t *testing.T, due string) (*Handler, int64, int64, int) {
	t.Helper()
	h, database := dateTestHandler(t)
	course := models.Course{Name: "Fixture", Status: "active"}
	if err := h.Service.Repo.CreateCourse(&course); err != nil {
		t.Fatal(err)
	}
	block := models.LearningBlock{CourseID: course.ID, Title: "Module", BlockType: "module"}
	if err := h.Service.Repo.CreateLearningBlock(&block); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec("UPDATE learning_blocks SET due_date = ? WHERE id = ?", due, block.ID); err != nil {
		t.Fatal(err)
	}
	rec := postForm(t, h, fmt.Sprintf("/courses/%d/blocks/%d/postpone", course.ID, block.ID), url.Values{})
	return h, course.ID, block.ID, rec.Code
}

func assertStillPending(t *testing.T, h *Handler, courseID, blockID int64) {
	t.Helper()
	blocks, err := h.Service.Repo.ListLearningBlocks(courseID)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 || blocks[0].ID != blockID || blocks[0].Status != "pending" {
		t.Fatalf("blocks changed: %#v", blocks)
	}
}

func TestPostponeBadSavedDueDateIsRefused(t *testing.T) {
	h, database := dateTestHandler(t)
	course := models.Course{Name: "Fixture", Status: "active"}
	if err := h.Service.Repo.CreateCourse(&course); err != nil {
		t.Fatal(err)
	}
	block := models.LearningBlock{CourseID: course.ID, Title: "Module", BlockType: "module"}
	if err := h.Service.Repo.CreateLearningBlock(&block); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec("UPDATE learning_blocks SET due_date = '2026-02-30' WHERE id = ?", block.ID); err != nil {
		t.Fatal(err)
	}
	rec := postForm(t, h, fmt.Sprintf("/courses/%d/blocks/%d/postpone", course.ID, block.ID), url.Values{})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Delete the block and add it again with a date") {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	assertStillPending(t, h, course.ID, block.ID)
}

func TestPostponePastYearEndIsRefused(t *testing.T) {
	h, courseID, blockID, code := postponeWithDue(t, "9999-12-31")
	if code != http.StatusBadRequest {
		t.Fatalf("status %d; want 400", code)
	}
	assertStillPending(t, h, courseID, blockID)
}

func TestPostponeNormalBlockMovesToNextDay(t *testing.T) {
	h, courseID, _, code := postponeWithDue(t, "2026-06-30")
	if code != http.StatusSeeOther {
		t.Fatalf("status %d; want 303", code)
	}
	blocks, _ := h.Service.Repo.ListLearningBlocks(courseID)
	found := false
	for _, b := range blocks {
		if b.IsCatchup && b.DueDate == "2026-07-01" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no catch-up for 2026-07-01: %#v", blocks)
	}
}

func TestPostponeNonPendingBadDateStaysQuietNoOp(t *testing.T) {
	h, database := dateTestHandler(t)
	course := models.Course{Name: "Fixture", Status: "active"}
	_ = h.Service.Repo.CreateCourse(&course)
	block := models.LearningBlock{CourseID: course.ID, Title: "Module", BlockType: "module", Status: "completed"}
	_ = h.Service.Repo.CreateLearningBlock(&block)
	if _, err := database.Exec("UPDATE learning_blocks SET due_date = 'x' WHERE id = ?", block.ID); err != nil {
		t.Fatal(err)
	}
	rec := postForm(t, h, fmt.Sprintf("/courses/%d/blocks/%d/postpone", course.ID, block.ID), url.Values{})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d; want 303", rec.Code)
	}
}
