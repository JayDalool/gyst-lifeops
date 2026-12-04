package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/services"
)

// GYST-241 c5: the edit page of a saved food, over HTTP. Fictional values.

func savedURL(id int64) string { return fmt.Sprintf("/health/foods/saved/%d", id) }

// savedForm is what the page's own form posts, built from the page the server
// drew, so a change in the page's field names is caught here.
func savedForm(t *testing.T, h *Handler, id int64) url.Values {
	t.Helper()
	body := estGetPage(t, h, savedURL(id))
	v := url.Values{}
	for _, m := range regexp.MustCompile(`<input type="hidden" name="(\w+)" value="([^"]*)">`).FindAllStringSubmatch(body, -1) {
		v.Set(m[1], m[2])
	}
	for _, m := range regexp.MustCompile(`<input name="(\w+)"[^>]*? value="([^"]*)"`).FindAllStringSubmatch(body, -1) {
		v.Set(m[1], m[2])
	}
	v.Set("active", map[bool]string{true: "1", false: "0"}[strings.Contains(body, `<option value="1" selected>`)])
	return v
}

// savedRows counts every version of a saved food by reading the first 200 ids:
// a refused or empty edit must add none.
func savedRows(t *testing.T, h *Handler, providerID string) int {
	t.Helper()
	n := 0
	for id := int64(1); id <= 200; id++ {
		if f, err := h.Service.Repo.GetSavedFood(id); err == nil && f.ProviderID == providerID {
			n++
		}
	}
	return n
}

func auditCount(t *testing.T, h *Handler) int {
	t.Helper()
	ev, err := h.Service.Repo.RecentAuditEvents(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range ev {
		if strings.HasPrefix(e.Action, "nutrition.food.") {
			n++
		}
	}
	return n
}

// Only the owner's photo foods open: a database food, a My foods mirror, an old
// version, an unknown id and a non-number are all 404, on GET and on POST.
func TestSavedFoodPageOnlyOpensPhotoFoods(t *testing.T) {
	h := testHandler(t)
	seedDatabaseFood(t, h, "usda_fdc", "1", "Test banana", 89)
	seedDatabaseFood(t, h, "cnf", "2", "Test cnf banana", 90)
	mirror := zFood(t, h, "health_food:3", "Test mirror", "user", "", zN(1, 1, 1, 1))
	f := zFood(t, h, "photo:aa", "Test goulash", "ai_estimate", zAllMask, zN(200, 10, 20, 6))
	in := services.SavedFoodFormOf(f)
	in.Kcal = "210"
	next, err := h.Service.EditSavedFood(context.Background(), services.DiaryActor{}, f.ID, in)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, n := range []string{"Test banana", "Test cnf banana"} {
		got, _ := h.Service.Repo.SearchNutritionFoods(strings.ToLower(n), 5)
		ids = append(ids, fmt.Sprint(got[0].ID))
	}
	ids = append(ids, fmt.Sprint(mirror.ID), "99999", "abc", "0", "-1", "1.5")
	for _, id := range ids {
		if rec := itemsDo(h, "GET", "/health/foods/saved/"+id, nil, nil); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d", id, rec.Code)
		}
		if rec := itemsDo(h, "POST", "/health/foods/saved/"+id, url.Values{"name": {"x"}}, nil); rec.Code != http.StatusNotFound {
			t.Errorf("POST %s: %d", id, rec.Code)
		}
	}
	// A reload of the old version goes to the current one (GYST-241 P3), and a
	// stale tab posting to it is told so (409).
	cur, err := h.Service.Repo.CurrentSavedFood(f.ID)
	if err != nil {
		t.Fatalf("current version: %v", err)
	}
	if rec := itemsDo(h, "GET", savedURL(f.ID), nil, nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != savedURL(cur.ID) {
		t.Errorf("GET of an old version: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	old := services.SavedFoodFormOf(f)
	old.Kcal = "999"
	form := url.Values{"id": {old.ID}, "version": {old.Version}, "was_active": {old.WasActive}, "name": {old.Name}, "kcal": {old.Kcal}, "active": {"1"}}
	if rec := itemsDo(h, "POST", savedURL(f.ID), form, nil); rec.Code != http.StatusConflict {
		t.Errorf("POST of an old version: %d", rec.Code)
	}
	if rec := itemsDo(h, "GET", savedURL(next.ID), nil, nil); rec.Code != http.StatusOK {
		t.Errorf("GET of the current version: %d", rec.Code)
	}
	if got, _ := h.Service.Repo.GetSavedFood(next.ID); *got.Kcal != 210 {
		t.Error("a refused post changed the food")
	}
}

// A saved food whose id equals a My food's id leaves that My food alone: the
// two edit pages are different tables and different routes.
func TestSavedFoodEditLeavesMyFoodWithTheSameIDAlone(t *testing.T) {
	h := testHandler(t)
	mine := models.HealthFood{Name: "Test shake", Serving: "1 scoop", Kcal: gramsPtr(120), Active: true}
	if err := h.Service.Repo.CreateHealthFood(&mine); err != nil {
		t.Fatal(err)
	}
	f := zFood(t, h, "photo:aa", "Test goulash", "ai_estimate", zAllMask, zN(200, 10, 20, 6))
	if f.ID != mine.ID {
		t.Skipf("ids differ (%d, %d)", f.ID, mine.ID)
	}
	form := savedForm(t, h, f.ID)
	form.Set("kcal", "250")
	if rec := itemsDo(h, "POST", savedURL(f.ID), form, nil); rec.Code != http.StatusSeeOther {
		t.Fatal(rec.Code)
	}
	got, err := h.Service.Repo.GetHealthFood(mine.ID)
	if err != nil || got.Name != "Test shake" || *got.Kcal != 120 || got.Serving != "1 scoop" {
		t.Fatalf("the My food changed: %+v %v", got, err)
	}
}

// R4: the value boxes are text with inputmode decimal and never a number box,
// which would block or rewrite 133.33333333333334 so an unchanged Save stored
// another number. The browser run is in the PR; this pins the markup.
func TestSavedFoodPageValuesAreTextBoxes(t *testing.T) {
	h := testHandler(t)
	f := zFood(t, h, "photo:aa", "Test goulash", "ai_estimate", zAllMask, models.Nutrients{Kcal: gramsPtr(133.33333333333334), ProteinG: gramsPtr(0.04)})
	body := estGetPage(t, h, savedURL(f.ID))
	if strings.Contains(body, `type="number"`) {
		t.Error("a number box on the saved food page")
	}
	for _, name := range []string{"kcal", "protein", "carbs", "fat", "fibre"} {
		if !strings.Contains(body, `name="`+name+`" type="text" inputmode="decimal"`) {
			t.Errorf("%s is not a text box with inputmode decimal", name)
		}
	}
	for _, w := range []string{`value="133.33333333333334"`, `value="0.04"`, `name="id" value="`, `name="version" value="1"`, `name="was_active" value="1"`, "Calories (AI estimate)", "Protein (g) (AI estimate)"} {
		if !strings.Contains(body, w) {
			t.Errorf("page lacks %s", w)
		}
	}
	if strings.Contains(body, "Serving") || strings.Contains(body, "Notes") {
		t.Error("the page has My foods fields")
	}
}

// The page posted back untouched, as a browser sends it, writes nothing.
func TestSavedFoodUnchangedPostWritesNothing(t *testing.T) {
	h := testHandler(t)
	f := zFood(t, h, "photo:aa", "Test goulash", "ai_estimate", "ai:kcal,protein_g", models.Nutrients{Kcal: gramsPtr(133.33333333333334), ProteinG: gramsPtr(0.04), FatG: gramsPtr(6)})
	form := savedForm(t, h, f.ID)
	if rec := itemsDo(h, "POST", savedURL(f.ID), form, nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("%d", rec.Code)
	}
	if savedRows(t, h, "photo:aa") != 1 || auditCount(t, h) != 0 {
		t.Fatal("an untouched post wrote a row or an audit entry")
	}
	form.Set("protein", "0.040")
	if rec := itemsDo(h, "POST", savedURL(f.ID), form, nil); rec.Code != http.StatusSeeOther || savedRows(t, h, "photo:aa") != 1 {
		t.Fatalf("0.040 for 0.04: %d", rec.Code)
	}
}

// 400 and 409 draw the page again with what was typed and the old id and
// version, so a second post of the 409 page is refused again; and nothing is written.
func TestSavedFoodErrorPagesKeepTypedTextAndOldVersion(t *testing.T) {
	h := testHandler(t)
	f := zFood(t, h, "photo:aa", "Test goulash", "ai_estimate", zAllMask, zN(200, 10, 20, 6))
	stale := savedForm(t, h, f.ID)
	// 400: a bad value keeps the text.
	bad := savedForm(t, h, f.ID)
	bad.Set("kcal", "1,000")
	bad.Set("name", "Typed name")
	rec := itemsDo(h, "POST", savedURL(f.ID), bad, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `value="1,000"`) || !strings.Contains(rec.Body.String(), `value="Typed name"`) ||
		!strings.Contains(rec.Body.String(), `name="version" value="1"`) {
		t.Fatalf("400 page: %d", rec.Code)
	}
	// 409: another tab saved first.
	other := savedForm(t, h, f.ID)
	other.Set("kcal", "210")
	if rec := itemsDo(h, "POST", savedURL(f.ID), other, nil); rec.Code != http.StatusSeeOther {
		t.Fatal(rec.Code)
	}
	stale.Set("kcal", "333")
	rec = itemsDo(h, "POST", savedURL(f.ID), stale, nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `value="333"`) || !strings.Contains(rec.Body.String(), `name="version" value="1"`) {
		t.Fatalf("409 page: %d", rec.Code)
	}
	// Posting the 409 page again is refused again.
	again := stale
	if rec := itemsDo(h, "POST", savedURL(f.ID), again, nil); rec.Code != http.StatusConflict {
		t.Fatalf("second post of the 409 page: %d", rec.Code)
	}
	if got := current(t, h, "photo:aa"); *got.Kcal != 210 || savedRows(t, h, "photo:aa") != 2 {
		t.Fatalf("a refused post wrote: kcal %v rows %d", *got.Kcal, savedRows(t, h, "photo:aa"))
	}
}

func current(t *testing.T, h *Handler, providerID string) models.NutritionFood {
	t.Helper()
	all, _ := h.Service.Repo.ListSavedFoods()
	for _, f := range all {
		if f.ProviderID == providerID {
			return f
		}
	}
	t.Fatal("no current " + providerID)
	return models.NutritionFood{}
}

// N1: two tabs. One makes the food Inactive; the other changes a value or
// renames with Status still Active. The second post is refused (409): without
// it, a new version would bring the Inactive food back into use.
func TestSavedFoodTwoTabsStatusAndEdit(t *testing.T) {
	for name, mutate := range map[string]func(url.Values){
		"value":            func(v url.Values) { v.Set("kcal", "250") },
		"rename":           func(v url.Values) { v.Set("name", "Test goulash two") },
		"nothing but Save": func(v url.Values) {},
	} {
		t.Run(name, func(t *testing.T) {
			h := testHandler(t)
			f := zFood(t, h, "photo:aa", "Test goulash", "ai_estimate", zAllMask, zN(200, 10, 20, 6))
			tabA, tabB := savedForm(t, h, f.ID), savedForm(t, h, f.ID)
			tabA.Set("active", "0")
			if rec := itemsDo(h, "POST", savedURL(f.ID), tabA, nil); rec.Code != http.StatusSeeOther {
				t.Fatal(rec.Code)
			}
			mutate(tabB)
			if rec := itemsDo(h, "POST", savedURL(f.ID), tabB, nil); rec.Code != http.StatusConflict {
				t.Fatalf("second tab: %d", rec.Code)
			}
			if got := current(t, h, "photo:aa"); got.ArchivedAt == "" || savedRows(t, h, "photo:aa") != 1 {
				t.Fatalf("the food is back in use or a row was written: %+v", got)
			}
		})
	}
}

// B12 and R7: the audit rows really are stored, with fixed words only, and a
// post that changes a value and the Status writes both.
func TestSavedFoodAuditRowsStored(t *testing.T) {
	h := testHandler(t)
	f := zFood(t, h, "photo:aa", "Test secret goulash", "ai_estimate", zAllMask, zN(200, 10, 20, 6))
	form := savedForm(t, h, f.ID)
	form.Set("kcal", "333")
	form.Set("active", "0")
	if rec := itemsDo(h, "POST", savedURL(f.ID), form, nil); rec.Code != http.StatusSeeOther {
		t.Fatal(rec.Code)
	}
	ev, _ := h.Service.Repo.RecentAuditEvents(context.Background(), 10)
	got := map[string]string{}
	for _, e := range ev {
		got[e.Action] = e.Detail
		if strings.Contains(e.Detail+e.TargetRef, "secret") || strings.Contains(e.Detail+e.TargetRef, "333") {
			t.Errorf("name or value in an audit row: %+v", e)
		}
	}
	if got["nutrition.food.update"] != "saved food changed" || got["nutrition.food.archive"] != "saved food made inactive" {
		t.Fatalf("audit rows %v", got)
	}
}

// The route's guards: cross-site and foreign-origin posts are refused, a post
// without a session goes to the login, an oversize body is refused, and a name
// is escaped on the page. Nothing is written by any of them.
func TestSavedFoodRouteGuards(t *testing.T) {
	h := authHandler(t)
	f := zFood(t, h, "photo:aa", "Test <b>goulash</b>", "ai_estimate", zAllMask, zN(200, 10, 20, 6))
	cookie := signIn(t, h)
	do := func(method string, body string, hdr map[string]string, session bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, savedURL(f.ID), strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		if session {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.Authenticated().ServeHTTP(w, r)
		return w
	}
	form := url.Values{"id": {fmt.Sprint(f.ID)}, "version": {"1"}, "was_active": {"1"}, "name": {"Changed"}, "kcal": {"250"}, "active": {"1"}}.Encode()
	for name, hdr := range map[string]map[string]string{
		"cross-site fetch": {"Sec-Fetch-Site": "cross-site"}, "foreign origin": {"Origin": "https://evil.example"},
	} {
		if w := do("POST", form, hdr, true); w.Code != http.StatusForbidden {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if w := do("POST", form, nil, false); w.Code == http.StatusOK || w.Code == http.StatusSeeOther && !strings.HasPrefix(w.Header().Get("Location"), "/login") {
		t.Errorf("no session: %d %s", w.Code, w.Header().Get("Location"))
	}
	if w := do("GET", "", nil, false); w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/login") {
		t.Errorf("GET no session: %d", w.Code)
	}
	huge := form + "&pad=" + strings.Repeat("x", 9<<10)
	if w := do("POST", huge, nil, true); w.Code != http.StatusBadRequest {
		t.Errorf("oversize: %d", w.Code)
	}
	if savedRows(t, h, "photo:aa") != 1 || auditCount(t, h) != 0 {
		t.Fatal("a refused post wrote")
	}
	w := do("GET", "", nil, true)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "<b>goulash</b>") || !strings.Contains(w.Body.String(), "&lt;b&gt;goulash&lt;/b&gt;") {
		t.Errorf("name not escaped: %d", w.Code)
	}
	// A signed-in, same-origin post works.
	if w := do("POST", form, nil, true); w.Code != http.StatusSeeOther {
		t.Fatalf("signed-in post: %d", w.Code)
	}
	if got := current(t, h, "photo:aa"); got.Name != "Changed" || *got.Kcal != 250 {
		t.Fatalf("%+v", got)
	}
}

// c8: with no saved food the My foods page has no "Saved from photos" section.
func TestMyFoodsPageWithNoSavedFoodHasNoSection(t *testing.T) {
	h := testHandler(t)
	if body := estGetPage(t, h, "/health/foods"); strings.Contains(body, "Saved from photos") || strings.Contains(body, "/health/foods/saved/") {
		t.Fatal("a section with nothing to list")
	}
	f := zFood(t, h, "photo:aa", "Test goulash", "ai_estimate", zAllMask, zN(200, 10, 20, 6))
	if body := estGetPage(t, h, "/health/foods"); !strings.Contains(body, "Saved from photos") || !strings.Contains(body, savedURL(f.ID)) {
		t.Fatal("no section with a saved food")
	}
	// Inactive foods stay listed, marked inactive, so they can be made Active.
	form := savedForm(t, h, f.ID)
	form.Set("active", "0")
	itemsDo(h, "POST", savedURL(f.ID), form, nil)
	if body := estGetPage(t, h, "/health/foods"); !strings.Contains(body, "inactive") {
		t.Fatal("an Inactive saved food is not listed as inactive")
	}
}
