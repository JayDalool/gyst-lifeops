package handlers

import (
	"fmt"
	"strings"
	"testing"
)

// GYST-241 P2: a saved AI food that reaches confirm without its link (added by
// name, or swapped with its link lost) is refused, not saved as the owner's
// numbers. A swap that keeps the link saves the food with its AI provenance.
// Red without the aiSavedFoodItem check in the confirm loop: the unlinked
// "Test ai pie" row would be written with no AI label.
func TestCameraConfirmRefusesUnlinkedAISavedFood(t *testing.T) {
	h := testHandler(t)
	ai := zFood(t, h, "photo:ai1", "Test ai pie", "ai_estimate", "ai:protein_g", zN(200, 10, 20, 6))
	rv := cameraAnalyze(t, h, testPlate)

	// Added by name, no link: refused, and nothing is written.
	body := `{"nonce":"` + rv.Nonce + `","slot":"dinner","items":[
	 {"idx":null,"name":"Test ai pie","grams":100,"kcal":200,"protein_g":10,"carbs_g":20,"fat_g":6}]}`
	if w := cameraConfirmDo(h, body, nil); w.Code != 400 || !strings.Contains(w.Body.String(), "pick this food again with Swap") {
		t.Fatalf("unlinked AI food: %d %s", w.Code, w.Body.String())
	}
	if n := diaryCount(t, h); n != 0 {
		t.Fatalf("refused save wrote %d diary items", n)
	}

	// Swapped with its link kept: saved, linked to the AI food version. A fresh
	// handler, because the review of the refused save is spent.
	h = testHandler(t)
	ai = zFood(t, h, "photo:ai1", "Test ai pie", "ai_estimate", "ai:protein_g", zN(200, 10, 20, 6))
	rv = cameraAnalyze(t, h, testPlate)
	body = fmt.Sprintf(`{"nonce":"%s","slot":"dinner","items":[
	 {"idx":null,"food_ref":"nf:%d","name":"Test ai pie","grams":100,"kcal":200,"protein_g":10,"carbs_g":20,"fat_g":6}]}`, rv.Nonce, ai.ID)
	if w := cameraConfirmDo(h, body, nil); w.Code != 200 {
		t.Fatalf("linked AI food: %d %s", w.Code, w.Body.String())
	}
	items := liveItems(t, h)
	if len(items) != 1 || items[0].FoodID == nil || items[0].NutritionProvenance == "user" {
		t.Fatalf("linked AI food saved without its link or label: %+v", items)
	}
}
