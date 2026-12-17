package repository

import (
	"context"
	"errors"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-213: the repository refuses a date that is not exactly empty or a real
// YYYY-MM-DD day, before any write. Dates are synthetic.

var badDateValues = []string{"2026-2-3", "2026-02-30", "2026-13-01", "0000-01-01", "x", " 2026-01-15", "2026-01-15 ", "\t2026-01-15", "   ", "2026-01-15T00:00:00Z"}

func rowCount(t *testing.T, r *Repository, table string) int {
	t.Helper()
	var n int
	if err := r.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRepositoryRefusesBadDatesBeforeWriting(t *testing.T) {
	r := testRepository(t)
	project := models.Project{Name: "Keep", StartDate: "2026-02-01", TargetDate: "2026-03-01"}
	if err := r.CreateProject(&project); err != nil {
		t.Fatal(err)
	}
	course := models.Course{Name: "Keep", Status: "active", TargetDate: "2026-04-01"}
	if err := r.CreateCourse(&course); err != nil {
		t.Fatal(err)
	}
	for _, bad := range badDateValues {
		bad := bad
		cases := map[string]func() error{
			"CreateProject start":  func() error { return r.CreateProject(&models.Project{Name: "N", StartDate: bad}) },
			"CreateProject target": func() error { return r.CreateProject(&models.Project{Name: "N", TargetDate: bad}) },
			"UpdateProjectContext start": func() error {
				return r.UpdateProjectContext(context.Background(), &models.Project{ID: project.ID, Name: "Changed", StartDate: bad})
			},
			"UpdateProjectContext target": func() error {
				return r.UpdateProjectContext(context.Background(), &models.Project{ID: project.ID, Name: "Changed", TargetDate: bad})
			},
			"CreateProjectItem": func() error {
				return r.CreateProjectItem(&models.ProjectItem{ProjectID: project.ID, Title: "I", DueDate: bad})
			},
			"CreateRoadmapWeeklyReview": func() error { return r.CreateRoadmapWeeklyReview(&models.RoadmapWeeklyReview{WeekStart: bad}) },
			"CreateCourse":              func() error { return r.CreateCourse(&models.Course{Name: "N", TargetDate: bad}) },
			"UpdateCourse":              func() error { return r.UpdateCourse(&models.Course{ID: course.ID, Name: "Changed", TargetDate: bad}) },
			"CreateLearningBlock": func() error {
				return r.CreateLearningBlock(&models.LearningBlock{CourseID: course.ID, Title: "B", DueDate: bad})
			},
		}
		for name, call := range cases {
			t.Run(name+" "+bad, func(t *testing.T) {
				projects, items, reviews, courses, blocks := rowCount(t, r, "projects"), rowCount(t, r, "project_items"), rowCount(t, r, "roadmap_weekly_reviews"), rowCount(t, r, "courses"), rowCount(t, r, "learning_blocks")
				if err := call(); !errors.Is(err, ErrInvalidDate) {
					t.Fatalf("err = %v; want ErrInvalidDate", err)
				}
				if rowCount(t, r, "projects") != projects || rowCount(t, r, "project_items") != items || rowCount(t, r, "roadmap_weekly_reviews") != reviews || rowCount(t, r, "courses") != courses || rowCount(t, r, "learning_blocks") != blocks {
					t.Fatal("a row was written")
				}
				got, _ := r.ProjectByID(project.ID)
				if got.Name != "Keep" || got.StartDate != "2026-02-01" || got.TargetDate != "2026-03-01" {
					t.Fatalf("project changed: %#v", got)
				}
				gc, _ := r.CourseByID(course.ID)
				if gc.Name != "Keep" || gc.TargetDate != "2026-04-01" {
					t.Fatalf("course changed: %#v", gc)
				}
			})
		}
	}
}

func TestWeeklyReviewRefusesEmptyWeekStart(t *testing.T) {
	r := testRepository(t)
	if err := r.CreateRoadmapWeeklyReview(&models.RoadmapWeeklyReview{WeekStart: ""}); !errors.Is(err, ErrInvalidDate) {
		t.Fatalf("err = %v", err)
	}
	if err := r.CreateRoadmapWeeklyReview(&models.RoadmapWeeklyReview{WeekStart: "2026-07-13"}); err != nil {
		t.Fatal(err)
	}
}

func TestRepositoryAcceptsEmptyAndRealDates(t *testing.T) {
	r := testRepository(t)
	for _, d := range []string{"", "2026-01-15"} {
		if err := r.CreateProject(&models.Project{Name: "P", StartDate: d, TargetDate: d}); err != nil {
			t.Fatalf("project %q: %v", d, err)
		}
		if err := r.CreateCourse(&models.Course{Name: "C", TargetDate: d}); err != nil {
			t.Fatalf("course %q: %v", d, err)
		}
	}
}

func TestPostponeRefusesBadNewDueBeforeAnyWrite(t *testing.T) {
	r := testRepository(t)
	course := models.Course{Name: "C", Status: "active"}
	if err := r.CreateCourse(&course); err != nil {
		t.Fatal(err)
	}
	block := models.LearningBlock{CourseID: course.ID, Title: "B", DueDate: "2026-06-30"}
	if err := r.CreateLearningBlock(&block); err != nil {
		t.Fatal(err)
	}
	for _, bad := range append([]string{"10000-01-01"}, badDateValues...) {
		if _, err := r.PostponeLearningBlock(course.ID, block.ID, bad); !errors.Is(err, ErrInvalidDate) {
			t.Fatalf("%q: err = %v", bad, err)
		}
	}
	blocks, _ := r.ListLearningBlocks(course.ID)
	if len(blocks) != 1 || blocks[0].Status != "pending" {
		t.Fatalf("state changed: %#v", blocks)
	}
}

func TestImportRoadmapPlanRefusesBadDatesWritingNothing(t *testing.T) {
	r := testRepository(t)
	bad := "2026-02-30"
	plans := map[string]models.RoadmapImportPlan{
		"goal deadline": {Goal: models.RoadmapGoalPlan{Title: "G", Deadline: bad}},
		"project":       {Projects: []models.RoadmapProjectPlan{{Name: "P", Deadline: bad}}},
		"milestone":     {Projects: []models.RoadmapProjectPlan{{Name: "P", Milestones: []models.RoadmapMilestonePlan{{Title: "M", DueDate: bad}}}}},
		"task":          {Projects: []models.RoadmapProjectPlan{{Name: "P", Tasks: []models.RoadmapTaskPlan{{Title: "T", DueDate: bad}}}}},
	}
	for name, plan := range plans {
		t.Run(name, func(t *testing.T) {
			if _, err := r.ImportRoadmapPlan(plan); !errors.Is(err, ErrInvalidDate) {
				t.Fatalf("err = %v", err)
			}
			if rowCount(t, r, "projects") != 0 || rowCount(t, r, "goals") != 0 || rowCount(t, r, "roadmap_imports") != 0 {
				t.Fatal("rows written")
			}
		})
	}
}
