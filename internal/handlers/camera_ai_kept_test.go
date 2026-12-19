package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/services"
)

// GYST-195 B1: through the real confirm route, only the exact script marker
// stores the per-value decision, and the marker never carries a value.
func TestCameraConfirmMarkerGatesTheDecision(t *testing.T) {
	if services.CameraReviewScript != "review-1" {
		t.Fatal("food-camera.js posts review-1; keep the constant and the script together")
	}
	for _, c := range []struct {
		name, marker string
		want         [4]int
	}{
		{"correct marker", `,"script":"review-1"`, [4]int{0, 1, -1, -1}},
		{"missing marker", ``, [4]int{-1, -1, -1, -1}},
		{"wrong marker", `,"script":"review-2"`, [4]int{-1, -1, -1, -1}},
		{"marker with a value-shaped body", `,"script":"review-1","ai_kept_kcal":1`, [4]int{0, 1, -1, -1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := testHandler(t)
			nonce := h.camera.issueWithNutrition("", []*float64{gramsPtr(100)},
				[]*models.Nutrients{{Kcal: gramsPtr(1000), ProteinG: gramsPtr(40)}}, h.Service.Now())
			body := `{"nonce":"` + nonce + `","slot":"dinner"` + c.marker +
				`,"items":[{"idx":0,"name":"Test stew","grams":50.04,"kcal":500,"protein_g":20}]}`
			r := httptest.NewRequest(http.MethodPost, confirmPath, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			items, err := h.Service.ListDiaryItems(h.Service.TodayString())
			if err != nil || len(items) != 1 {
				t.Fatalf("items %d, %v", len(items), err)
			}
			k := items[0].AIKept
			kv := func(p *int64) int {
				if p == nil {
					return -1
				}
				return int(*p)
			}
			if got := [4]int{kv(k.Kcal), kv(k.ProteinG), kv(k.CarbsG), kv(k.FatG)}; got != c.want {
				t.Fatalf("kept %v want %v", got, c.want)
			}
			if kcal := items[0].Estimated().Kcal; kcal != (c.want[0] != 0) {
				t.Fatalf("kcal label %v with kept %v", kcal, c.want)
			}
		})
	}
}
