package handlers

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// Food diary on Nutrition (Issue #216, over the #207 service). Every write
// is a POST behind the session and postGuard, answers 303 to the diary, and
// re-renders the page with 400 when the input is refused. No JavaScript:
// Undo is a form that posts to the restore route.

const diaryPage = "/health/nutrition"

type diarySlotOption struct{ Slot, Label string }

var diarySlotOrder = []diarySlotOption{
	{"breakfast", "Breakfast"}, {"lunch", "Lunch"}, {"dinner", "Dinner"}, {"snack", "Snack"},
}

type diaryItemView struct {
	ID       int64
	Name     string
	Amount   string // "120 g" or "1.5 servings"
	AmountIn string // the number alone, for the edit field
	UnitName string // "grams" or "servings"
	Kcal     string // "" when unknown
	// GYST-304: the other three values, "" when nil, and Missing names what is
	// nil ("Nutrition missing" when all four are). A nil value is never drawn as 0.
	Protein, Carbs, Fat string
	Missing             string
	// Per-value labels (GYST-180), from models.DiaryItem.Estimated, the rule the
	// day total uses: calories read "about N kcal" only while they are still the
	// estimate, and any still-estimated value shows the chip.
	AIKcal, AIAny bool
	AIChip        string
	Picture       foodPicture // GYST-243: the category icon, same as in search
}

type diaryGroupView struct {
	Label string
	Items []diaryItemView
}

type diaryResultView struct {
	Ref      string // "nf:<id>" or "hf:<id>"
	Name     string
	Detail   string // basis and calories
	Key      string // idempotency key of this rendered form
	UnitName string
	Default  string
	Picture  foodPicture
}

type nutritionDiary struct {
	itemKeys map[int64]repository.FoodKey // diary item id -> food key, for the page's one group read
	Groups   []diaryGroupView
	Count    int
	Query    string
	Searched bool
	Results  []diaryResultView
	Slots    []diarySlotOption
	Preslot  string
	Error    string
	Added    bool  // just added
	Already  bool  // repeated idempotency key
	Updated  bool  // amount changed
	Restored bool  // Undo done
	Removed  int64 // id to offer Undo for
}

// IntakeNote says which source counts for the day, in plain words.
func (v HealthTodayView) IntakeNote() string {
	switch v.IntakeSource {
	case models.IntakeSourceGYST:
		n := "from your GYST diary"
		if v.ReferenceKcal.Present {
			n += " · Apple Health " + v.ReferenceKcal.Value + " kcal, not counted"
		}
		return n
	case models.IntakeSourceAppleHealth:
		return "from Apple Health (MyFitnessPal)"
	}
	return ""
}

// PartialNote is "partial · n items without a value" for a macro with gaps.
func (m HealthMacroView) PartialNote() string {
	switch {
	case m.Gaps == 0:
		return ""
	case m.Gaps == 1:
		return "partial · 1 item without a value"
	}
	return "partial · " + strconv.Itoa(m.Gaps) + " items without a value"
}

func newDiaryKey() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// slotForHour picks the meal slot a new entry starts on.
func slotForHour(hour int) string {
	switch {
	case hour < 11:
		return "breakfast"
	case hour < 15:
		return "lunch"
	case hour < 21:
		return "dinner"
	}
	return "snack"
}

// foodUnit: a per-100 g food is logged in grams, a per-serving food in servings.
func foodUnit(f models.NutritionFood) (unit, name, def string) {
	if f.Basis == "per_100g" {
		return "g", "grams", "100"
	}
	return "serving", "servings", "1"
}

// diaryGrams formats a stored gram value for the diary line. A tiny positive
// value must not round down to "0" (that reads as "none"), so it shows "<0.1".
// nil stays empty so a missing value shows nothing.
func diaryGrams(p *float64) string {
	if p == nil {
		return ""
	}
	if *p > 0 && *p < 0.05 {
		return "<0.1"
	}
	return strconv.FormatFloat(math.Round(*p*10)/10, 'f', -1, 64)
}

func diaryAmountText(it models.DiaryItem) (shown, plain string) {
	plain = niceNumber(it.Amount)
	switch {
	case it.Unit == "g":
		return plain + " g", plain
	case it.Amount == 1:
		return "1 serving", plain
	}
	return plain + " servings", plain
}

// fillDiary loads today's diary and, for ?q=, the search results. It returns
// a message when the page cannot show them. It only reads: My foods come
// from health_foods and reach the catalogue only when one is logged.
func (h *Handler) fillDiary(r *http.Request, data *nutritionData) string {
	d := &data.Diary
	d.itemKeys = map[int64]repository.FoodKey{}
	d.Slots = diarySlotOrder
	d.Preslot = slotForHour(h.Service.Now().In(h.Service.Location()).Hour())
	q := r.URL.Query()
	d.Added, d.Already, d.Updated, d.Restored = q.Get("added") == "1", q.Get("dup") == "1", q.Get("updated") == "1", q.Get("restored") == "1"
	if id, err := strconv.ParseInt(q.Get("removed"), 10, 64); err == nil && id > 0 {
		d.Removed = id
	}
	items, err := h.Service.ListDiaryItems(h.Service.TodayString())
	if err != nil {
		return "The diary could not be loaded."
	}
	d.Count = len(items)
	// One batched read of the groups for the whole page. An item points at the
	// exact food version it was logged with, so its key is read through that id.
	var foodIDs []int64
	for _, it := range items {
		if it.FoodID != nil {
			foodIDs = append(foodIDs, *it.FoodID)
		}
	}
	keysByID := h.foodKeysByID(r.Context(), foodIDs)
	// One batch of groups for the whole page, items and search results together:
	// the deferred call runs on every return below, so no path reads twice.
	var allKeys []repository.FoodKey
	for _, k := range keysByID {
		allKeys = append(allKeys, k)
	}
	itemKey := func(it models.DiaryItem) (repository.FoodKey, bool) {
		if it.FoodID == nil {
			return repository.FoodKey{}, false
		}
		k, ok := keysByID[*it.FoodID]
		return k, ok
	}
	var resultFoods []services.FoodChoice
	defer func() {
		for _, f := range resultFoods {
			if k, ok := foodKeyOf(f.Provider, f.ProviderID); ok {
				allKeys = append(allKeys, k)
			}
		}
		pics := h.foodPictures(r.Context(), allKeys)
		for gi := range d.Groups {
			for ii := range d.Groups[gi].Items {
				if k, ok := d.itemKeys[d.Groups[gi].Items[ii].ID]; ok {
					d.Groups[gi].Items[ii].Picture = pics.of(k)
				}
			}
		}
		for i := range d.Results {
			if k, ok := foodKeyOf(resultFoods[i].Provider, resultFoods[i].ProviderID); ok {
				d.Results[i].Picture = pics.of(k)
			}
		}
	}()
	for _, slot := range diarySlotOrder {
		g := diaryGroupView{Label: slot.Label}
		for _, it := range items {
			if it.MealSlot != slot.Slot {
				continue
			}
			shown, plain := diaryAmountText(it)
			v := diaryItemView{ID: it.ID, Name: it.Name, Amount: shown, AmountIn: plain, UnitName: map[string]string{"g": "grams", "serving": "servings"}[it.Unit], Picture: otherPicture()}
			if k, ok := itemKey(it); ok {
				d.itemKeys[it.ID] = k
			}
			if it.Kcal != nil {
				v.Kcal = formatThousands(*it.Kcal)
			}
			v.Protein, v.Carbs, v.Fat = diaryGrams(it.ProteinG), diaryGrams(it.CarbsG), diaryGrams(it.FatG)
			var missing []string
			for _, f := range []struct {
				name string
				none bool
			}{{"calories", it.Kcal == nil}, {"protein", it.ProteinG == nil}, {"carbs", it.CarbsG == nil}, {"fat", it.FatG == nil}} {
				if f.none {
					missing = append(missing, f.name)
				}
			}
			switch len(missing) {
			case 0:
			case 4:
				v.Missing = "Nutrition missing"
			default:
				v.Missing = strings.Join(missing, ", ") + " missing"
			}
			est := it.Estimated()
			v.AIKcal, v.AIAny = est.Kcal, est.Any()
			if v.AIAny {
				v.AIChip = "AI estimate"
				var estimated []string
				var ownerValue bool
				for _, field := range []struct {
					name string
					ai   bool
					has  bool
				}{
					{"calories", est.Kcal, it.Kcal != nil},
					{"protein", est.ProteinG, it.ProteinG != nil},
					{"carbs", est.CarbsG, it.CarbsG != nil},
					{"fat", est.FatG, it.FatG != nil},
				} {
					if field.ai {
						estimated = append(estimated, field.name)
					} else if field.has {
						ownerValue = true
					}
				}
				if ownerValue {
					v.AIChip += ": " + strings.Join(estimated, ", ")
				}
			}
			g.Items = append(g.Items, v)
		}
		if len(g.Items) > 0 {
			d.Groups = append(d.Groups, g)
		}
	}
	d.Query = strings.TrimSpace(q.Get("q"))
	if d.Query == "" {
		return ""
	}
	if utf8.RuneCountInString(d.Query) > 80 {
		d.Query = string([]rune(d.Query)[:80])
		return "Search text must be 80 characters or fewer."
	}
	foods, err := h.Service.SearchFoods(r.Context(), d.Query)
	var invalid *services.HealthValidationError
	if errors.As(err, &invalid) {
		return invalid.Error()
	}
	if err != nil {
		return "Search failed. Try again."
	}
	d.Searched = true
	resultFoods = foods
	for _, f := range foods {
		_, name, def := foodUnit(f.NutritionFood)
		detail := "per 100 g"
		if f.Basis == "per_serving" {
			detail = "per serving"
			if f.ServingLabel != "" {
				detail = "per " + f.ServingLabel
			}
		}
		if f.Kcal != nil && f.SavedFood() && f.Estimated().Kcal {
			// An AI number is never shown as a plain figure (GYST-241, 19A F4).
			detail += " · about " + formatThousands(*f.Kcal) + " kcal"
		} else if f.Kcal != nil {
			detail += " · " + formatThousands(*f.Kcal) + " kcal"
		} else {
			detail += " · kcal unknown"
		}
		// The Canadian licence asks that the source be named, and Jay can tell a
		// database food from his own (GYST-194). Text only; the diary item keeps
		// the plain name.
		switch f.Provider {
		case "usda_fdc":
			detail += " · USDA"
		case "cnf":
			detail += " · Canadian Nutrient File"
		case "user":
			if f.SavedFood() {
				detail += " · " + foodSource(f.NutritionFood) + aiPartNote(f.NutritionFood)
			}
		}
		pic := otherPicture()
		d.Results = append(d.Results, diaryResultView{Ref: f.Ref, Name: f.Name, Detail: detail, Key: newDiaryKey(), UnitName: name, Default: def, Picture: pic})
	}
	return ""
}

func diaryActor(r *http.Request) services.DiaryActor {
	ingress, _, _ := loginClient(r)
	return services.DiaryActor{Ref: services.SessionActorRef(sessionToken(r)), Ingress: ingress, RequestID: requestIDFrom(r.Context())}
}

const amountHelp = "Amount must be a number. Use a dot or one comma for decimals, and no thousands separators."

// parseAmount reads a typed amount with the shared rule, refusing thousands
// separators so 1,000 never becomes 1.
func parseAmount(raw string) (float64, bool) { return services.ParseTypedNumber(raw, false) }

// nutritionItems routes /health/nutrition/items[/{id}[/{archive|restore}]].
func (h *Handler) nutritionItems(w http.ResponseWriter, r *http.Request, rest []string) {
	if !postGuard(w, r, "POST") {
		return
	}
	var id int64
	if len(rest) > 0 {
		var err error
		if id, err = strconv.ParseInt(rest[0], 10, 64); err != nil || id <= 0 {
			notFound(w, r)
			return
		}
	}
	if len(rest) > 2 || (len(rest) == 2 && rest[1] != "archive" && rest[1] != "restore") {
		notFound(w, r)
		return
	}
	var err error
	redirect := diaryPage + "?updated=1#diary"
	switch {
	case len(rest) == 0:
		redirect, err = h.diaryAdd(r)
	case len(rest) == 1:
		amount, ok := parseAmount(r.PostFormValue("amount"))
		if !ok {
			err = &services.HealthValidationError{Message: amountHelp}
			break
		}
		err = h.Service.UpdateDiaryItemAmount(r.Context(), diaryActor(r), id, amount)
	case rest[1] == "archive":
		err = h.Service.ArchiveDiaryItem(r.Context(), diaryActor(r), id)
		redirect = diaryPage + "?removed=" + strconv.FormatInt(id, 10) + "#diary"
	default:
		err = h.Service.RestoreDiaryItem(r.Context(), diaryActor(r), id)
		redirect = diaryPage + "?restored=1#diary"
	}
	var invalid *services.HealthValidationError
	switch {
	case err == nil:
		http.Redirect(w, r, redirect, http.StatusSeeOther)
	case errors.As(err, &invalid):
		h.diaryRefuse(w, r, invalid.Error())
	case errors.Is(err, services.ErrDiaryItemNotFound):
		h.diaryRefuse(w, r, "That entry is already removed, or Undo is no longer possible.")
	default:
		serverError(w, err)
	}
}

func (h *Handler) diaryAdd(r *http.Request) (string, error) {
	amount, ok := parseAmount(r.PostFormValue("amount"))
	if !ok {
		return "", &services.HealthValidationError{Message: amountHelp}
	}
	kind, rawID, _ := strings.Cut(r.PostFormValue("food_ref"), ":")
	id, _ := strconv.ParseInt(rawID, 10, 64)
	in := models.NewDiaryItem{IdempotencyKey: r.PostFormValue("key"), MealSlot: r.PostFormValue("slot"), Amount: amount}
	switch kind {
	case "hf": // a My foods row is always per serving
		in.HealthFoodID, in.Unit = id, "serving"
	case "nf":
		food, err := h.Service.Repo.GetNutritionFood(id)
		if err != nil {
			return "", &services.HealthValidationError{Message: "Food not found. Search again."}
		}
		in.FoodID = id
		in.Unit, _, _ = foodUnit(food)
	default:
		return "", &services.HealthValidationError{Message: "Food not found. Search again."}
	}
	res, err := h.Service.AddDiaryItem(r.Context(), diaryActor(r), in)
	if err != nil {
		return "", err
	}
	if !res.Created {
		return diaryPage + "?dup=1#diary", nil
	}
	return diaryPage + "?added=1#diary", nil
}

// diaryRefuse re-renders Nutrition with the reason and status 400. The
// search text stays so the results are still there.
func (h *Handler) diaryRefuse(w http.ResponseWriter, r *http.Request, msg string) {
	if q := strings.TrimSpace(r.PostFormValue("q")); q != "" {
		u := *r.URL
		vals := u.Query()
		vals.Set("q", q)
		u.RawQuery = vals.Encode()
		r.URL = &u
	}
	h.renderNutrition(w, r, http.StatusBadRequest, msg)
}
