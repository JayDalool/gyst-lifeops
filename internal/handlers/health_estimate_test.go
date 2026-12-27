package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// GYST-180 (labels): every screen that shows a day's food total says when it
// includes AI estimates, from DayIntake.Estimated alone. Fictional values.

func estCP(v float64) *float64 { return &v }

// addEstimateMeal saves one photo meal whose items keep the AI's own numbers
// untouched, so each is stored with provenance ai_estimate.
func addEstimateMeal(t *testing.T, h *Handler, key string, kcals ...float64) {
	t.Helper()
	var items []services.CameraItem
	for i, k := range kcals {
		est := &models.Nutrients{Kcal: estCP(k), ProteinG: estCP(k / 20), CarbsG: estCP(k / 10), FatG: estCP(k / 40)}
		items = append(items, services.CameraItem{Name: "Test stew " + key + string(rune('a'+i)), Grams: 100, AIEstGrams: estCP(100), AIEstNutrients: est, Nutrients: *est})
	}
	if _, err := h.Service.AddCameraMeal(context.Background(), services.DiaryActor{}, services.CameraMeal{IdempotencyKey: strings.Repeat(key, 32), MealSlot: "dinner", Items: items}); err != nil {
		t.Fatal(err)
	}
}

func estGetPage(t *testing.T, h *Handler, path string) string {
	t.Helper()
	r := httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, path, nil))
	if r.Code != 200 {
		t.Fatalf("GET %s: %d", path, r.Code)
	}
	return r.Body.String()
}

func estTodayView(t *testing.T, h *Handler) HealthTodayView {
	t.Helper()
	today, err := h.Service.HealthToday()
	if err != nil {
		t.Fatal(err)
	}
	return buildHealthTodayView(today, h.Service.Now())
}

func TestEstimateNoteWording(t *testing.T) {
	for _, tc := range []struct {
		e    models.EstimatedIntake
		want string
	}{
		{models.EstimatedIntake{}, ""},
		{models.EstimatedIntake{Items: 2, Kcal: estCP(410)}, "Includes AI estimates: 2 items, about 410 kcal"},
		{models.EstimatedIntake{Items: 1, Kcal: estCP(1234.5)}, "Includes AI estimates: 1 item, about 1,235 kcal"},
		{models.EstimatedIntake{Items: 3}, "Includes AI estimates: 3 items"}, // no kcal: left out, never zero
	} {
		if got := estimateNote(tc.e); got != tc.want {
			t.Errorf("%+v = %q, want %q", tc.e, got, tc.want)
		}
	}
	if estimateDaysNote(0, 7, "") != "" || estimateDaysNote(3, 7, "") != "Includes AI estimates on 3 of 7 days" ||
		estimateDaysNote(2, 5, "counted") != "Includes AI estimates on 2 of 5 days counted" {
		t.Fatal("days wording")
	}
}

// One fixture feeds every surface: the day note, the pages, the Coach and the
// brief. Adding an estimated item changes all of them together, and a day
// without estimates (or an Apple Health day) shows none.
func TestEstimateLabelComesFromOneSourceOnEverySurface(t *testing.T) {
	h, _ := diaryHandlerWithSyncedDay(t)

	// Apple Health day: never labelled.
	view := estTodayView(t, h)
	if view.Estimated.Present {
		t.Fatalf("Apple Health day labelled: %+v", view.Estimated)
	}
	for _, p := range []string{"/health/nutrition", "/health", "/today"} {
		if strings.Contains(strings.ToLower(estGetPage(t, h, p)), "includes ai estimate") {
			t.Fatalf("%s mentions AI estimates on an Apple Health day", p)
		}
	}

	// A GYST day with only database food: still none.
	addTestOats(t, h, "a", viewFloat(13), 40)
	if estTodayView(t, h).Estimated.Present {
		t.Fatal("database food labelled as estimate")
	}

	check := func(note string, items int) {
		t.Helper()
		view := estTodayView(t, h)
		if view.Estimated.Note != note || view.Estimated.Items != items {
			t.Fatalf("view note %q items %d, want %q %d", view.Estimated.Note, view.Estimated.Items, note, items)
		}
		for _, p := range []string{"/health/nutrition", "/health"} {
			body := estGetPage(t, h, p)
			if !strings.Contains(body, note) {
				t.Errorf("%s lacks %q", p, note)
			}
		}
		nut := estGetPage(t, h, "/health/nutrition")
		for _, id := range []string{`id="kcal-estimate"`, `id="macro-estimate"`, `id="diary-estimate"`} {
			if !strings.Contains(nut, id) {
				t.Errorf("Nutrition lacks %s", id)
			}
		}
		if !strings.Contains(estGetPage(t, h, "/today"), "AI estimates included") {
			t.Error("Today tile lacks the label")
		}
		c := coachToday(HealthData{Today: view})["calories_kcal"].(map[string]any)["ai_estimated"].(map[string]any)
		if c["items"] != items || c["kcal"] != metricOrNil(view.Estimated.Kcal) {
			t.Errorf("coach %v", c)
		}
		b, err := briefOf(t, h).BriefHealth()
		if err != nil {
			t.Fatal(err)
		}
		if b.FoodAIEstimatedItems == nil || *b.FoodAIEstimatedItems != items || *b.FoodAIEstimatedKcal != view.Estimated.Kcal.Value {
			t.Errorf("brief %+v", b)
		}
	}
	addEstimateMeal(t, h, "b", 200, 240)
	check("Includes AI estimates: 2 items, about 440 kcal", 2)
	addEstimateMeal(t, h, "c", 80)
	check("Includes AI estimates: 3 items, about 520 kcal", 3)

	// The diary row says so too.
	if body := estGetPage(t, h, "/health/nutrition"); !strings.Contains(body, "AI estimate</span>") || !strings.Contains(body, "about 200 kcal") {
		t.Error("diary row not labelled")
	}
}

// The Coach and the brief get aggregates only: exactly these keys, absent when
// there is no estimate, and no food name, id, date or photo byte.
//
// GYST-180: the Health sync stamps LastSyncedAt in UTC, so after 19:00 Winnipeg
// the struct's AsOf carries tomorrow's date. The Coach and brief send it as local
// time (secretary asOf), so the test checks that sent form and keeps the raw
// instant out of the date scan. The clock is pinned, at noon and at 23:30, so the
// result never depends on the hour the suite runs.
func TestEstimateCoachAndBriefGetAggregatesOnly(t *testing.T) {
	for _, hm := range [][2]int{{12, 0}, {23, 30}} {
		t.Run(fmt.Sprintf("%02d%02d", hm[0], hm[1]), func(t *testing.T) { estimateAggregatesOnly(t, hm[0], hm[1]) })
	}
}

// The date scan itself: a seeded extra date is found, the day itself is not.
func TestEstimateDateScanCatchesAPlantedDate(t *testing.T) {
	if !leakedDate(`{"x":"2031-02-03"}`, "2026-11-29") || !leakedDate(`{"x":"2026-11-30T04:19"}`, "2026-11-29") {
		t.Error("planted date not caught")
	}
	if leakedDate(`{"x":"2026-11-29T23:30"}`, "2026-11-29") {
		t.Error("the day itself flagged")
	}
}

func leakedDate(s, day string) bool {
	return regexp.MustCompile(`20\d\d-\d\d-\d\d`).MatchString(strings.ReplaceAll(s, day, ""))
}

func estimateAggregatesOnly(t *testing.T, hour, minute int) {
	h, date := diaryHandlerWithSyncedDay(t)
	loc := h.Service.Location()
	day, _ := time.ParseInLocation("2006-01-02", date, loc)
	now := time.Date(day.Year(), day.Month(), day.Day(), hour, minute, 0, 0, loc)
	h.Service.Clock = clock.Clock{Now: func() time.Time { return now }, Loc: loc}
	if _, err := h.Service.SyncHealth(models.HealthSyncRequest{Date: date, Source: "apple_shortcuts", HealthMetrics: models.HealthMetrics{
		DietaryCalories: viewFloat(1800), ProteinG: viewFloat(90), StepsWatch: viewInt(900), ActiveEnergyKcal: viewFloat(300), RestingEnergyKcal: viewFloat(1700)}}); err != nil {
		t.Fatal(err)
	}
	addTestOats(t, h, "a", viewFloat(13), 40)

	none := coachToday(HealthData{Today: estTodayView(t, h)})["calories_kcal"].(map[string]any)
	if _, ok := none["ai_estimated"]; ok {
		t.Fatal("ai_estimated present with no estimates")
	}
	b, _ := briefOf(t, h).BriefHealth()
	if b.FoodAIEstimatedItems != nil || b.FoodAIEstimatedKcal != nil || b.FoodAIEstimatedProteinG != nil {
		t.Fatalf("brief has estimate fields with none: %+v", b)
	}
	baseline := keysOf(none)

	addEstimateMeal(t, h, "b", 200, 240)
	view := estTodayView(t, h)
	all := coachToday(HealthData{Today: view})
	cal := all["calories_kcal"].(map[string]any)
	if !reflect.DeepEqual(keysOf(cal), append(append([]string{}, baseline...), "ai_estimated")) && !reflect.DeepEqual(keysOf(cal), sortedWith(baseline, "ai_estimated")) {
		t.Fatalf("calories_kcal keys %v", keysOf(cal))
	}
	est := cal["ai_estimated"].(map[string]any)
	if got := keysOf(est); !reflect.DeepEqual(got, []string{"items", "kcal", "note", "protein_g"}) {
		t.Fatalf("ai_estimated keys %v", got)
	}
	if est["note"] != fullyAICoachNote || est["kcal"] != "440" || est["protein_g"] != "22" {
		t.Fatalf("ai_estimated %v", est)
	}
	// Nothing else in the Coach's day changed shape.
	delete(cal, "ai_estimated")
	if !reflect.DeepEqual(keysOf(cal), baseline) {
		t.Fatalf("other calories keys moved: %v", keysOf(cal))
	}
	bb, _ := briefOf(t, h).BriefHealth()
	// What is sent shows the sync as local time (secretary asOf); it must be the day itself.
	if sent := bb.AsOf.In(loc).Format("2006-01-02"); sent != view.Date {
		t.Errorf("brief as_of date %s, want %s", sent, view.Date)
	}
	bb.AsOf = time.Time{} // the raw UTC instant is not what is sent
	raw, _ := json.Marshal(all)
	rawBrief, _ := json.Marshal(bb)
	for _, s := range []string{string(raw), string(rawBrief)} {
		for _, bad := range []string{"Test stew", "photo", "base64", "nonce", "ai_est_"} {
			if strings.Contains(s, bad) {
				t.Errorf("%q leaked into context", bad)
			}
		}
		if leakedDate(s, view.Date) {
			t.Error("a date leaked into context besides the day itself")
		}
	}
}

func keysOf(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedWith(base []string, k string) []string {
	out := append(append([]string{}, base...), k)
	sort.Strings(out)
	return out
}

func TestEstimateWeekAndPlanComparisonCountDays(t *testing.T) {
	// kind: "ai" kcal and protein AI; "protein" protein-only AI; "carbs" carbs-only AI; "" owner-typed.
	gyst := func(date, kind string) models.DayIntake {
		est := models.EstimatedIntake{}
		switch kind {
		case "ai":
			est = models.EstimatedIntake{Items: 1, Kcal: estCP(400), ProteinG: estCP(20)}
		case "protein":
			est = models.EstimatedIntake{Items: 1, ProteinG: estCP(20)}
		case "carbs":
			est = models.EstimatedIntake{Items: 1}
		}
		return services.ResolveDayIntake(date, &models.NutritionDayTotals{Date: date, Items: 2,
			Sum: models.Nutrients{Kcal: estCP(1800), ProteinG: estCP(100)}, Estimated: est}, nil)
	}
	days := []models.DayIntake{gyst("2026-11-18", "ai"), gyst("2026-11-19", ""), gyst("2026-11-20", "protein"), gyst("2026-11-21", "carbs"), gyst("2026-11-22", ""), gyst("2026-11-23", "ai"), gyst("2026-11-24", "ai")}
	var data nutritionData
	buildNutritionWeekDays(&data, days, "2026-11-24", 2000, time.UTC)
	// Only days whose calories include AI count: the chart shows calories only.
	if data.WeekEstimateNote != "Includes AI estimates on 3 of 7 days" {
		t.Fatalf("week note %q", data.WeekEstimateNote)
	}
	for _, only := range []string{"protein", "carbs", ""} {
		var d nutritionData
		buildNutritionWeekDays(&d, []models.DayIntake{gyst("2026-11-23", only)}, "2026-11-24", 2000, time.UTC)
		if d.WeekEstimateNote != "" {
			t.Fatalf("week note for %q-only day %q", only, d.WeekEstimateNote)
		}
	}
	cmp := buildCycleComparison(models.HealthCycle{ID: 1, Title: "Test", StartDate: "2026-11-18", EndDate: "2026-12-30", DailyCalorieTarget: 2000}, days, nil, "2026-11-24", time.UTC)
	// Today (11-24) is not counted: 6 days used; calories AI on 2 (ai, ai),
	// protein AI on 3 (ai, protein, ai) of the 6 days that enter the average.
	if cmp.KcalEstimateNote != "Calories include AI estimates on 2 of 6 days counted" {
		t.Fatalf("kcal note %q (days used %d)", cmp.KcalEstimateNote, cmp.DaysUsed)
	}
	if cmp.ProteinEstimateNote != "Protein includes AI estimates on 3 of 6 days counted" {
		t.Fatalf("protein note %q", cmp.ProteinEstimateNote)
	}
	// The averages and day counts are the same as before the wording change.
	if cmp.DaysUsed != 6 || cmp.DaysText != "6 complete days counted" || cmp.AvgKcal != "1,800 kcal" || cmp.AvgProtein != "100 g" {
		t.Fatalf("plan figures changed: %d %q %q %q", cmp.DaysUsed, cmp.DaysText, cmp.AvgKcal, cmp.AvgProtein)
	}
	owner := buildCycleComparison(models.HealthCycle{ID: 1, Title: "Test", StartDate: "2026-11-18", EndDate: "2026-12-30"}, []models.DayIntake{gyst("2026-11-19", "")}, nil, "2026-11-24", time.UTC)
	if owner.KcalEstimateNote != "" || owner.ProteinEstimateNote != "" {
		t.Fatalf("owner-typed notes %q %q", owner.KcalEstimateNote, owner.ProteinEstimateNote)
	}
}

// GYST-333: a complete day with a protein gap is left out of the protein
// average, so its AI protein must not count in the protein note or its
// denominator, while its AI calories still count in the calories note.
func TestPlanComparisonProteinGapDayIsInNoProteinCount(t *testing.T) {
	day := func(date string, gap int) models.DayIntake {
		return services.ResolveDayIntake(date, &models.NutritionDayTotals{Date: date, Items: 2,
			Sum:       models.Nutrients{Kcal: estCP(1800), ProteinG: estCP(100)},
			Gaps:      models.NutrientGaps{ProteinG: gap},
			Estimated: models.EstimatedIntake{Items: 1, Kcal: estCP(400), ProteinG: estCP(20)}}, nil)
	}
	days := []models.DayIntake{day("2026-11-19", 0), day("2026-11-20", 1)}
	cmp := buildCycleComparison(models.HealthCycle{ID: 1, Title: "Test", StartDate: "2026-11-18", EndDate: "2026-12-30", DailyCalorieTarget: 2000}, days, nil, "2026-11-24", time.UTC)
	if cmp.KcalEstimateNote != "Calories include AI estimates on 2 of 2 days counted" {
		t.Fatalf("kcal note %q", cmp.KcalEstimateNote)
	}
	if cmp.ProteinEstimateNote != "Protein includes AI estimates on 1 of 1 days counted" {
		t.Fatalf("protein note %q", cmp.ProteinEstimateNote)
	}
}

func TestEstimateValueDaysNote(t *testing.T) {
	if estimateValueDaysNote("Calories", 0, 6) != "" || estimateValueDaysNote("Calories", 2, 6) != "Calories include AI estimates on 2 of 6 days counted" ||
		estimateValueDaysNote("Protein", 1, 5) != "Protein includes AI estimates on 1 of 5 days counted" {
		t.Fatal("per-value wording")
	}
}

// A new reader of DayIntake that shows or sends a total must carry the label.
// Every non-test file that reads a day's counted food has to use .Estimated, or
// be listed here with the reason it shows no total.
func TestEveryDayIntakeReaderCarriesTheEstimateLabel(t *testing.T) {
	exempt := map[string]string{
		"internal/services/nutrition_intake.go":      "the source: ResolveDayIntake fills Estimated",
		"internal/services/health.go":                "observed energy: ResolveDayIntake on a synced snapshot (no GYST items, Estimated empty) and Intake passed through to HealthTodayView",
		"internal/handlers/health_plan_reference.go": "dayIntakeSpan only fetches days; buildCycleComparison labels them",
		"internal/handlers/health_view.go":           "builds HealthTodayView.Estimated",
		"internal/handlers/ai_spend.go":              "Ledger.Counted is AI spend in micro-USD, not food",
	}
	reader := regexp.MustCompile(`\.Counted\b|DayIntakeRange\(|ResolveDayIntake\(|\.Intake\.`)
	root := filepath.Join("..", "..")
	var bad []string
	for _, dir := range []string{"internal/handlers", "internal/services", "internal/secretary"} {
		files, _ := filepath.Glob(filepath.Join(root, dir, "*.go"))
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			raw, _ := os.ReadFile(f)
			rel := filepath.ToSlash(filepath.Join(dir, filepath.Base(f)))
			if !reader.Match(raw) {
				continue
			}
			if _, ok := exempt[rel]; ok || strings.Contains(string(raw), "Estimated") {
				continue
			}
			bad = append(bad, rel)
		}
	}
	if len(bad) > 0 {
		t.Fatalf("reads the day's counted food without the AI-estimate label (use DayIntake.Estimated, or list it with a reason): %v", bad)
	}
}

// Only the repository counts provenance; no handler recounts it.
func TestNoHandlerCountsEstimateProvenance(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		raw, _ := os.ReadFile(f)
		if strings.Contains(string(raw), `"ai_estimate"`) && f != "food_camera.go" {
			t.Errorf("%s names the ai_estimate provenance; counts belong to NutritionDayTotals", f)
		}
	}
}

// Review round: the checklist's measured protein row shows AI protein, so it
// says so from the same field, and the Coach's checklist tool carries the
// aggregate, counts and sums only. Only protein still equal to the estimate
// counts (the shared per-value rule, one snapshot with the day total).
func TestChecklistProteinRowAndCoachToolDiscloseAIProtein(t *testing.T) {
	h, _ := diaryHandlerWithSyncedDay(t)
	if _, err := h.Service.AddHealthChecklistItem("Protein target", "protein"); err != nil {
		t.Fatal(err)
	}
	coachList := func() map[string]any {
		out, err := briefOf(t, h).DailyChecklist()
		if err != nil {
			t.Fatal(err)
		}
		return out.(map[string]any)
	}
	if body := estGetPage(t, h, "/health"); strings.Contains(body, `id="checklist-estimate"`) {
		t.Fatal("label without estimates")
	}
	if _, ok := coachList()["ai_estimated"]; ok {
		t.Fatal("coach checklist discloses without estimates")
	}

	addEstimateMeal(t, h, "b", 200, 240) // protein 10 + 12 = 22 g, still the estimate
	body := estGetPage(t, h, "/health")
	if !strings.Contains(body, `id="checklist-estimate"`) || !strings.Contains(body, "Includes AI estimates: about 22 g protein") {
		t.Fatal("protein row not labelled")
	}
	view := estTodayView(t, h)
	if view.Estimated.ProteinNote != "Includes AI estimates: about 22 g protein" {
		t.Fatalf("note %q", view.Estimated.ProteinNote)
	}
	ai, ok := coachList()["ai_estimated"].(map[string]any)
	if !ok || !reflect.DeepEqual(keysOf(ai), []string{"items", "kcal", "note", "protein_g"}) || ai["protein_g"] != "22" || ai["note"] != aiChecklistCoachNote {
		t.Fatalf("coach checklist ai_estimated: %v", coachList())
	}
	raw, _ := json.Marshal(coachList())
	for _, bad := range []string{"Test stew", "photo\"", "nonce", "ai_est_"} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("%q leaked", bad)
		}
	}
	// Same numbers as the other surfaces: one source.
	if ai["items"] != view.Estimated.Items {
		t.Fatalf("items %v vs %d", ai["items"], view.Estimated.Items)
	}
}

func TestChecklistProteinNotLabelledOnceProteinIsReEntered(t *testing.T) {
	h, _ := diaryHandlerWithSyncedDay(t)
	_, _ = h.Service.AddHealthChecklistItem("Protein target", "protein")
	est := &models.Nutrients{Kcal: estCP(200), ProteinG: estCP(10), CarbsG: estCP(20), FatG: estCP(5)}
	edited := models.Nutrients{Kcal: estCP(200), ProteinG: estCP(12), CarbsG: estCP(20), FatG: estCP(5)} // protein typed over
	if _, err := h.Service.AddCameraMeal(context.Background(), services.DiaryActor{}, services.CameraMeal{IdempotencyKey: strings.Repeat("e", 32), MealSlot: "dinner",
		Items: []services.CameraItem{{Name: "Test stew", Grams: 100, AIEstGrams: estCP(100), AIEstNutrients: est, Nutrients: edited}}}); err != nil {
		t.Fatal(err)
	}
	if body := estGetPage(t, h, "/health"); strings.Contains(body, `id="checklist-estimate"`) {
		t.Fatal("re-entered protein still labelled as estimate")
	}
	if _, ok := mustChecklist(t, h)["ai_estimated"]; ok {
		t.Fatal("coach discloses re-entered protein")
	}
}

func mustChecklist(t *testing.T, h *Handler) map[string]any {
	t.Helper()
	out, err := briefOf(t, h).DailyChecklist()
	if err != nil {
		t.Fatal(err)
	}
	return out.(map[string]any)
}

// GYST-180 IN-1: with kcal and protein typed over and carbs and fat left as the
// AI's, the Coach's aggregate still counts the item but has no kcal or protein.
// The macro totals must then be named in its note, or the Coach would read
// carbs and fat as measured.
func TestEstimateCoachNoteNamesMacrosWhenOnlyCarbsAndFatAreEstimated(t *testing.T) {
	h, _ := diaryHandlerWithSyncedDay(t)
	est := &models.Nutrients{Kcal: estCP(200), ProteinG: estCP(10), CarbsG: estCP(20), FatG: estCP(5)}
	edited := models.Nutrients{Kcal: estCP(250), ProteinG: estCP(12), CarbsG: estCP(20), FatG: estCP(5)}
	if _, err := h.Service.AddCameraMeal(context.Background(), services.DiaryActor{}, services.CameraMeal{IdempotencyKey: strings.Repeat("f", 32), MealSlot: "dinner",
		Items: []services.CameraItem{{Name: "Test stew", Grams: 100, AIEstGrams: estCP(100), AIEstNutrients: est, Nutrients: edited}}}); err != nil {
		t.Fatal(err)
	}
	cal := coachToday(HealthData{Today: estTodayView(t, h)})["calories_kcal"].(map[string]any)
	ai, ok := cal["ai_estimated"].(map[string]any)
	if !ok || ai["items"] != 1 || ai["kcal"] != nil || ai["protein_g"] != nil {
		t.Fatalf("ai_estimated: %v", cal["ai_estimated"])
	}
	note, _ := ai["note"].(string)
	for _, w := range []string{"carbs", "fat", "macros", "AI estimate"} {
		if !strings.Contains(note, w) {
			t.Errorf("note %q does not name %q", note, w)
		}
	}
	// GYST-334: protein is typed over, so it is not named.
	for _, w := range []string{"protein total", "eaten calories", "budget"} {
		if strings.Contains(note, w) {
			t.Errorf("note %q names %q", note, w)
		}
	}
}

// fullyAICoachNote is the pre-GYST-334 sentence, pinned byte for byte.
const fullyAICoachNote = "These totals include AI estimates from meal photos: eaten calories, the budget, energy_balance_so_far and the carbs, fat and protein totals in macros. items counts the estimated foods even when kcal or protein_g here is null. Treat all of them as approximate, not measured, and call them an AI estimate."

// GYST-334: the Coach note names only the figures that include an AI amount,
// read from a real diary. Fictional values.
func TestEstimateCoachNotePerValue(t *testing.T) {
	const frame = "These totals include AI estimates from meal photos: "
	const tail = ". items counts the estimated foods even when kcal or protein_g here is null. Treat all of them as approximate, not measured, and call them an AI estimate."
	est := &models.Nutrients{Kcal: estCP(200), ProteinG: estCP(10), CarbsG: estCP(20), FatG: estCP(5)}
	for _, tc := range []struct {
		name   string
		edited models.Nutrients
		want   string // "" means no ai_estimated
	}{
		{"fully AI", *est, fullyAICoachNote},
		{"protein only", models.Nutrients{Kcal: estCP(250), ProteinG: estCP(10), CarbsG: estCP(21), FatG: estCP(6)}, frame + "the protein total in macros" + tail},
		{"kcal only", models.Nutrients{Kcal: estCP(200), ProteinG: estCP(12), CarbsG: estCP(21), FatG: estCP(6)}, frame + "eaten calories, the budget and energy_balance_so_far" + tail},
		{"carbs only", models.Nutrients{Kcal: estCP(250), ProteinG: estCP(12), CarbsG: estCP(20), FatG: estCP(6)}, frame + "the carbs total in macros" + tail},
		{"carbs and fat", models.Nutrients{Kcal: estCP(250), ProteinG: estCP(12), CarbsG: estCP(20), FatG: estCP(5)}, frame + "the carbs and fat totals in macros" + tail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := diaryHandlerWithSyncedDay(t)
			if _, err := h.Service.AddCameraMeal(context.Background(), services.DiaryActor{}, services.CameraMeal{IdempotencyKey: strings.Repeat("e", 32), MealSlot: "dinner",
				Items: []services.CameraItem{{Name: "Test stew", Grams: 100, AIEstGrams: estCP(100), AIEstNutrients: est, Nutrients: tc.edited}}}); err != nil {
				t.Fatal(err)
			}
			view := estTodayView(t, h)
			cal := coachToday(HealthData{Today: view})["calories_kcal"].(map[string]any)
			ai, _ := cal["ai_estimated"].(map[string]any)
			if note, _ := ai["note"].(string); note != tc.want {
				t.Fatalf("note %q, want %q", note, tc.want)
			}
			// The brief reads the same day: kcal and protein presence match.
			b, _ := coachHealth{data: HealthData{Today: view}}.BriefHealth()
			if (b.FoodAIEstimatedKcal != nil) != (*tc.edited.Kcal == 200) ||
				(b.FoodAIEstimatedProteinG != nil) != (*tc.edited.ProteinG == 10) {
				t.Fatalf("brief kcal %v protein %v", b.FoodAIEstimatedKcal, b.FoodAIEstimatedProteinG)
			}
		})
	}
}

// GYST-334: an owner-typed database food carries no ai_estimated at all.
func TestEstimateCoachNoteAbsentForOwnerTypedFood(t *testing.T) {
	h, _ := diaryHandlerWithSyncedDay(t)
	addTestOats(t, h, "e", estCP(13), 50)
	cal := coachToday(HealthData{Today: estTodayView(t, h)})["calories_kcal"].(map[string]any)
	if _, ok := cal["ai_estimated"]; ok {
		t.Fatalf("ai_estimated on an owner-typed day: %v", cal)
	}
}

// GYST-180 IN-2: the Coach is told to say "AI estimate" with any figure that
// ai_estimated covers, and the Secretary's tool text and brief note say the same.
func TestCoachPromptAndSecretaryTextsSayAIEstimate(t *testing.T) {
	p := coachSystemPrompt(nil, map[string]any{})
	for _, w := range []string{"ai_estimated", `say "AI estimate"`, "budget", "macro", "checklist protein"} {
		if !strings.Contains(p, w) {
			t.Errorf("system prompt lacks %q", w)
		}
	}
	for _, n := range []string{fullyAICoachNote, aiEstimatedCoachNoteFor(HealthEstimateView{ProteinG: HealthMetricView{Present: true}}), aiChecklistCoachNote} {
		if !strings.Contains(n, "an AI estimate") {
			t.Errorf("note %q lacks the words AI estimate", n)
		}
	}
}

// GYST-195: the Coach and the Secretary brief aggregate from the same per-value
// decision as the diary row. A typed kcal whose number equals the rescaled
// estimate at the stored 0.1 g grams is not an AI estimate; the kept protein is.
func TestEstimateCoachAggregateReadsThePerValueDecision(t *testing.T) {
	h, _ := diaryHandlerWithSyncedDay(t)
	est := &models.Nutrients{Kcal: estCP(1000), ProteinG: estCP(40)}
	// grams 50.04 display kcal 500.4 and protein 20.0; the owner types kcal 500.
	if _, err := h.Service.AddCameraMeal(context.Background(), services.DiaryActor{}, services.CameraMeal{IdempotencyKey: strings.Repeat("c", 32), MealSlot: "dinner", Decide: true,
		Items: []services.CameraItem{{Name: "Test stew", Grams: 50.04, AIEstGrams: estCP(100), AIEstNutrients: est, Nutrients: models.Nutrients{Kcal: estCP(500), ProteinG: estCP(20)}}}}); err != nil {
		t.Fatal(err)
	}
	view := estTodayView(t, h)
	ai, ok := coachToday(HealthData{Today: view})["calories_kcal"].(map[string]any)["ai_estimated"].(map[string]any)
	if !ok || ai["items"] != 1 || ai["kcal"] != nil || ai["protein_g"] != "20" {
		t.Fatalf("coach ai_estimated: %v", ai)
	}
	b, _ := briefOf(t, h).BriefHealth()
	if b.FoodAIEstimatedKcal != nil || b.FoodAIEstimatedProteinG == nil || *b.FoodAIEstimatedProteinG != "20" {
		t.Fatalf("brief estimate fields: kcal %v protein %v", b.FoodAIEstimatedKcal, b.FoodAIEstimatedProteinG)
	}
	// The same item through the diary row agrees.
	items, err := h.Service.ListDiaryItems(h.Service.TodayString())
	if err != nil || len(items) != 1 {
		t.Fatalf("items %d, %v", len(items), err)
	}
	if e := items[0].Estimated(); e.Kcal || !e.ProteinG {
		t.Fatalf("row label %+v disagrees with the aggregate", e)
	}
}

// GYST-195 review F2: a writer that drops one field's decision (stores NULL, as
// decideKept would after a bug) must change that value's label on every reader,
// not only the diary row. Every value is typed to equal the estimate rescaled to
// the stored 50.0 g, so the real writer stores 0 and nothing is labelled; the
// dropped field alone then falls back to the old rule and is labelled on the
// row, the day total and the Coach note. Fictional values.
func TestEstimateDroppedFieldDecisionReachesDayTotalAndCoach(t *testing.T) {
	cols := []string{"ai_kept_kcal", "ai_kept_protein_g", "ai_kept_carbs_g", "ai_kept_fat_g"}
	for f, col := range cols {
		t.Run(col, func(t *testing.T) {
			db := migratedTestDB(t)
			h := New(services.New(repository.New(db)), "../../web/templates")
			date := h.Service.TodayString()
			est := &models.Nutrients{Kcal: estCP(1000), ProteinG: estCP(300), CarbsG: estCP(200), FatG: estCP(150)}
			if _, err := h.Service.AddCameraMeal(context.Background(), services.DiaryActor{}, services.CameraMeal{IdempotencyKey: strings.Repeat("d", 32), MealSlot: "dinner", Decide: true,
				Items: []services.CameraItem{{Name: "Test stew", Grams: 50.04, AIEstGrams: estCP(100), AIEstNutrients: est,
					Nutrients: models.Nutrients{Kcal: estCP(500), ProteinG: estCP(150), CarbsG: estCP(100), FatG: estCP(75)}}}}); err != nil {
				t.Fatal(err)
			}
			row := func() [4]bool {
				items, err := h.Service.ListDiaryItems(date)
				if err != nil || len(items) != 1 {
					t.Fatalf("items %d, %v", len(items), err)
				}
				e := items[0].Estimated()
				return [4]bool{e.Kcal, e.ProteinG, e.CarbsG, e.FatG}
			}
			day := func() (kcal, protein *float64) {
				d, err := h.Service.Repo.NutritionDayTotals(date, date)
				if err != nil {
					t.Fatal(err)
				}
				return d[date].Estimated.Kcal, d[date].Estimated.ProteinG
			}
			coach := func() map[string]any {
				ai, _ := coachToday(HealthData{Today: estTodayView(t, h)})["calories_kcal"].(map[string]any)["ai_estimated"].(map[string]any)
				return ai
			}
			if row() != [4]bool{} {
				t.Fatalf("setup: the real writer left a label %v", row())
			}
			if k, p := day(); k != nil || p != nil {
				t.Fatalf("setup: day total labelled kcal %v protein %v", k, p)
			}
			if ai := coach(); ai != nil && ai["items"] != 0 {
				t.Fatalf("setup: coach labelled %v", ai)
			}

			if _, err := db.Exec(`UPDATE nutrition_meal_items SET ` + col + ` = NULL`); err != nil {
				t.Fatal(err)
			}
			want := [4]bool{}
			want[f] = true
			if got := row(); got != want {
				t.Fatalf("row with %s dropped: %v want %v", col, got, want)
			}
			k, p := day()
			ai := coach()
			switch f {
			case 0:
				if k == nil || *k != 500 || p != nil || ai["items"] != 1 || ai["kcal"] != "500" || ai["protein_g"] != nil {
					t.Fatalf("kcal dropped: day %v/%v coach %v", k, p, ai)
				}
			case 1:
				if p == nil || *p != 150 || k != nil || ai["items"] != 1 || ai["protein_g"] != "150" || ai["kcal"] != nil {
					t.Fatalf("protein dropped: day %v/%v coach %v", k, p, ai)
				}
			default: // a carbs or fat label has no kcal or protein figure, but the item still counts as estimated
				if k != nil || p != nil || ai["items"] != 1 || ai["kcal"] != nil || ai["protein_g"] != nil {
					t.Fatalf("%s dropped leaked into a total: day %v/%v coach %v", col, k, p, ai)
				}
			}
		})
	}
}
