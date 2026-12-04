package handlers

import (
	"context"
	"testing"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/services"
)

// c7 on the stale-version link path: the review shows a food at full
// precision, the food is renamed (a new version) while it is open, and the save
// still stores 0.1, from the version the review showed. Red without the rounding.
func TestStaleSavedFoodLinkStillRounds(t *testing.T) {
	h := testHandler(t)
	f := zFood(t, h, "photo:aa", "Test goulash", "ai_estimate", zAllMask, models.Nutrients{Kcal: gramsPtr(133.33333333333334), ProteinG: gramsPtr(0.04), CarbsG: gramsPtr(20)})
	rv := zReview(t, h, zStew("test goulash"))
	in := services.SavedFoodFormOf(f)
	in.Name = "Test goulash two"
	if _, err := h.Service.EditSavedFood(context.Background(), services.DiaryActor{}, f.ID, in); err != nil {
		t.Fatal(err)
	}
	body := zConfirmBody(rv.Nonce, rv.Items[0].Match.Ref, "Test goulash", 100, models.Nutrients{Kcal: gramsPtr(133.3), ProteinG: gramsPtr(0), CarbsG: gramsPtr(20)})
	if w := cameraConfirmDo(h, body, nil); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	it := liveItems(t, h)[0]
	if *it.Kcal != 133.3 || *it.ProteinG != 0 || it.FatG != nil || *it.FoodVersion != 1 {
		t.Fatalf("stored %v %v fat %v version %d", *it.Kcal, *it.ProteinG, it.FatG, *it.FoodVersion)
	}
}
