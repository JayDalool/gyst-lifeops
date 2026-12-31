package handlers

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// The edit page of a saved food, /health/foods/saved/{id} (GYST-241, part A of
// GYST-236). It has its own form and parser and never uses the My foods one:
// that one rounds to 0.1 and would rewrite an AI number the owner did not touch.

type savedFoodData struct {
	Page   string
	FoodID int64
	Form   services.SavedFoodForm
	// AI says which of the four values the AI still gave (one rule, models.FoodEstimated).
	AI    models.EstimatedValues
	Error string
}

// savedFoodRow is one line of the "Saved from photos" list.
type savedFoodRow struct {
	ID     int64
	Name   string
	Meta   string
	Active bool
	// Picture is filled by the page's one foodPictures call from key.
	Picture foodPicture
	key     repository.FoodKey
	hasKey  bool
}

// savedFoodRows reads the list. The label comes from the same rule as every
// other surface (foodSource, models.FoodEstimated), never from a second copy.
func (h *Handler) savedFoodRows() ([]savedFoodRow, error) {
	foods, err := h.Service.Repo.ListSavedFoods()
	if err != nil {
		return nil, err
	}
	var out []savedFoodRow
	for _, f := range foods {
		meta := "per 100 g"
		switch {
		case f.Kcal == nil:
			meta += " · kcal unknown"
		case f.Estimated().Kcal:
			meta += " · about " + formatThousands(*f.Kcal) + " kcal"
		default:
			meta += " · " + formatThousands(*f.Kcal) + " kcal"
		}
		meta += " · " + foodSource(f) + aiPartNote(f)
		if f.ArchivedAt != "" {
			meta += " · inactive"
		}
		row := savedFoodRow{ID: f.ID, Name: f.Name, Meta: meta, Active: f.ArchivedAt == "", Picture: otherPicture()}
		row.key, row.hasKey = foodKeyOf(f.Provider, f.ProviderID)
		out = append(out, row)
	}
	return out, nil
}

func (h *Handler) healthSavedFood(w http.ResponseWriter, r *http.Request, rawID string) {
	if !postGuard(w, r, "GET, POST") {
		return
	}
	id, ok := parseID(rawID)
	if !ok {
		notFound(w, r)
		return
	}
	var row models.NutritionFood
	var err error
	// The row the owner sees now: the page's own row, or its current version
	// when the page's row was superseded (GYST-241 P3).
	current := func() (models.NutritionFood, error) {
		if row.SupersededAt == "" {
			return row, nil
		}
		return h.Service.Repo.CurrentSavedFood(id)
	}
	if r.Method == http.MethodPost {
		// A post to an old version of the food is a stale tab (409), not a 404.
		row, err = h.Service.Repo.GetSavedFood(id)
	} else {
		row, err = h.Service.Repo.GetSavedFood(id)
		// A reload of an old version goes to the current one, not a dead end.
		if err == nil && row.SupersededAt != "" {
			cur, cerr := h.Service.Repo.CurrentSavedFood(id)
			if cerr != nil {
				notFound(w, r)
				return
			}
			http.Redirect(w, r, "/health/foods/saved/"+strconv.FormatInt(cur.ID, 10), http.StatusSeeOther)
			return
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		notFound(w, r)
		return
	} else if err != nil {
		serverError(w, err)
		return
	}
	data := savedFoodData{Page: "health", FoodID: id, Form: services.SavedFoodFormOf(row), AI: row.Estimated()}
	if r.Method == http.MethodPost {
		in := services.SavedFoodForm{
			ID: r.PostFormValue("id"), Version: r.PostFormValue("version"), WasActive: r.PostFormValue("was_active"),
			Name: r.PostFormValue("name"), Kcal: r.PostFormValue("kcal"), Protein: r.PostFormValue("protein"),
			Carbs: r.PostFormValue("carbs"), Fat: r.PostFormValue("fat"), Fibre: r.PostFormValue("fibre"), Active: r.PostFormValue("active"),
		}
		_, err := h.Service.EditSavedFood(r.Context(), diaryActor(r), id, in)
		var invalid *services.HealthValidationError
		switch {
		case err == nil:
			http.Redirect(w, r, "/health/foods", http.StatusSeeOther)
			return
		case errors.Is(err, sql.ErrNoRows):
			notFound(w, r)
			return
		case errors.Is(err, services.ErrSavedFoodMoved):
			// The typed text and the old id and version stay, so posting this page
			// again is refused again and the owner can copy what they typed.
			data.Form, data.Error = in, "This food was changed in another tab or window. Nothing was saved. Reload the page to see its current values."
			data.AI = h.aiLabelsAfterTyping(current, in)
			h.renderStatus(w, http.StatusConflict, "health_food_saved.html", data)
			return
		case errors.As(err, &invalid):
			data.Form, data.Error = in, invalid.Error()
			data.AI = h.aiLabelsAfterTyping(current, in)
			h.renderStatus(w, http.StatusBadRequest, "health_food_saved.html", data)
			return
		default:
			serverError(w, err)
			return
		}
	}
	h.render(w, "health_food_saved.html", data)
}

// aiLabelsAfterTyping keeps the AI label only on the values the owner did not
// change from the row they are judged against (the current version, or the
// page's own row when it is current). A value typed differently has become the
// owner's, so its label goes; the label never follows the stored row alone
// (GYST-241 P3).
func (h *Handler) aiLabelsAfterTyping(current func() (models.NutritionFood, error), in services.SavedFoodForm) models.EstimatedValues {
	row, err := current()
	if err != nil {
		return models.EstimatedValues{}
	}
	stored := services.SavedFoodFormOf(row)
	ai := row.Estimated()
	if in.Kcal != stored.Kcal {
		ai.Kcal = false
	}
	if in.Protein != stored.Protein {
		ai.ProteinG = false
	}
	if in.Carbs != stored.Carbs {
		ai.CarbsG = false
	}
	if in.Fat != stored.Fat {
		ai.FatG = false
	}
	return ai
}
