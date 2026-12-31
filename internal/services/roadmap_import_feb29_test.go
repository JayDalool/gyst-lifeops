package services

import (
	"testing"
	"time"
)

// GYST-213: the roadmap import, end to end. A Feb 29 with no year must never
// become March 1. In a non-leap year the deadline is stored empty and the rest
// of the import still goes through. Names and dates are synthetic.
func TestRoadmapImportFeb29DeadlineNeverRollsToMarch(t *testing.T) {
	t.Parallel()
	source := "# Fictional Plan\n\n" +
		"## Project: Alpha\nDeadline: Feb 29\n- [ ] Task one\n\n" +
		"## Project: Beta\nDeadline: 2026-09-30\n"

	cases := []struct {
		name  string
		today time.Time
		alpha string
		beta  string
	}{
		{"2026 non-leap", time.Date(2026, 8, 29, 0, 0, 0, 0, time.UTC), "", "2026-09-30"},
		{"2028 leap", time.Date(2028, 8, 29, 0, 0, 0, 0, time.UTC), "2028-02-29", "2026-09-30"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc, database := testServiceDB(t)
			plan := ParseRoadmapMarkdown(source, c.today)
			if _, err := svc.Repo.ImportRoadmapPlan(plan); err != nil {
				t.Fatalf("import: %v", err)
			}
			got := map[string]string{}
			rows, err := database.Query("SELECT name, COALESCE(target_date, '') FROM projects")
			if err != nil {
				t.Fatalf("query: %v", err)
			}
			defer rows.Close()
			for rows.Next() {
				var name, date string
				if err := rows.Scan(&name, &date); err != nil {
					t.Fatalf("scan: %v", err)
				}
				got[name] = date
			}
			if len(got) != 2 {
				t.Fatalf("projects = %v; want Alpha and Beta", got)
			}
			if got["Alpha"] != c.alpha {
				t.Fatalf("Alpha deadline = %q; want %q (never 2026-03-01)", got["Alpha"], c.alpha)
			}
			if got["Beta"] != c.beta {
				t.Fatalf("Beta deadline = %q; want %q", got["Beta"], c.beta)
			}
		})
	}
}
