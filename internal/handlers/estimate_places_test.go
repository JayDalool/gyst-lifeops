package handlers

import (
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
)

// GYST-180 (code review IN-C): every place that shows a food total carries its
// own AI-estimate label. Each is checked in its own place on the page, so one
// label can't stand in for another that was dropped. Fictional values.

func betweenOn(t *testing.T, page, body, from, to string) string {
	t.Helper()
	i := strings.Index(body, from)
	if i < 0 {
		t.Fatalf("%s has no %q", page, from)
	}
	j := strings.Index(body[i:], to)
	if j < 0 {
		t.Fatalf("%s: no %q after %q", page, to, from)
	}
	return body[i : i+j]
}

func TestEstimateLabelRenderedInEachPlace(t *testing.T) {
	h, _ := diaryHandlerWithSyncedDay(t)
	addEstimateMeal(t, h, "b", 200)
	const note = "Includes AI estimates: 1 item, about 200 kcal"
	for _, c := range []struct{ page, name, from, to, want string }{
		{"/health", "Eaten", `<div class="eaten">`, `<div class="burn">`, note},
		{"/health", "Balance so far", `<div class="bal">`, `</dl>`, "AI estimates included"},
		{"/health", "Macros", `<h2 id="macros-title"`, `</section>`, note},
		{"/health/nutrition", "Macros", `id="macro-estimate"`, "</p>", note},
		{"/health/nutrition", "Diary", `id="diary-estimate"`, "</p>", note},
		{"/health/nutrition", "Close the protein gap", `id="gap-title"`, `</section>`, "Today&#39;s food includes AI estimates: 1 item, about 200 kcal"},
		{"/health/nutrition", "Last 7 days", `id="week-title"`, `</section>`, "Includes AI estimates on 1 of 7 days"},
	} {
		if s := betweenOn(t, c.page, estGetPage(t, h, c.page), c.from, c.to); !strings.Contains(s, c.want) {
			t.Errorf("%s on %s lacks its own label %q", c.name, c.page, c.want)
		}
	}
}

// The plan's cycle comparison says on the page how many counted days include AI
// estimates. The meal is saved on a past day, because today is never counted.
func TestEstimatePlanComparisonRendered(t *testing.T) {
	h := testHandler(t)
	loc := h.Service.Location()
	now := h.Service.Now().In(loc)
	eaten := now.AddDate(0, 0, -2)
	c := models.HealthCycle{Title: "Autumn", PrimaryGoal: "Consistency", StartDate: eaten.AddDate(0, 0, -1).Format("2006-01-02"),
		EndDate: now.AddDate(0, 0, 30).Format("2006-01-02"), DailyCalorieTarget: 2000, ProteinTargetG: 150}
	if err := h.Service.CreateHealthCycle(&c); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(estGetPage(t, h, "/health/plan"), "Includes AI estimates") {
		t.Fatal("plan labelled without estimates")
	}
	saved := h.Service.Clock
	noon := time.Date(eaten.Year(), eaten.Month(), eaten.Day(), 12, 0, 0, 0, loc)
	h.Service.Clock = clock.Clock{Now: func() time.Time { return noon }, Loc: loc}
	addEstimateMeal(t, h, "b", 1800)
	h.Service.Clock = saved
	plan := estGetPage(t, h, "/health/plan")
	// addEstimateMeal is fully AI, so both value notes show (GYST-333).
	for _, want := range []string{"Calories include AI estimates on 1 of 1 days counted", "Protein includes AI estimates on 1 of 1 days counted"} {
		if !strings.Contains(plan, want) {
			t.Errorf("the plan comparison on the page lacks %q", want)
		}
	}
}
