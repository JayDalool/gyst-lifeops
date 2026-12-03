package handlers

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/healthcoach"
)

// GYST-241 c8: with no saved food in the table the pages are the pages the
// base build drew. The goldens in testdata/no_saved_food were written by this
// same test on master at 04f2a4b (the base of GYST-241), before any change of
// this ticket, so a drift here means a page changed without a saved food.
// Only strings that differ on every run are masked (R5, RULES 2.2): the random
// diary keys and nonces, dates, and the script pin that this ticket moves from
// cam-9 to cam-10 on purpose. Nothing else is loosened. Fictional values.
//
// To write the goldens: GOLDEN_WRITE=1 go test -run TestNoSavedFoodPagesMatchBase

var (
	goldenKey   = regexp.MustCompile(`name="key" value="[0-9a-f]{32}"`)
	goldenHex   = regexp.MustCompile(`"nonce":"[0-9a-f]{32}"`)
	goldenDate  = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)
	goldenPin   = regexp.MustCompile(`\?v=cam-\d+`)
	goldenSpace = regexp.MustCompile(`[ \t]+\n`)
)

func goldenMask(s string) string {
	s = goldenKey.ReplaceAllString(s, `name="key" value="KEY"`)
	s = goldenHex.ReplaceAllString(s, `"nonce":"NONCE"`)
	s = goldenDate.ReplaceAllString(s, "DATE")
	s = goldenPin.ReplaceAllString(s, "?v=cam-PIN")
	return goldenSpace.ReplaceAllString(s, "\n")
}

func TestNoSavedFoodPagesMatchBase(t *testing.T) {
	h := testHandler(t)
	// Noon, so the default meal slot never depends on the hour the suite runs.
	loc := h.Service.Location()
	noon := time.Date(2026, 12, 2, 12, 0, 0, 0, loc)
	h.Service.Clock = clock.Clock{Now: func() time.Time { return noon }, Loc: loc}
	itemsAddFood(t, h, "Test bean chili", gramsPtr(300))
	itemsAddFood(t, h, "Test chili sauce", gramsPtr(80))
	seedDatabaseFood(t, h, "usda_fdc", "1", "Test chili, nfs", 120)
	seedDatabaseFood(t, h, "cnf", "2", "Test chili powder", 280)
	got := map[string]string{}
	get := func(path string) string {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, path, nil))
		if r.Code != 200 {
			t.Fatalf("GET %s: %d", path, r.Code)
		}
		return r.Body.String()
	}
	got["my_foods"] = get("/health/foods")
	got["diary_search"] = get("/health/nutrition?q=chili")
	got["swap_add_json"] = foodsPost(h, `{"q":"chili"}`, nil).Body.String()
	h.photoLimit = coachLimiter{}
	h.Coach = &fakeVision{result: healthcoach.FoodPhotoResult{Items: []healthcoach.FoodPhotoItem{
		{Name: "test chili, nfs", Role: "main", EstGrams: gramsPtr(200), Confidence: 0.9, Visible: true},
		{Name: "test stew", Role: "side", EstGrams: gramsPtr(150), Confidence: 0.8, Visible: true, Est: &healthcoach.FoodEstimate{Kcal: 300, ProteinG: 15, CarbsG: 30, FatG: 9}},
	}, Uncertainties: []string{}, Questions: []string{}}}
	w := doPhoto(h, photoReq(t, "photo", testJPEG(t), nil))
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	got["photo_review_json"] = w.Body.String()

	dir := filepath.Join("testdata", "no_saved_food")
	for name, raw := range got {
		masked := goldenMask(raw)
		file := filepath.Join(dir, name+".golden")
		if os.Getenv("GOLDEN_WRITE") != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(masked), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if string(want) != masked {
			t.Errorf("%s differs from the base build's page (first difference at byte %d)", name, firstDiff(string(want), masked))
		}
	}
}

func firstDiff(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

var _ = strings.TrimSpace
