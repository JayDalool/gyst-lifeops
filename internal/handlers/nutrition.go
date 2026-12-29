package handlers

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/services"
)

// Nutrition v3 (#55): today's intake against the plan, a seven-day calorie
// view, and where the numbers come from. Each day counts one source (Issue
// #207): the GYST food diary on a day with diary items, otherwise the Apple
// Health daily total. They are never added together.
type nutritionDay struct {
	Letter, Name, Value string
	Present, Over       bool
	IsToday             bool
	Height              int // bar height, % of the chart
	// Partial: the day's last sync was before partialBefore local time, so
	// the stored total is probably missing the evening's food (#69).
	Partial bool
}

// partialBefore is the local hour a past day's last sync must reach for its
// total to count as complete (#69).
const partialBefore = 20

// weekNothingLogged reports a snapshot whose food fields are recorded zeros:
// 0 kcal and 0 (or no) protein. The Shortcut posts that when it runs before
// MyFitnessPal has written anything, so the week view treats it as "nothing
// logged" (Jay's decision on #69). Stored data and Today are unchanged.
func weekNothingLogged(s models.DailyHealthSnapshot) bool {
	return s.DietaryCalories != nil && math.Round(*s.DietaryCalories) == 0 &&
		(s.ProteinG == nil || math.Round(*s.ProteinG) == 0)
}

// weekPartial reports a past day whose last sync landed before 20:00 local
// time on that same day.
func weekPartial(s models.DailyHealthSnapshot, loc *time.Location) bool {
	synced, err := time.Parse(time.RFC3339Nano, s.LastSyncedAt)
	if err != nil {
		return false // unknown sync time: don't guess
	}
	local := synced.In(loc)
	return local.Format("2006-01-02") == s.Date && local.Hour() < partialBefore
}

type nutritionData struct {
	Page         string
	FoodPics     []foodPicture // the nine category tiles, for the camera find list (GYST-243)
	Today        HealthTodayView
	HasNutrition bool
	Week         []nutritionDay
	WeekLabel    string

	CalorieEstimateNote    string
	ProteinGapEstimateNote string
	// WeekEstimateNote is "Includes AI estimates on 3 of 7 days" (GYST-180);
	// empty when no day of the week has an estimated item.
	WeekEstimateNote string
	TargetLine       int    // target as % of chart height; 0 when no target
	WeekAvg          string // average of complete logged days before today; empty when none
	WeekLogged       int    // complete logged days before today (partial days excluded)
	WeekWithin       int
	WeekPartial      int // past days with a partial total, shown but not counted (#69)
	// Close-the-gap suggestions (#62): shown only when protein eaten and a
	// protein target are both known and eaten is below target.
	ShowGap  bool
	GapLeft  string
	GapFoods []gapFood
	HasFoods bool
	Diary    nutritionDiary
}

type gapFood struct {
	Name, Serving string
	Protein, Kcal string
	Fits          bool // kcal known and within today's budget left
	BudgetKnown   bool
}

// buildProteinGap picks up to three active foods with at least 5 g protein
// per serving, best protein per kcal first (unknown kcal last).
func buildProteinGap(data *nutritionData, foods []models.HealthFood) {
	data.HasFoods = len(foods) > 0
	var protein HealthMacroView
	for _, m := range data.Today.Nutrients {
		if m.Label == "Protein" {
			protein = m
		}
	}
	if !protein.HasBar || protein.State == "ok" || protein.Over {
		return
	}
	data.ShowGap, data.GapLeft = true, strings.TrimPrefix(protein.Remaining.Value, "−")
	budget, budgetKnown := 0.0, data.Today.Calories.HasBar && !data.Today.CaloriesOver
	if budgetKnown {
		budget, _ = strconv.ParseFloat(strings.ReplaceAll(data.Today.BudgetAbs, ",", ""), 64)
	}
	candidates := []models.HealthFood{}
	for _, f := range foods {
		if f.Active && f.ProteinG != nil && *f.ProteinG >= 5 {
			candidates = append(candidates, f)
		}
	}
	ratio := func(f models.HealthFood) float64 {
		if f.Kcal == nil || *f.Kcal <= 0 {
			return -1
		}
		return *f.ProteinG / *f.Kcal
	}
	sort.SliceStable(candidates, func(i, j int) bool { return ratio(candidates[i]) > ratio(candidates[j]) })
	for _, f := range candidates {
		if len(data.GapFoods) == 3 {
			break
		}
		g := gapFood{Name: f.Name, Serving: f.Serving, Protein: niceNumber(*f.ProteinG), BudgetKnown: budgetKnown}
		// 0 kcal is treated as unknown, as in the ordering above.
		if f.Kcal != nil && *f.Kcal > 0 {
			g.Kcal = formatThousands(*f.Kcal)
			g.Fits = budgetKnown && *f.Kcal <= budget
		}
		data.GapFoods = append(data.GapFoods, g)
	}
}

// buildNutritionWeek lays out the week from stored Apple Health snapshots
// alone, as if no food diary existed.
func buildNutritionWeek(data *nutritionData, history []models.DailyHealthSnapshot, today string, target float64, loc *time.Location) {
	days := make([]models.DayIntake, 0, len(history))
	for i := range history {
		days = append(days, services.ResolveDayIntake(history[i].Date, nil, &history[i]))
	}
	buildNutritionWeekDays(data, days, today, target, loc)
}

// buildNutritionWeekDays lays out the six days before today plus today, from
// each day's one counted intake. A day without a dietary observation is "not
// logged", never zero. The Apple Health rules apply only to Apple Health
// days: a day of recorded zeros is "nothing logged" (#69), and a past day
// whose last sync came before 20:00 is "partial" and left out of the average
// and the within-target count. A GYST diary day is partial when a logged item
// has no calories; it is never judged by the sync time.
func buildNutritionWeekDays(data *nutritionData, days []models.DayIntake, today string, target float64, loc *time.Location) {
	day, err := time.Parse("2006-01-02", today)
	if err != nil {
		return
	}
	byDate := map[string]*float64{}
	partial := map[string]bool{}
	estimatedDays := 0
	for _, in := range days {
		switch in.Source {
		case models.IntakeSourceGYST:
			// GYST-333: the chart shows calories only, so a day counts as AI
			// only when its calories include an AI amount (not protein-only).
			if in.Estimated.Kcal != nil {
				estimatedDays++
			}
			byDate[in.Date] = in.Counted.Kcal
			partial[in.Date] = in.Counted.Kcal != nil && in.Missing.Kcal > 0
		case models.IntakeSourceAppleHealth:
			s := in.Snapshot
			if s == nil || weekNothingLogged(*s) {
				continue
			}
			byDate[in.Date] = in.Counted.Kcal
			// Only a day with food can be partial; a day without stays "not logged".
			partial[in.Date] = in.Counted.Kcal != nil && in.Date != today && weekPartial(*s, loc)
		}
	}
	values := make([]*float64, 7)
	top := target
	for i := range values {
		values[i] = byDate[day.AddDate(0, 0, i-6).Format("2006-01-02")]
		if values[i] != nil {
			top = math.Max(top, *values[i])
		}
	}
	if top <= 0 {
		top = 1
	}
	top *= 1.1
	var sum float64
	data.WeekEstimateNote = estimateDaysNote(estimatedDays, len(values), "")
	data.WeekLabel = "Calories by day, oldest first:"
	for i, v := range values {
		d := day.AddDate(0, 0, i-6)
		nd := nutritionDay{Letter: d.Format("Mon")[:1], Name: d.Format("Mon Jan 2"), IsToday: i == 6, Partial: partial[d.Format("2006-01-02")]}
		shown := "not logged"
		if v != nil {
			nd.Present, nd.Value = true, formatThousands(*v)
			shown = nd.Value
			if nd.Partial {
				shown += " (partial)"
				data.WeekPartial++
			}
			nd.Height = max(2, int(math.Round(*v/top*100)))
			// Same rule as the Today card: compare at displayed precision.
			nd.Over = target > 0 && math.Round(*v) > math.Round(target)
			if i < 6 && !nd.Partial {
				data.WeekLogged++
				sum += *v
				if target > 0 && math.Round(*v) <= math.Round(target) {
					data.WeekWithin++
				}
			}
		}
		data.WeekLabel += fmt.Sprintf(" %s %s;", nd.Name, shown)
		data.Week = append(data.Week, nd)
	}
	if data.WeekLogged > 0 {
		data.WeekAvg = formatThousands(sum / float64(data.WeekLogged))
	}
	if target > 0 {
		data.TargetLine = max(1, int(math.Round(target/top*100)))
		data.WeekLabel += fmt.Sprintf(" target %s.", formatThousands(target))
	}
}

func buildNutritionData(today HealthTodayView) nutritionData {
	note := today.Estimated.Note
	if tail, ok := strings.CutPrefix(note, "Includes AI estimates:"); ok {
		note = "Today's food includes AI estimates:" + tail
	}
	data := nutritionData{Page: "health", FoodPics: allFoodPictures(), Today: today}
	// Each card's note shows only when its own value is estimated (GYST-332).
	if today.Estimated.Kcal.Present {
		data.CalorieEstimateNote = note
	}
	if today.Estimated.ProteinG.Present {
		data.ProteinGapEstimateNote = note
	}
	for _, macro := range today.Macros {
		data.HasNutrition = data.HasNutrition || macro.Consumed.Present
	}
	return data
}

func (h *Handler) nutrition(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		methodNotAllowed(w)
		return
	}
	h.renderNutrition(w, r, http.StatusOK, "")
}

// renderNutrition draws the page. A non-empty problem is shown as an error
// banner with the given status (a failed diary write re-renders with 400).
func (h *Handler) renderNutrition(w http.ResponseWriter, r *http.Request, status int, problem string) {
	today, err := h.Service.HealthToday()
	if err != nil {
		serverError(w, err)
		return
	}
	data := buildNutritionData(buildHealthTodayView(today, h.Service.Now()))
	if day, err := time.Parse("2006-01-02", today.Date); err == nil {
		history, err := h.Service.DayIntakeRange(day.AddDate(0, 0, -6).Format("2006-01-02"), today.Date)
		if err != nil {
			serverError(w, err)
			return
		}
		target := 0.0
		if today.HealthCycle != nil {
			target = today.HealthCycle.DailyCalorieTarget
		}
		buildNutritionWeekDays(&data, history, today.Date, target, h.Service.Location())
	}
	foods, err := h.Service.Repo.ListHealthFoods(false)
	if err != nil {
		serverError(w, err)
		return
	}
	buildProteinGap(&data, foods)
	if searchErr := h.fillDiary(r, &data); searchErr != "" && problem == "" {
		problem, status = searchErr, http.StatusBadRequest
	}
	data.Diary.Error = problem
	if status != http.StatusOK {
		w.WriteHeader(status)
	}
	h.render(w, "nutrition.html", data)
}
