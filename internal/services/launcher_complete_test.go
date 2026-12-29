package services

import (
	"fmt"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-226 c1 and c5: Complete is the task Today's Now shows, not the first in
// list order; the confirm text, fields and title trim keep their shape.
func TestLauncherCompleteMatchesTodayNow(t *testing.T) {
	t.Parallel()
	svc := launcherFixture(t)
	for _, task := range []models.Task{
		{Title: "Alpha fictional", Status: "pending", DueDate: "2026-10-05", RepeatType: "none", Priority: "medium", ReminderTime: "18:00"},
		{Title: "Bravo fictional", Status: "pending", DueDate: "2026-10-05", RepeatType: "none", Priority: "medium", ReminderTime: "08:00"},
	} {
		task := task
		if err := svc.Repo.CreateTask(&task); err != nil {
			t.Fatal(err)
		}
	}
	now, err := svc.TodayNow()
	if err != nil || now.Action == nil || now.Action.Task == nil {
		t.Fatalf("today now: %+v %v", now.Action, err)
	}
	want := now.Action.Task
	cmds, err := svc.LauncherCommands(false)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := launcherByID(cmds, "complete-focus")
	if c.Action != "/tasks/"+itoa(want.Task.ID)+"/complete" || c.Fields["occurrence_date"] != want.Date || c.Label != "Complete: "+want.Task.Title {
		t.Fatalf("Complete %+v is not Today's Now %q (%d)", c, want.Task.Title, want.Task.ID)
	}
	// c5: the confirm names the completed task; fields and kind are as before.
	if c.Confirm != "Mark “"+want.Task.Title+"” done for today?" || len(c.Fields) != 1 || c.Kind != LauncherKindPost {
		t.Fatalf("confirm/fields changed: %+v", c)
	}
	// Long titles are still trimmed to 60 runes.
	long := models.Task{Title: "  " + strings.Repeat("x", 70) + "  ", Status: "pending", DueDate: "2026-10-05", RepeatType: "none", Priority: "high"}
	if err := svc.Repo.CreateTask(&long); err != nil {
		t.Fatal(err)
	}
	cmds, _ = svc.LauncherCommands(false)
	c, _ = launcherByID(cmds, "complete-focus")
	trimmed := strings.Repeat("x", 60) + "…"
	if c.Label != "Complete: "+trimmed || c.Confirm != "Mark “"+trimmed+"” done for today?" {
		t.Fatalf("title trim changed: %+v", c)
	}
}

// GYST-226 c2: no pending task keeps Complete disabled, even when Today's Now
// would show a study block or a "continue" suggestion.
func TestLauncherCompleteDisabledWithStudyData(t *testing.T) {
	t.Parallel()
	svc := launcherFixture(t)
	course := models.Course{Name: "Fictional course", Status: "active"}
	if err := svc.Repo.CreateCourse(&course); err != nil {
		t.Fatal(err)
	}
	check := func(label, wantHref string) {
		t.Helper()
		cmds, err := svc.LauncherCommands(false)
		if err != nil {
			t.Fatal(err)
		}
		c, _ := launcherByID(cmds, "complete-focus")
		if c.DisabledReason != "No pending tasks today" || c.Action != "" || len(c.Fields) != 0 {
			t.Fatalf("%s: Complete %+v", label, c)
		}
		l, _ := launcherByID(cmds, "continue-learning")
		if l.Href != wantHref {
			t.Fatalf("%s: continue learning %q want %q", label, l.Href, wantHref)
		}
	}
	check("continue suggestion", "/courses") // active course, no block due
	block := models.LearningBlock{CourseID: course.ID, Title: "Fictional block", BlockType: "lesson", DueDate: "2026-10-05"}
	if err := svc.Repo.CreateLearningBlock(&block); err != nil {
		t.Fatal(err)
	}
	check("study block", fmt.Sprintf("/courses/%d#block-%d", course.ID, block.ID))
}

// GYST-226 c3: unreadable prayer or study data must not stop the launcher.
// Behaviour change: Continue learning stays on /courses when study data errors.
func TestLauncherOpensWhenPrayerOrStudyUnreadable(t *testing.T) {
	t.Parallel()
	for _, table := range []string{"app_settings", "learning_blocks"} {
		t.Run(table, func(t *testing.T) {
			svc, database := testServiceDB(t)
			pinUTC(t, svc, "2026-10-05T18:00:00Z")
			if _, err := database.Exec(`DROP TABLE ` + table); err != nil {
				t.Fatal(err)
			}
			if table == "learning_blocks" {
				if _, err := svc.TodayLearning(); err == nil {
					t.Fatal("fixture: TodayLearning should fail")
				}
			} else if _, err := svc.PrayerConfig(); err == nil {
				t.Fatal("fixture: prayer read should fail")
			}
			cmds, err := svc.LauncherCommands(false)
			if err != nil {
				t.Fatalf("launcher must open: %v", err)
			}
			for _, id := range []string{"new-task", "reminders", "water", "complete-focus"} {
				if _, ok := launcherByID(cmds, id); !ok {
					t.Errorf("missing %s", id)
				}
			}
			if c, _ := launcherByID(cmds, "continue-learning"); c.Href != "/courses" {
				t.Fatalf("continue learning %+v", c)
			}
		})
	}
}

// GYST-226 c4: building the launcher list writes nothing.
func TestLauncherCommandsWriteNothing(t *testing.T) {
	t.Parallel()
	svc, database := testServiceDB(t)
	pinUTC(t, svc, "2026-10-05T18:00:00Z")
	if err := svc.Repo.CreateTask(&models.Task{Title: "Fictional errand", Status: "pending", DueDate: "2026-10-05", RepeatType: "none"}); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		rows, err := database.Query(`SELECT name FROM sqlite_master WHERE type='table' ORDER BY name`)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			names = append(names, n)
		}
		rows.Close()
		var b strings.Builder
		for _, n := range names {
			r, err := database.Query(`SELECT * FROM "` + n + `"`)
			if err != nil {
				t.Fatal(err)
			}
			cols, _ := r.Columns()
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			for r.Next() {
				if err := r.Scan(ptrs...); err != nil {
					t.Fatal(err)
				}
				fmt.Fprintf(&b, "%s%v\n", n, vals)
			}
			r.Close()
		}
		return b.String()
	}
	before := snapshot()
	if _, err := svc.LauncherCommands(true); err != nil {
		t.Fatal(err)
	}
	if after := snapshot(); after != before {
		t.Fatal("opening the launcher changed the database")
	}
}
