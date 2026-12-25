package handlers

import (
	"net/url"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-344: a stored value above 0 must not display as "0 g". Fictional values.

func TestDiaryGramsTable(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	for _, c := range []struct {
		in   *float64
		want string
	}{
		{nil, ""}, {f(0.04), "<0.1"}, {f(0.049), "<0.1"}, {f(0.05), "0.1"},
		{f(1.25), "1.3"}, {f(12), "12"}, {f(0), "0"},
	} {
		if got := diaryGrams(c.in); got != c.want {
			t.Errorf("diaryGrams(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestDiaryShowsTinyGramsNotZero(t *testing.T) {
	h := testHandler(t)
	food := models.HealthFood{Name: "Test tiny pudding", Serving: "1 cup", Kcal: viewFloat(100), ProteinG: viewFloat(0.04), CarbsG: viewFloat(5), FatG: viewFloat(1.25), Active: true}
	if err := h.Service.Repo.CreateHealthFood(&food); err != nil {
		t.Fatal(err)
	}
	_, foodID, key := itemsSearch(t, h, "tiny pudding")
	form := url.Values{"food_ref": {foodID}, "key": {key}, "amount": {"1"}, "slot": {"dinner"}}
	itemsDo(h, "POST", "/health/nutrition/items", form, nil)
	page := itemsDo(h, "GET", "/health/nutrition", nil, nil).Body.String()
	if !strings.Contains(page, "&lt;0.1 g protein") || !strings.Contains(page, "1.3 g fat") || strings.Contains(page, " 0 g protein") {
		t.Fatalf("diary line wrong: %s", page)
	}
}
