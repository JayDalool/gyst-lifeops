package handlers

import (
	"encoding/json"
	"math"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
)

// GYST-243: a category icon before every food name. Fictional foods only.

var (
	picLI   = regexp.MustCompile(`(?s)<li[ >].*?</li>`)
	picTile = regexp.MustCompile(`(?s)<span class="hv3-food-pic"[^>]*>.*?</span>`)
	picIcon = regexp.MustCompile(`data-icon="([a-z]+)"`)
	picGrp  = regexp.MustCompile(`data-group="([a-z]+)"`)
)

// seedGrouped stores a catalogue food and the group it was published under, the
// way the importer does.
func seedGrouped(t *testing.T, h *Handler, provider, id, name, group string) {
	t.Helper()
	k := 100.0
	ds := "fdc-test"
	if provider == "cnf" {
		ds = "cnf-test"
	}
	_, err := h.Service.Repo.ApplyNutritionFoodBatch(t.Context(), []models.NutritionFood{{
		Provider: provider, ProviderID: id, Name: name, NormalizedName: strings.ToLower(name), Basis: "per_100g",
		Nutrients: models.Nutrients{Kcal: &k, ProteinG: gramsPtr(1)}, DataProvenance: "database", DatasetVersion: ds, FoodGroup: group,
	}}, clock.FormatInstant(h.Service.Now()))
	if err != nil {
		t.Fatal(err)
	}
}

// rowsAfter returns the <li> rows of the page from the first marker on to the end of its section.
func rowsAfter(page, marker string) []string {
	i := strings.Index(page, marker)
	if i < 0 {
		return nil
	}
	rest := page[i:]
	if j := strings.Index(rest, "</section>"); j > 0 {
		rest = rest[:j]
	}
	return picLI.FindAllString(rest, -1)
}

func rowFor(t *testing.T, rows []string, name string) string {
	t.Helper()
	for _, r := range rows {
		if strings.Contains(r, ">"+name+"<") {
			return r
		}
	}
	t.Fatalf("no row for %q among %d rows", name, len(rows))
	return ""
}

// iconOf checks that a row has exactly one tile, before the food name, and
// returns its symbol.
func iconOf(t *testing.T, row string) string {
	t.Helper()
	tiles := picTile.FindAllString(row, -1)
	if len(tiles) != 1 {
		t.Fatalf("%d tiles in %s", len(tiles), row)
	}
	if strings.Index(row, "hv3-food-pic") > strings.Index(row, "hv3-strong") {
		t.Fatalf("the tile is not before the name: %s", row)
	}
	m := picIcon.FindStringSubmatch(tiles[0])
	if m == nil {
		t.Fatalf("tile without a symbol: %s", tiles[0])
	}
	return m[1]
}

// c1: USDA, FNDDS, CNF and My foods rows in search each carry one tile with the
// symbol of their category, and the camera find list says the same.
func TestFoodPictureSearchRows(t *testing.T) {
	h := testHandler(t)
	seedGrouped(t, h, "usda_fdc", "9101", "Zqp candy", "fdc:Sweets")
	seedGrouped(t, h, "usda_fdc", "9102", "Zqp trout", "fndds:Fish")
	seedGrouped(t, h, "cnf", "9103", "Zqp pear", "cnf:9")
	itemsAddFood(t, h, "Zqp stew", viewFloat(150))
	page, _, _ := itemsSearch(t, h, "zqp")
	rows := rowsAfter(page, `id="add-food"`)
	want := map[string]string{"Zqp candy": "sweet", "Zqp trout": "fish", "Zqp pear": "apple", "Zqp stew": "bowl"}
	if len(rows) != len(want) {
		t.Fatalf("%d rows, want %d", len(rows), len(want))
	}
	for name, icon := range want {
		if got := iconOf(t, rowFor(t, rows, name)); got != icon {
			t.Errorf("%s: %s, want %s", name, got, icon)
		}
	}
	// The camera find list: the same symbol in picture.icon, the contract's shape.
	w := foodsPost(h, `{"q":"zqp"}`, nil)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var found []struct {
		Name    string `json:"name"`
		Picture *struct {
			Icon   string `json:"icon"`
			Src    string `json:"src"`
			Credit string `json:"credit"`
		} `json:"picture"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &found); err != nil || len(found) != 4 { // GYST-181: the weightless My food is now offered by the serving
		t.Fatalf("find list %v err %v: %s", len(found), err, w.Body.String())
	}
	for _, f := range found {
		if f.Picture == nil || f.Picture.Icon != want[f.Name] || f.Picture.Src != "" || f.Picture.Credit != "" {
			t.Errorf("%s: picture %+v, want icon %s", f.Name, f.Picture, want[f.Name])
		}
	}
}

// c2: the same foods in the diary, on My foods and Saved from photos draw the
// symbol search drew. A diary item that points at an older version of an edited
// food keeps the food's icon.
func TestFoodPictureSameEverywhere(t *testing.T) {
	h := testHandler(t)
	seedGrouped(t, h, "usda_fdc", "9201", "Zqe cheese", "fndds:Cheese")
	itemsAddFood(t, h, "Zqe porridge", viewFloat(150))
	zFood(t, h, "photo:e1", "Zqe photo stew", "user", "", zN(120, 8, 10, 4))
	page, foodID, key := itemsSearch(t, h, "zqe cheese")
	if got := iconOf(t, rowFor(t, rowsAfter(page, `id="add-food"`), "Zqe cheese")); got != "milk" {
		t.Fatalf("search icon %s", got)
	}
	form := url.Values{"food_ref": {foodID}, "key": {key}, "amount": {"100"}, "slot": {"lunch"}, "q": {"zqe cheese"}}
	if rec := itemsDo(h, "POST", "/health/nutrition/items", form, nil); rec.Code != 303 {
		t.Fatalf("add: %d", rec.Code)
	}
	// The food is edited (a new version); the diary item stays on version 1.
	seedGrouped(t, h, "usda_fdc", "9201", "Zqe cheese", "fndds:Cheese") // same content: no new version, group kept
	k := 130.0
	if _, err := h.Service.Repo.ApplyNutritionFoodBatch(t.Context(), []models.NutritionFood{{
		Provider: "usda_fdc", ProviderID: "9201", Name: "Zqe cheese", NormalizedName: "zqe cheese", Basis: "per_100g",
		Nutrients: models.Nutrients{Kcal: &k, ProteinG: gramsPtr(1)}, DataProvenance: "database", DatasetVersion: "fdc-test2", FoodGroup: "fndds:Cheese",
	}}, clock.FormatInstant(h.Service.Now())); err != nil {
		t.Fatal(err)
	}
	diary := itemsDo(h, "GET", "/health/nutrition", nil, nil).Body.String()
	if got := iconOf(t, rowFor(t, rowsAfter(diary, `id="diary"`), "Zqe cheese")); got != "milk" {
		t.Errorf("diary icon after the food was edited: %s", got)
	}
	foods := itemsDo(h, "GET", "/health/foods", nil, nil).Body.String()
	if got := iconOf(t, rowFor(t, rowsAfter(foods, `id="foods-title"`), "Zqe porridge")); got != "bowl" {
		t.Errorf("My foods icon %s", got)
	}
	if got := iconOf(t, rowFor(t, rowsAfter(foods, `id="saved-title"`), "Zqe photo stew")); got != "bowl" {
		t.Errorf("Saved from photos icon %s", got)
	}
}

// c3: no group row, a group no mapping knows, a camera item with no food and a
// My food all draw "other"; no tile is ever empty.
func TestFoodPictureUnknownIsOther(t *testing.T) {
	h := testHandler(t)
	seedGrouped(t, h, "usda_fdc", "9301", "Zqu plain", "")
	seedGrouped(t, h, "usda_fdc", "9302", "Zqu newgroup", "fdc:A Group From A Future Release")
	itemsAddFood(t, h, "Zqu mine", viewFloat(100))
	page, _, _ := itemsSearch(t, h, "zqu")
	rows := rowsAfter(page, `id="add-food"`)
	if len(rows) != 3 {
		t.Fatalf("%d rows", len(rows))
	}
	for _, name := range []string{"Zqu plain", "Zqu newgroup", "Zqu mine"} {
		r := rowFor(t, rows, name)
		if got := iconOf(t, r); got != "bowl" {
			t.Errorf("%s: %s", name, got)
		}
		if m := picGrp.FindStringSubmatch(r); m == nil || m[1] != "other" {
			t.Errorf("%s: group %v", name, m)
		}
		if !strings.Contains(r, `<use href="/static/icons.svg?v=`) {
			t.Errorf("%s: an empty tile", name)
		}
	}
	// A camera item that points at no catalogue food (nil FoodID) is "other".
	if p := otherPicture(); p.Icon != "bowl" || p.Group != "other" {
		t.Errorf("otherPicture %+v", p)
	}
	if p := pictureForGroup(""); p.Icon == "" {
		t.Error("an empty group gave an empty icon")
	}
}

// The partial for each of the nine categories, as the page's hidden template
// holds them (the camera clones these): one <use> whose id exists in the
// sprite, and the same markup the server draws in a row.
func TestFoodPicturePartialEveryCategory(t *testing.T) {
	h := testHandler(t)
	sprite, err := os.ReadFile("../../web/static/icons.svg")
	if err != nil {
		t.Fatal(err)
	}
	page := itemsDo(h, "GET", "/health/nutrition", nil, nil).Body.String()
	m := regexp.MustCompile(`(?s)<template id="food-pics">(.*?)</template>`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no food-pics template on the page")
	}
	tiles := picTile.FindAllString(m[1], -1)
	if len(tiles) != 9 {
		t.Fatalf("%d tiles in the template", len(tiles))
	}
	seen := map[string]bool{}
	for i, p := range allFoodPictures() {
		tile := tiles[i]
		uses := regexp.MustCompile(`<use href="/static/icons\.svg\?v=r7-7#i-([a-z]+)"/>`).FindAllStringSubmatch(tile, -1)
		if len(uses) != 1 || uses[0][1] != p.Icon {
			t.Errorf("%s: %s", p.Group, tile)
			continue
		}
		if g := picGrp.FindStringSubmatch(tile); g == nil || g[1] != p.Group {
			t.Errorf("%s: group attribute in %s", p.Group, tile)
		}
		if !strings.Contains(string(sprite), `<symbol id="i-`+p.Icon+`"`) {
			t.Errorf("%s: i-%s is not in icons.svg", p.Group, p.Icon)
		}
		seen[p.Icon] = true
	}
	if len(seen) != 9 {
		t.Errorf("the nine categories use %d distinct symbols; each needs its own shape", len(seen))
	}
}

// c5: the tile and its svg are hidden from assistive tech and hold no text,
// title or label, so the food name is read once per row.
func TestFoodPictureAria(t *testing.T) {
	h := testHandler(t)
	seedGrouped(t, h, "usda_fdc", "9401", "Zqa roll", "fdc:Baked Products")
	page, _, _ := itemsSearch(t, h, "zqa")
	for _, row := range rowsAfter(page, `id="add-food"`) {
		tile := picTile.FindString(row)
		if !strings.Contains(tile, `aria-hidden="true"`) || !strings.Contains(tile, `<svg class="vn-icon" aria-hidden="true" focusable="false">`) {
			t.Errorf("tile or svg not aria-hidden: %s", tile)
		}
		for _, bad := range []string{"title", "alt=", "aria-label", "<img", "role="} {
			if strings.Contains(tile, bad) {
				t.Errorf("tile has %q: %s", bad, tile)
			}
		}
		text := regexp.MustCompile(`<[^>]*>`).ReplaceAllString(tile, "")
		if strings.TrimSpace(text) != "" {
			t.Errorf("tile holds text %q", text)
		}
		// The name is in the row copy exactly once; the Add button's hidden label is a separate mention.
		copyRe := regexp.MustCompile(`(?s)<span class="hv3-row-copy">(.*?)</span></span></span>`)
		if c := copyRe.FindStringSubmatch(row); c == nil || strings.Count(c[1], "Zqa roll") != 1 {
			t.Errorf("the name is not in the row copy exactly once: %s", row)
		}
		if !strings.Contains(row, `<span class="hv3-sr"> Zqa roll</span>`) {
			t.Error("the Add button lost its accessible label")
		}
		// The tile adds no occurrence of the name: with it removed the count is unchanged.
		if strings.Count(row, "Zqa roll") != strings.Count(strings.Replace(row, tile, "", 1), "Zqa roll") {
			t.Error("the tile changes how often the name appears")
		}
	}
}

func hexRGB(t *testing.T, h string) [3]float64 {
	t.Helper()
	h = strings.TrimPrefix(h, "#")
	if len(h) != 6 {
		t.Fatalf("not a #rrggbb colour: %q", h)
	}
	var out [3]float64
	for i := range out {
		v, err := strconv.ParseUint(h[2*i:2*i+2], 16, 8)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = float64(v)
	}
	return out
}

func relLum(c [3]float64) float64 {
	ch := func(v float64) float64 {
		v /= 255
		if v <= 0.04045 {
			return v / 12.92
		}
		return math.Pow((v+0.055)/1.055, 2.4)
	}
	return 0.2126*ch(c[0]) + 0.7152*ch(c[1]) + 0.0722*ch(c[2])
}

func contrastOf(a, b [3]float64) float64 {
	la, lb := relLum(a), relLum(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

// Colour: each --vn-food-<group> exists for light and dark (all three theme
// scopes), and its icon is at least 3:1 against the tile (the group mixed 14%
// into the surface, as the CSS draws it). The same icons elsewhere get no food
// colour: the rules are scoped to .hv3-food-pic[data-group].
func TestFoodPictureColours(t *testing.T) {
	tokens, err := os.ReadFile("../../web/static/css/ui-tokens.css")
	if err != nil {
		t.Fatal(err)
	}
	accents, err := os.ReadFile("../../web/static/css/ui-accents.css")
	if err != nil {
		t.Fatal(err)
	}
	surface := map[string]string{}
	ink2 := map[string]string{}
	for theme, re := range map[string]*regexp.Regexp{
		"light": regexp.MustCompile(`--vn-surface: (#[0-9A-Fa-f]{6}).*\n\s*--vn-ink: #[0-9A-Fa-f]{6}; --vn-ink-2: (#[0-9A-Fa-f]{6})`),
	} {
		m := re.FindStringSubmatch(string(accents))
		surface[theme], ink2[theme] = m[1], m[2]
	}
	// The dark block is the first one after a prefers-color-scheme media query.
	dm := regexp.MustCompile(`prefers-color-scheme: dark\) \{[^}]*?--vn-surface: (#[0-9A-Fa-f]{6}).*\n\s*--vn-ink: #[0-9A-Fa-f]{6}; --vn-ink-2: (#[0-9A-Fa-f]{6})`).FindStringSubmatch(string(accents))
	if dm == nil {
		t.Fatal("no dark surface in ui-accents.css")
	}
	surface["dark"], ink2["dark"] = dm[1], dm[2]
	groups := []string{"fruit", "vegetable", "meat", "fish", "dairy", "grain", "drink", "sweet", "other"}
	for _, g := range groups {
		re := regexp.MustCompile(`--vn-food-` + g + `: ([^;]+);`)
		all := re.FindAllStringSubmatch(string(tokens), -1)
		if len(all) != 3 { // light, OS-dark, data-gyst-theme dark
			t.Errorf("--vn-food-%s is declared %d times, want 3 (light, OS dark, chosen dark)", g, len(all))
			continue
		}
		for i, theme := range []string{"light", "dark", "dark"} {
			val := strings.TrimSpace(all[i][1])
			var fg [3]float64
			if val == "var(--vn-ink-2)" {
				fg = hexRGB(t, ink2[theme])
			} else {
				fg = hexRGB(t, val)
			}
			sf := hexRGB(t, surface[theme])
			var tile [3]float64
			for k := range tile {
				tile[k] = fg[k]*0.14 + sf[k]*0.86
			}
			if c := contrastOf(fg, tile); c < 3 {
				t.Errorf("--vn-food-%s (%s): %.2f:1 to its tile, want at least 3:1", g, theme, c)
			}
		}
	}
	css, err := os.ReadFile("../../web/static/css/ui-health-v3.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(css), "\n") {
		if strings.Contains(line, "--vn-food-") && !strings.Contains(line, ".hv3-food-pic") {
			t.Errorf("a food colour is used outside .hv3-food-pic: %s", line)
		}
	}
}

// A diary item with no catalogue food (nil FoodID, as a camera item can be)
// draws the "other" tile.
func TestFoodPictureNilFoodIDDiaryItem(t *testing.T) {
	h := testHandler(t)
	k := 100.0
	_, _, _, err := h.Service.Repo.CreateMealWithItems(t.Context(),
		repository.DiaryMealInsert{LocalDate: h.Service.TodayString(), MealSlot: "lunch", CreatedVia: "camera", IdempotencyKey: "0123456789abcdef0123456789abcdef", CreatedAt: clock.FormatInstant(h.Service.Now())},
		[]repository.DiaryItemInsert{{Name: "Zqn plate", Unit: "serving", Amount: 1, QuantityProvenance: "user_confirmed", NutritionProv: "user", Nutrients: models.Nutrients{Kcal: &k}}})
	if err != nil {
		t.Fatal(err)
	}
	diary := itemsDo(h, "GET", "/health/nutrition", nil, nil).Body.String()
	row := rowFor(t, rowsAfter(diary, `id="diary"`), "Zqn plate")
	if got := iconOf(t, row); got != "bowl" {
		t.Errorf("icon %s", got)
	}
}
