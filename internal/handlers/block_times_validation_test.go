package handlers

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-254: the block create form refuses bad times with a 400 that names the
// field and never echoes the value. Times are synthetic.
func TestBlockFormRefusesBadTimes(t *testing.T) {
	h, database := dateTestHandler(t)
	pinClock(t, h, "2026-07-16T04:30:00Z")
	course := models.Course{Name: "C", Status: "active"}
	if err := h.Service.Repo.CreateCourse(&course); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/courses/%d/blocks", course.ID)
	bad := []struct{ start, end, want string }{
		{"25:99", "", "start_time"},
		{"24:00", "", "start_time"},
		{"9:00", "", "start_time"},
		{"nope", "", "start_time"},
		{"14:00\r\nX-INJECT:1", "", "start_time"},
		{"14:00 extra", "", "start_time"},
		{"14:00", "25:00", "end_time"},
		{"", "15:00", "end_time"},
		{"15:00", "14:00", "end_time"},
		{"14:00", "14:00", "end_time"},
		{"23:59", "", "start_time"},
	}
	for _, c := range bad {
		rec := postForm(t, h, path, url.Values{"title": {"B"}, "start_time": {c.start}, "end_time": {c.end}})
		if rec.Code != 400 {
			t.Errorf("%q/%q: status %d", c.start, c.end, rec.Code)
			continue
		}
		body := rec.Body.String()
		if !strings.Contains(body, c.want) {
			t.Errorf("%q/%q: body %q does not name %s", c.start, c.end, body, c.want)
		}
		for _, v := range []string{c.start, c.end} {
			if v != "" && strings.Contains(body, v) {
				t.Errorf("%q/%q: body echoes %q", c.start, c.end, v)
			}
		}
	}
	if n := countRows(t, database, "SELECT COUNT(*) FROM learning_blocks"); n != 0 {
		t.Fatalf("learning_blocks = %d, want 0", n)
	}
	for _, c := range [][2]string{{"14:00", "15:30"}, {"14:00", ""}, {"23:00", ""}, {"23:58", ""}, {"", ""}} {
		rec := postForm(t, h, path, url.Values{"title": {"B"}, "start_time": {c[0]}, "end_time": {c[1]}})
		if rec.Code != 303 {
			t.Errorf("%q/%q: status %d, want 303", c[0], c[1], rec.Code)
		}
	}
	if n := countRows(t, database, "SELECT COUNT(*) FROM learning_blocks"); n != 5 {
		t.Fatalf("learning_blocks = %d, want 5", n)
	}
}
