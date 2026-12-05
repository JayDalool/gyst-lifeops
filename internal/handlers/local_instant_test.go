package handlers

import (
	"strings"
	"testing"

	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

func TestStoredUTCInstantDisplaysInAppTimezone(t *testing.T) {
	db := migratedTestDB(t)
	h := New(services.New(repository.New(db)), "../../web/templates")
	const stored = "2026-07-16 01:00:00"
	pinClock(t, h, "2026-07-16T01:00:00Z")

	fixtures := []string{
		`INSERT INTO tasks (title, status, due_date, completed_at) VALUES ('Garden notes', 'completed', '2026-07-15', ?)`,
		`INSERT INTO tasks (title, archived_at) VALUES ('Archived notes', ?)`,
		`INSERT INTO roadmap_imports (source_markdown, imported_at) VALUES ('Synthetic plan', ?)`,
	}
	for _, query := range fixtures {
		if _, err := db.Exec(query, stored); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ path, want string }{
		{"/today", "done Jul 15, 8:00 PM"},
		{"/archive", ">Jul 15, 8:00 PM</span>"},
		{"/roadmap", "imported Jul 15, 8:00 PM"},
	} {
		body := getProjects(t, h, tc.path)
		if !strings.Contains(body, tc.want) {
			t.Errorf("%s did not render %q", tc.path, tc.want)
		}
		// The old UTC display (before this change) must be gone from the page.
		if strings.Contains(body, "Jul 16, 1:00 AM") {
			t.Errorf("%s still shows the stored UTC time (Jul 16, 1:00 AM)", tc.path)
		}
	}
}

func TestNiceDateTimePreservesOtherFormats(t *testing.T) {
	h := testHandler(t)
	for _, tc := range []struct{ value, want string }{
		{"", ""},
		{"2026-07-16", "2026-07-16"},
		{"2026-07-16T01:00:00Z", "2026-07-16T01:00:00Z"},
		{"2026-07-16 01:00:00.5", "Jul 16, 1:00 AM"},
		{"not a timestamp", "not a timestamp"},
	} {
		if got := h.niceDateTime(tc.value); got != tc.want {
			t.Errorf("niceDateTime(%q) = %q, want %q", tc.value, got, tc.want)
		}
	}
}
