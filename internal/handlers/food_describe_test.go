package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lifeops-tracker/internal/healthcoach"
)

const describePath = "/health/nutrition/photo/describe"

func describeDo(h *Handler, body string, hdr map[string]string) *httptest.ResponseRecorder {
	h.photoLimit = coachLimiter{} // the limiter has its own tests
	r := httptest.NewRequest(http.MethodPost, describePath, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestDescribeGuards(t *testing.T) {
	h := testHandler(t)
	rv := cameraAnalyze(t, h, testPlate)
	good := `{"name":"Test bar","notes":"chocolate protein bar","grams":50,"nonce":"` + rv.Nonce + `","idx":1}`
	h.Coach = &fakeCoach{reply: `{"kcal":200,"protein_g":20,"carbs_g":15,"fat_g":7,"fiber_g":null}`}
	if w := describeDo(h, good, map[string]string{"Origin": "https://evil.example"}); w.Code != http.StatusForbidden {
		t.Fatalf("cross-site %d", w.Code)
	}
	r := httptest.NewRequest(http.MethodGet, describePath, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET %d", w.Code)
	}
	for _, bad := range []string{
		`{"name":"","notes":"x","grams":50,"nonce":"` + rv.Nonce + `","idx":1}`,
		`{"name":"x","notes":"x","grams":0,"nonce":"` + rv.Nonce + `","idx":1}`,
		`{"name":"x","notes":"x","grams":3001,"nonce":"` + rv.Nonce + `","idx":1}`,
		`{"name":"x","notes":"` + strings.Repeat("n", 501) + `","grams":5,"nonce":"` + rv.Nonce + `","idx":1}`,
		`{"name":"x","notes":"a\u0007b","grams":5,"nonce":"` + rv.Nonce + `","idx":1}`,
		`not json`,
	} {
		if w := describeDo(h, bad, nil); w.Code != http.StatusBadRequest {
			t.Errorf("%.40s: %d", bad, w.Code)
		}
	}
	if w := describeDo(h, `{"name":"x","notes":"x","grams":5,"nonce":"nope","idx":1}`, nil); w.Code != http.StatusGone {
		t.Errorf("unknown nonce %d", w.Code)
	}
	h.Coach = nil
	if w := describeDo(h, good, nil); w.Code != http.StatusServiceUnavailable {
		t.Errorf("no provider %d", w.Code)
	}
}

func TestDescribeParsesAndRejectsBadReplies(t *testing.T) {
	h := testHandler(t)
	rv := cameraAnalyze(t, h, testPlate)
	body := `{"name":"Test bar","notes":"protein bar","grams":50,"nonce":"` + rv.Nonce + `","idx":1}`
	for reply, want := range map[string]int{
		"Sure!":                         http.StatusBadGateway,
		`{"kcal":null}`:                 http.StatusBadGateway,
		`{"kcal":-5}`:                   http.StatusBadGateway,
		`{"kcal":99999}`:                http.StatusBadGateway,
		`{"kcal":5000}`:                 http.StatusBadGateway, // not plausible for 50 g
		`text {"kcal":200,"fat_g":7} x`: http.StatusOK,
	} {
		h.Coach = &fakeCoach{reply: reply}
		if w := describeDo(h, body, nil); w.Code != want {
			t.Errorf("%q: %d %s", reply, w.Code, w.Body.String())
		}
	}
	h.Coach = &fakeCoach{err: healthcoach.ErrUnavailable}
	if w := describeDo(h, body, nil); w.Code != http.StatusBadGateway {
		t.Errorf("provider error %d", w.Code)
	}
}

func TestDescribedValueIsSavedAsAIEstimateOnlyWhenUnedited(t *testing.T) {
	h := testHandler(t)
	rv := cameraAnalyze(t, h, testPlate)
	h.Coach = &fakeCoach{reply: `{"kcal":200,"protein_g":20}`}
	if w := describeDo(h, `{"name":"Test stew","notes":"stew","grams":100,"nonce":"`+rv.Nonce+`","idx":1}`, nil); w.Code != 200 {
		t.Fatalf("describe %d %s", w.Code, w.Body.String())
	}
	body := `{"nonce":"` + rv.Nonce + `","slot":"dinner","items":[
	 {"idx":1,"name":"Test stew","grams":200,"kcal":400,"protein_g":40,"save_food":true}]}`
	if w := cameraConfirmDo(h, body, nil); w.Code != 200 {
		t.Fatalf("confirm %d %s", w.Code, w.Body.String())
	}
	items, _ := h.Service.ListDiaryItems(h.Service.TodayString())
	if len(items) != 1 || items[0].NutritionProvenance != "ai_estimate" || *items[0].Kcal != 400 {
		t.Fatalf("item %+v", items)
	}
	found, _ := h.Service.SearchCatalogueFoods(t.Context(), "test stew")
	if len(found) != 1 || found[0].DataProvenance != "ai_estimate" || *found[0].Kcal != 200 {
		t.Fatalf("saved food %+v", found)
	}
}

func TestReviewOffersAIMacrosOnlyWithoutMatchAndWithGrams(t *testing.T) {
	h := testHandler(t)
	k := gramsPtr(180)
	rv := cameraAnalyze(t, h, healthcoach.FoodPhotoResult{Items: []healthcoach.FoodPhotoItem{
		{Name: "Test bar", Role: "main", EstGrams: gramsPtr(50), Confidence: 0.9, Visible: true, EstKcal: k},
		{Name: "Test bar two", Role: "main", EstGrams: nil, Confidence: 0.9, Visible: true, EstKcal: k},
	}, Uncertainties: []string{}, Questions: []string{}})
	if rv.Items[0].AIEstMacros == nil || *rv.Items[0].AIEstMacros.Kcal != 180 {
		t.Fatalf("macros not offered: %+v", rv.Items[0])
	}
	if rv.Items[1].AIEstMacros != nil {
		t.Fatal("macros offered with no gram estimate")
	}
}
