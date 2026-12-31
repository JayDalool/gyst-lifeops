package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
)

// GYST-242: one picture order (own photo, product photo, category icon) and
// the places it must hold. Fictional foods and paths only.

var picImg = regexp.MustCompile(`<img [^>]*>`)

type fakePics struct {
	ownCalls, productCalls, groupCalls int
	ownErr                             error
}

func (f *fakePics) install(h *Handler) {
	// Counts the real group read, so the one-read-per-page rule covers all three sources.
	h.pictures.groups = func(ctx context.Context, keys []repository.FoodKey) (map[repository.FoodKey]string, error) {
		f.groupCalls++
		return h.Service.Repo.FoodGroups(ctx, keys)
	}
	h.pictures.own = func(_ context.Context, keys []repository.FoodKey) (map[repository.FoodKey]string, error) {
		f.ownCalls++
		if f.ownErr != nil {
			return nil, f.ownErr
		}
		m := map[repository.FoodKey]string{}
		for _, k := range keys {
			if k.Provider == "user" {
				m[k] = "/static/zq/own.png"
			}
		}
		return m, nil
	}
	h.pictures.product = func(_ context.Context, keys []repository.FoodKey) (map[repository.FoodKey]productPicture, error) {
		f.productCalls++
		m := map[repository.FoodKey]productPicture{}
		for _, k := range keys {
			if k.Provider != "user" {
				m[k] = productPicture{Src: "/static/zq/product.png", Credit: "Zq credit"}
			}
		}
		return m, nil
	}
}

func TestFoodPictureOrder(t *testing.T) {
	k := repository.FoodKey{Provider: "usda_fdc", ProviderID: "1"}
	set := func(own string, prod productPicture, group string) foodPictureSet {
		s := foodPictureSet{groups: map[repository.FoodKey]string{}, own: map[repository.FoodKey]string{}, product: map[repository.FoodKey]productPicture{}}
		if group != "" {
			s.groups[k] = group
		}
		if own != "" {
			s.own[k] = own
		}
		if prod.Src != "" {
			s.product[k] = prod
		}
		return s
	}
	prod := productPicture{Src: "/static/zq/p.png", Credit: "Zq credit"}
	cases := []struct {
		name            string
		s               foodPictureSet
		src, credit, ic string
	}{
		{"own over product", set("/static/zq/o.png", prod, "fdc:Sweets"), "/static/zq/o.png", "", "sweet"},
		{"product over icon", set("", prod, "fdc:Sweets"), "/static/zq/p.png", "Zq credit", "sweet"},
		{"icon only", set("", productPicture{}, "fdc:Sweets"), "", "", "sweet"},
		{"nothing", set("", productPicture{}, ""), "", "", "bowl"},
	}
	for _, c := range cases {
		p := c.s.of(k)
		if p.Src != c.src || p.Credit != c.credit || p.Icon != c.ic || p.Group == "" {
			t.Errorf("%s: %+v", c.name, p)
		}
	}
}

func TestFoodPictureSrcSameOriginOnly(t *testing.T) {
	k := repository.FoodKey{Provider: "user", ProviderID: "photo:x"}
	for _, bad := range []string{"https://elsewhere.example/a.png", "//elsewhere.example/a.png", `/\elsewhere.example/a.png`, "javascript:alert(1)", "", "/a b.png", "a.png", "/a\tb.png", "/a\nb.png", `/a\b.png`} {
		s := foodPictureSet{own: map[repository.FoodKey]string{k: bad}}
		if p := s.of(k); p.Src != "" || p.Icon == "" {
			t.Errorf("%q kept: %+v", bad, p)
		}
	}
	s := foodPictureSet{own: map[repository.FoodKey]string{k: "/x?v=1"}}
	if s.of(k).Src != "/x?v=1" {
		t.Error("a same-origin path was dropped")
	}
}

// Every surface draws one tile per row, an img only where a source has a Src,
// each source is read once per page, and no text of a row changes.
func TestFoodPictureOnEverySurface(t *testing.T) {
	h := testHandler(t)
	seedGrouped(t, h, "usda_fdc", "9501", "Zqo pear", "fdc:Fruits")
	itemsAddFood(t, h, "Zqo porridge", viewFloat(150))
	zFood(t, h, "photo:o1", "Zqo photo stew", "user", "", zN(120, 8, 10, 4))

	plain := map[string]string{}
	strip := func(page string) string { // row text without tiles
		return regexp.MustCompile(`<[^>]*>`).ReplaceAllString(picTile.ReplaceAllString(page, ""), "")
	}
	// Without sources: record the text.
	plain["search"] = strip(itemsDo(h, "GET", "/health/nutrition?q=zqo", nil, nil).Body.String())
	plain["foods"] = strip(itemsDo(h, "GET", "/health/foods", nil, nil).Body.String())

	f := &fakePics{}
	f.install(h)
	check := func(page, marker, name string, wantImg bool) {
		t.Helper()
		row := rowFor(t, rowsAfter(page, marker), name)
		iconOf(t, row)
		imgs := picImg.FindAllString(row, -1)
		if wantImg {
			if len(imgs) != 1 || !strings.Contains(imgs[0], `alt="" width="40" height="40" loading="lazy" decoding="async"`) {
				t.Errorf("%s: imgs %v", name, imgs)
			}
		} else if len(imgs) != 0 {
			t.Errorf("%s: unexpected img", name)
		}
	}
	page := itemsDo(h, "GET", "/health/nutrition?q=zqo", nil, nil).Body.String()
	check(page, `id="add-food"`, "Zqo pear", true)
	check(page, `id="add-food"`, "Zqo porridge", true)
	if f.ownCalls != 1 || f.productCalls != 1 || f.groupCalls != 1 {
		t.Errorf("search read own %d, product %d, groups %d times", f.ownCalls, f.productCalls, f.groupCalls)
	}
	if got := strip(page); got != plain["search"] {
		t.Error("search row text changed with sources")
	}
	f.ownCalls, f.productCalls, f.groupCalls = 0, 0, 0
	foods := itemsDo(h, "GET", "/health/foods", nil, nil).Body.String()
	check(foods, `id="foods-title"`, "Zqo porridge", true)
	check(foods, `id="saved-title"`, "Zqo photo stew", true)
	// My foods rows have no catalogue group, so the group read may be skipped but never repeated.
	if f.ownCalls != 1 || f.productCalls != 1 || f.groupCalls > 1 {
		t.Errorf("My foods read own %d, product %d, groups %d times", f.ownCalls, f.productCalls, f.groupCalls)
	}
	if got := strip(foods); got != plain["foods"] {
		t.Error("My foods row text changed with sources")
	}
	// Diary: the item logged from the catalogue shows the product photo, one read.
	_, foodID, key := itemsSearch(t, h, "zqo pear")
	form := url.Values{"food_ref": {foodID}, "key": {key}, "amount": {"100"}, "slot": {"lunch"}, "q": {"zqo pear"}}
	if rec := itemsDo(h, "POST", "/health/nutrition/items", form, nil); rec.Code != 303 {
		t.Fatalf("add: %d", rec.Code)
	}
	f.ownCalls, f.productCalls, f.groupCalls = 0, 0, 0
	diary := itemsDo(h, "GET", "/health/nutrition", nil, nil).Body.String()
	check(diary, `id="diary"`, "Zqo pear", true)
	if f.ownCalls != 1 || f.productCalls != 1 || f.groupCalls != 1 {
		t.Errorf("diary read own %d, product %d, groups %d times", f.ownCalls, f.productCalls, f.groupCalls)
	}
	// Camera find list: JSON carries src only where a source has one.
	f.ownCalls, f.productCalls, f.groupCalls = 0, 0, 0
	w := foodsPost(h, `{"q":"zqo"}`, nil)
	var found []struct {
		Name    string `json:"name"`
		Picture *struct {
			Src    string `json:"src"`
			Credit string `json:"credit"`
		} `json:"picture"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &found); err != nil || len(found) == 0 {
		t.Fatalf("find list: %v %s", err, w.Body.String())
	}
	for _, m := range found {
		if m.Picture == nil || m.Picture.Src == "" {
			t.Errorf("%s: no src", m.Name)
		}
	}
	if f.ownCalls != 1 || f.productCalls != 1 || f.groupCalls != 1 {
		t.Errorf("find list read own %d, product %d, groups %d times", f.ownCalls, f.productCalls, f.groupCalls)
	}
}

// A photo that arrives after a diary item was logged still shows on that item
// when the food has since been edited: the picture is keyed by (provider,
// provider_id), not by the food version the item points at.
func TestFoodPictureLaterPhotoOnOldVersion(t *testing.T) {
	h := testHandler(t)
	seedGrouped(t, h, "usda_fdc", "9701", "Zql cheese", "fndds:Cheese")
	_, foodID, key := itemsSearch(t, h, "zql cheese")
	form := url.Values{"food_ref": {foodID}, "key": {key}, "amount": {"100"}, "slot": {"lunch"}, "q": {"zql cheese"}}
	if rec := itemsDo(h, "POST", "/health/nutrition/items", form, nil); rec.Code != 303 {
		t.Fatalf("add: %d", rec.Code)
	}
	// The food is edited (a new version); the diary item stays on version 1.
	k := 130.0
	if _, err := h.Service.Repo.ApplyNutritionFoodBatch(t.Context(), []models.NutritionFood{{
		Provider: "usda_fdc", ProviderID: "9701", Name: "Zql cheese", NormalizedName: "zql cheese", Basis: "per_100g",
		Nutrients: models.Nutrients{Kcal: &k, ProteinG: gramsPtr(1)}, DataProvenance: "database", DatasetVersion: "fdc-test2", FoodGroup: "fndds:Cheese",
	}}, clock.FormatInstant(h.Service.Now())); err != nil {
		t.Fatal(err)
	}
	// Only now does a photo source exist.
	before := itemsDo(h, "GET", "/health/nutrition", nil, nil).Body.String()
	if picImg.MatchString(rowFor(t, rowsAfter(before, `id="diary"`), "Zql cheese")) {
		t.Fatal("an img before any photo source exists")
	}
	(&fakePics{}).install(h)
	diary := itemsDo(h, "GET", "/health/nutrition", nil, nil).Body.String()
	row := rowFor(t, rowsAfter(diary, `id="diary"`), "Zql cheese")
	if imgs := picImg.FindAllString(row, -1); len(imgs) != 1 || !strings.Contains(imgs[0], `src="/static/zq/product.png"`) {
		t.Errorf("diary row on the old version: imgs %v", imgs)
	}
	if got := iconOf(t, row); got != "milk" {
		t.Errorf("icon under the photo: %s", got)
	}
}

func TestFoodPictureAriaWithPhoto(t *testing.T) {
	h := testHandler(t)
	seedGrouped(t, h, "usda_fdc", "9601", "Zqw roll", "fdc:Baked Products")
	(&fakePics{}).install(h)
	page, _, _ := itemsSearch(t, h, "zqw")
	for _, row := range rowsAfter(page, `id="add-food"`) {
		tile := picTile.FindString(row)
		if n := strings.Count(tile, "<img"); n != 1 {
			t.Fatalf("%d imgs in %s", n, tile)
		}
		for _, bad := range []string{"title", "aria-label", "role="} {
			if strings.Contains(tile, bad) {
				t.Errorf("tile has %q: %s", bad, tile)
			}
		}
		if !strings.Contains(tile, `aria-hidden="true"`) {
			t.Error("tile not aria-hidden")
		}
	}
}

func TestFoodPictureSourceErrorFallsBack(t *testing.T) {
	h := testHandler(t)
	itemsAddFood(t, h, "Zqe porridge", viewFloat(150))
	zFood(t, h, "photo:e9", "Zqe photo stew", "user", "", zN(120, 8, 10, 4))
	var logs bytes.Buffer
	h.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	(&fakePics{ownErr: errors.New("boom")}).install(h)
	rec := itemsDo(h, "GET", "/health/foods", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	body := rec.Body.String()
	if got := iconOf(t, rowFor(t, rowsAfter(body, `id="foods-title"`), "Zqe porridge")); got != "bowl" {
		t.Errorf("icon %s", got)
	}
	if picImg.MatchString(body) {
		t.Error("an img after a failed read")
	}
	// The log line says what failed but holds no food name and no provider id
	// (photo:... or health_food:N), which can identify what a person ate.
	out := logs.String()
	if n := strings.Count(out, "own food photos not loaded"); n != 1 {
		t.Errorf("%d source-error lines: %s", n, out)
	}
	for _, bad := range []string{"Zqe", "zqe", "photo:", "health_food"} {
		if strings.Contains(out, bad) {
			t.Errorf("log holds %q: %s", bad, out)
		}
	}
}

func TestCameraFindListPhotoOverlay(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node is required to run web/static/js/food-camera.js: %v", err)
	}
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	script, _ := filepath.Abs(filepath.Join("testdata", "food_camera_find_picture.cjs"))
	raw, err := exec.Command(node, script, root).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, raw)
	}
	var got struct {
		Rows []struct {
			Tiles int `json:"tiles"`
			Imgs  []struct {
				Src string `json:"src"`
				Alt string `json:"alt"`
				W   int    `json:"w"`
				H   int    `json:"h"`
			} `json:"imgs"`
		} `json:"rows"`
	}
	if err := json.Unmarshal(raw, &got); err != nil || len(got.Rows) != 6 {
		t.Fatalf("%v\n%s", err, raw)
	}
	for i, r := range got.Rows {
		if r.Tiles != 1 {
			t.Errorf("row %d: %d tiles", i, r.Tiles)
		}
		if (i == 0) != (len(r.Imgs) == 1) || len(r.Imgs) > 1 {
			t.Errorf("row %d: imgs %+v", i, r.Imgs)
		}
	}
	if i := got.Rows[0].Imgs[0]; i.Src != "/static/example/zqc-pear.png" || i.Alt != "" || i.W != 40 || i.H != 40 {
		t.Errorf("img %+v", i)
	}
	// GYST-242 review: the whole file, not just picture lines, must build nodes
	// with DOM APIs. Comment lines may mention the word; code may not.
	src, err := os.ReadFile(filepath.Join(root, "web/static/js/food-camera.js"))
	if err != nil {
		t.Fatal(err)
	}
	for n, line := range strings.Split(string(src), "\n") {
		if c := strings.Index(line, "//"); c >= 0 {
			line = line[:c]
		}
		if strings.Contains(line, "innerHTML") || strings.Contains(line, "insertAdjacentHTML") {
			t.Errorf("food-camera.js:%d builds markup from a string", n+1)
		}
	}
}

// GYST-242 (c1): a food tile photo that fails to load (404) must not stay as a
// broken-image glyph over the category icon. The real app.js removes only that
// image, in the capture phase because image errors do not bubble.
func TestFoodTilePhotoErrorRemovesImage(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node is required to run web/static/js/app.js: %v", err)
	}
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	script, _ := filepath.Abs(filepath.Join("testdata", "food_pic_error.cjs"))
	raw, err := exec.Command(node, script, root).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, raw)
	}
	var got struct {
		Capture      bool `json:"capture"`
		N            int  `json:"n"`
		TileRemoved  bool `json:"tileRemoved"`
		OtherRemoved bool `json:"otherRemoved"`
		SweepBroken  bool `json:"sweepBrokenRemoved"`
		SweepLoaded  bool `json:"sweepLoadedRemoved"`
		SweepLazy    bool `json:"sweepLazyRemoved"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	if got.N != 1 || !got.Capture || !got.TileRemoved || got.OtherRemoved || !got.SweepBroken || got.SweepLoaded || got.SweepLazy {
		t.Errorf("got %+v", got)
	}
}
