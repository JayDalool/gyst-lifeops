package handlers

import (
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-349: the My foods list reads a stored 0.04 g as "<0.1 g", like the
// diary, so it never looks like zero; a stored 0 stays "0 g". Fictional values.
func TestMyFoodsListShowsSmallGramsLikeTheDiary(t *testing.T) {
	h := testHandler(t)
	small, zero, mid := 0.04, 0.0, 12.34
	for _, f := range []models.HealthFood{
		{Name: "Test small", ProteinG: &small, Active: true},
		{Name: "Test zero", ProteinG: &zero, Active: true},
		{Name: "Test mid", ProteinG: &mid, Active: true},
	} {
		f := f
		if err := h.Service.Repo.CreateHealthFood(&f); err != nil {
			t.Fatal(err)
		}
	}
	page := estGetPage(t, h, "/health/foods")
	for _, want := range []string{"&lt;0.1 g protein", "· 0 g protein", "· 12.3 g protein"} {
		if !strings.Contains(page, want) {
			t.Errorf("My foods list lacks %q", want)
		}
	}
	if strings.Contains(page, "0.0 g protein") {
		t.Error("a stored 0.04 still reads as 0.0 g")
	}
}
