package services

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
)

// Editing a saved food (GYST-241, part A of GYST-236). A saved food is the
// owner's own catalogue row made from a photo review. The edit page is its own
// form and parser: the My foods one (ParseHealthFood) turns "1,000" into 1 and
// rounds to 0.1, which would silently rewrite the AI's full-precision numbers.

// ErrSavedFoodMoved is returned when the posted page is out of date (409).
var ErrSavedFoodMoved = repository.ErrSavedFoodMoved

const (
	// savedKcalMax and savedMacroMax bound a value the owner types. An AI value
	// the owner leaves alone is not held to them: the photo rule lets through up
	// to 9 kcal per gram plus one, which is above 900 per 100 g in a small portion.
	savedKcalMax  = 900
	savedMacroMax = 100
	// savedMacroSumMax is the per-100 g ceiling of the photo rule (grams +
	// min(1, grams/10) is 110 per 100 g at 10 g or less), so untouched AI values
	// always pass. It applies to the final values.
	savedMacroSumMax = 110
	// savedSumEpsilon: m*100/g lands at 110.00000000000001 for some 0.1 g steps,
	// and such a food would fail every edit, a rename or Inactive included.
	savedSumEpsilon = 1e-9
)

// SavedFoodForm is the edit page's form, as text.
type SavedFoodForm struct {
	ID, Version string // the row the page was drawn from
	WasActive   string // the Status as drawn, "1" or "0"
	Name        string
	Kcal        string
	Protein     string
	Carbs       string
	Fat         string
	Fibre       string
	Active      string // the Status the owner chose, "1" or "0"
}

func savedNumber(v *float64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatFloat(*v, 'f', -1, 64)
}

func statusText(archived bool) string {
	if archived {
		return "0"
	}
	return "1"
}

// SavedFoodFormOf draws the form for a row: every value at full precision so
// posting it back unchanged writes nothing.
func SavedFoodFormOf(f models.NutritionFood) SavedFoodForm {
	st := statusText(f.ArchivedAt != "")
	return SavedFoodForm{
		ID: strconv.FormatInt(f.ID, 10), Version: strconv.FormatInt(f.Version, 10), WasActive: st, Active: st,
		Name: f.Name, Kcal: savedNumber(f.Kcal), Protein: savedNumber(f.ProteinG), Carbs: savedNumber(f.CarbsG),
		Fat: savedNumber(f.FatG), Fibre: savedNumber(f.FiberG),
	}
}

// savedFoodName is the shared name rule: the camera's (1 to 120 characters, no
// control characters) plus no format characters, which hide text.
func savedFoodName(raw string) (name, normalized string, err error) {
	name = strings.Join(strings.Fields(raw), " ")
	bad := name == "" || utf8.RuneCountInString(name) > 120 ||
		strings.IndexFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) >= 0
	if bad {
		return "", "", healthInvalid("name must be 1 to 120 characters")
	}
	return name, NormalizeFoodName(name), nil
}

// savedValue reads one posted value against the stored one. unchanged means
// the same text or the same number, so a value the owner did not touch keeps
// its exact stored number and its AI label (GYST-236 N2).
func savedValue(label, raw string, stored *float64) (v *float64, changed bool, err error) {
	text := strings.TrimSpace(raw)
	if text == savedNumber(stored) {
		return stored, false, nil
	}
	if text == "" {
		return nil, true, nil
	}
	n, ok := ParseTypedNumber(text, false)
	if !ok || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
		return nil, false, healthInvalid(label + " must be a number of 0 or more, with a dot or one comma for decimals")
	}
	if stored != nil && n == *stored {
		return stored, false, nil
	}
	return &n, true, nil
}

// EditSavedFood applies the owner's edit of the saved food whose row id is in
// the URL. The posted hidden id, version and Status must be that row as the
// page drew it; anything else is ErrSavedFoodMoved (409) and nothing is
// written. A value the owner changed is theirs and leaves the AI mask; one left
// alone keeps its label. The audit rows are written after the commit.
func (s *Service) EditSavedFood(ctx context.Context, actor DiaryActor, urlID int64, in SavedFoodForm) (models.NutritionFood, error) {
	row, err := s.Repo.GetSavedFood(urlID)
	if err != nil {
		return row, err
	}
	// The URL id decides the food; a hidden id or version of another food, or of
	// an older version of this one, is a moved page (GYST-241 R3).
	id, e1 := strconv.ParseInt(strings.TrimSpace(in.ID), 10, 64)
	ver, e2 := strconv.ParseInt(strings.TrimSpace(in.Version), 10, 64)
	if row.SupersededAt != "" || e1 != nil || e2 != nil || id != row.ID || ver != row.Version ||
		strings.TrimSpace(in.WasActive) != statusText(row.ArchivedAt != "") {
		return row, ErrSavedFoodMoved
	}
	name, normalized, err := savedFoodName(in.Name)
	if err != nil {
		return row, err
	}
	var next models.Nutrients
	var changed [5]bool
	for i, p := range []struct {
		label, raw string
		stored     *float64
		dst        **float64
	}{
		{"Calories", in.Kcal, row.Kcal, &next.Kcal},
		{"Protein", in.Protein, row.ProteinG, &next.ProteinG},
		{"Carbs", in.Carbs, row.CarbsG, &next.CarbsG},
		{"Fat", in.Fat, row.FatG, &next.FatG},
		{"Fibre", in.Fibre, row.FiberG, &next.FiberG},
	} {
		v, ch, err := savedValue(p.label, p.raw, p.stored)
		if err != nil {
			return row, err
		}
		*p.dst, changed[i] = v, ch
		max := float64(savedMacroMax)
		if i == 0 {
			max = savedKcalMax
		}
		if ch && v != nil && *v > max {
			return row, healthInvalid(p.label + " per 100 g is more than " + strconv.FormatFloat(max, 'f', -1, 64))
		}
	}
	if !next.Any() {
		return row, healthInvalid("keep at least one value")
	}
	sum := 0.0
	for _, v := range []*float64{next.ProteinG, next.CarbsG, next.FatG} {
		if v != nil {
			sum += *v
		}
	}
	if sum > savedMacroSumMax+savedSumEpsilon {
		return row, healthInvalid("protein, carbs and fat together are more than 110 g per 100 g")
	}
	var archived bool
	switch strings.TrimSpace(in.Active) {
	case "1":
	case "0":
		archived = true
	default:
		return row, healthInvalid("choose Active or Inactive")
	}
	// A value the owner changed is theirs; one left alone keeps the AI label it had.
	old := row.Estimated()
	left := models.EstimatedValues{
		Kcal: old.Kcal && !changed[0] && next.Kcal != nil, ProteinG: old.ProteinG && !changed[1] && next.ProteinG != nil,
		CarbsG: old.CarbsG && !changed[2] && next.CarbsG != nil, FatG: old.FatG && !changed[3] && next.FatG != nil,
	}
	provenance := "user"
	if left.Any() {
		provenance = models.NutritionProvenanceAIEstimate
	}
	renamed := name != row.Name
	w := repository.SavedFoodWrite{
		ID: row.ID, Version: row.Version, WasArchived: row.ArchivedAt != "",
		Name: name, NormalizedName: normalized, Nutrients: next,
		Provenance: provenance, Mask: models.FoodAIMask(left), Archived: archived,
		NewVersion: renamed || changed[0] || changed[1] || changed[2] || changed[3] || changed[4],
		CheckName:  renamed || (row.ArchivedAt != "" && !archived),
	}
	// Inactive deletes the photo inside UpdateSavedFood; remember whether one
	// existed so the removal is audited like a tapped Remove (GYST-245).
	hadPhoto := false
	if archived && !w.WasArchived {
		k := repository.FoodKey{Provider: row.Provider, ProviderID: row.ProviderID}
		if v, perr := s.Repo.FoodPhotoVersions(ctx, []repository.FoodKey{k}); perr == nil {
			_, hadPhoto = v[k]
		}
	}
	out, err := s.Repo.UpdateSavedFood(ctx, w, clock.FormatInstant(s.Now()))
	switch {
	case errors.Is(err, repository.ErrSavedFoodNameTaken):
		return row, healthInvalid("another food already has that name")
	case err != nil:
		return row, err
	}
	// Fixed words only, never a name or a value (GYST-236 B12). Both rows are
	// written when one post changes the values and the Status (GYST-241 R7); the
	// target is the row that is current after the write.
	target := "food:" + strconv.FormatInt(out.ID, 10)
	if w.NewVersion {
		s.auditDiary(ctx, actor, AuditActionNutritionFoodUpdate, target, "saved food changed")
	}
	if hadPhoto && err == nil {
		s.auditDiary(ctx, actor, AuditActionNutritionFoodPhotoRemove, "saved_food", "photo removed: made inactive")
	}
	if archived != w.WasArchived {
		detail := "saved food made active"
		if archived {
			detail = "saved food made inactive"
		}
		s.auditDiary(ctx, actor, AuditActionNutritionFoodArchive, target, detail)
	}
	return out, nil
}

// SavedFoodForPage is the saved food the GET page draws: the current row only.
// Any other row, or an old version, is sql.ErrNoRows (404).
func (s *Service) SavedFoodForPage(id int64) (models.NutritionFood, error) {
	f, err := s.Repo.GetSavedFood(id)
	if err == nil && f.SupersededAt != "" {
		return f, sql.ErrNoRows
	}
	return f, err
}
