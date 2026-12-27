package handlers

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// GYST-245: upload, serve and remove the photo of a saved food. Generated
// images and fictional foods only.

func genPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x * 255 / w), uint8(y * 255 / h), 90, 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func uploadReq(t *testing.T, path string, file []byte, hdr map[string]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("photo", "x.png")
	if err != nil {
		t.Fatal(err)
	}
	part.Write(file)
	mw.Close()
	r := httptest.NewRequest(http.MethodPost, path, &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	return r
}

type photoRig struct {
	h      *Handler
	db     *sql.DB
	cookie *http.Cookie
	myID   int64
	saved  int64
}

func newPhotoRig(t *testing.T) *photoRig {
	t.Helper()
	db := migratedTestDB(t)
	h := New(services.New(repository.New(db)), "../../web/templates")
	hash, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	h.Auth = services.AuthConfig{PasswordHash: string(hash)}
	c := signIn(t, h)
	f := models.HealthFood{Name: "Test oats", Active: true}
	if err := h.Service.Repo.CreateHealthFood(&f); err != nil {
		t.Fatal(err)
	}
	s := zFood(t, h, "photo:aa", "Test goulash", "ai_estimate", zAllMask, zN(200, 10, 20, 6))
	return &photoRig{h: h, db: db, cookie: c, myID: f.ID, saved: s.ID}
}

func (p *photoRig) do(r *http.Request) *httptest.ResponseRecorder {
	r.AddCookie(p.cookie)
	rec := httptest.NewRecorder()
	p.h.Authenticated().ServeHTTP(rec, r)
	return rec
}

func (p *photoRig) myURL() string    { return fmt.Sprintf("/health/foods/%d/photo", p.myID) }
func (p *photoRig) savedURL() string { return fmt.Sprintf("/health/foods/saved/%d/photo", p.saved) }

func (p *photoRig) version(t *testing.T, id string) string {
	t.Helper()
	k := repository.FoodKey{Provider: "user", ProviderID: id}
	v, err := p.h.Service.Repo.FoodPhotoVersions(t.Context(), []repository.FoodKey{k})
	if err != nil {
		t.Fatal(err)
	}
	return v[k]
}

// c1, c3, c4: both kinds of food take a photo; it is served as a JPEG of at most
// 800 px with no-store and no ETag.
func TestFoodPhotoUploadAndServe(t *testing.T) {
	p := newPhotoRig(t)
	for _, c := range []struct{ name, post, id string }{
		{"my food", p.myURL(), fmt.Sprintf("health_food:%d", p.myID)},
		{"saved food", p.savedURL(), "photo:aa"},
	} {
		rec := p.do(uploadReq(t, c.post, genPNG(t, 1200, 900), nil))
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: upload %d cache %q", c.name, rec.Code, rec.Header().Get("Cache-Control"))
		}
		if p.version(t, c.id) == "" {
			t.Fatalf("%s: nothing stored", c.name)
		}
		get := p.do(httptest.NewRequest(http.MethodGet, "/health/foods/photo/"+url.PathEscape(c.id), nil))
		if get.Code != 200 || get.Header().Get("Content-Type") != "image/jpeg" || get.Header().Get("Cache-Control") != "no-store" ||
			get.Header().Get("X-Content-Type-Options") != "nosniff" || get.Header().Get("ETag") != "" {
			t.Fatalf("%s: GET %d headers %v", c.name, get.Code, get.Header())
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(get.Body.Bytes()))
		if err != nil || cfg.Width != 800 || cfg.Height != 600 || get.Body.Len() > 250000 {
			t.Fatalf("%s: served %+v %v len %d", c.name, cfg, err, get.Body.Len())
		}
		// If-None-Match never gets a 304.
		cond := httptest.NewRequest(http.MethodGet, "/health/foods/photo/"+url.PathEscape(c.id), nil)
		cond.Header.Set("If-None-Match", `"x"`)
		if p.do(cond).Code != 200 {
			t.Fatalf("%s: conditional GET must be 200", c.name)
		}
	}
}

// A photo is never served without a session, and an unknown id is 404.
func TestFoodPhotoGetNeedsSessionAndKnownId(t *testing.T) {
	p := newPhotoRig(t)
	p.do(uploadReq(t, p.savedURL(), genPNG(t, 100, 100), nil))
	rec := httptest.NewRecorder()
	p.h.Authenticated().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health/foods/photo/photo:aa", nil))
	if rec.Code == 200 || strings.Contains(rec.Body.String(), "\xff\xd8\xff") {
		t.Fatalf("served without a session: %d", rec.Code)
	}
	if got := p.do(httptest.NewRequest(http.MethodGet, "/health/foods/photo/photo:nope", nil)); got.Code != 404 || got.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unknown id: %d %q", got.Code, got.Header().Get("Cache-Control"))
	}
}

// c2: a second photo is 409 and keeps the first until the page's version is quoted.
func TestFoodPhotoSecondUploadNeedsReplace(t *testing.T) {
	p := newPhotoRig(t)
	if c := p.do(uploadReq(t, p.savedURL(), genPNG(t, 300, 200), nil)).Code; c != 303 {
		t.Fatal(c)
	}
	a := p.version(t, "photo:aa")
	if c := p.do(uploadReq(t, p.savedURL(), genPNG(t, 200, 300), nil)).Code; c != 409 {
		t.Fatalf("no replace: %d", c)
	}
	if c := p.do(uploadReq(t, p.savedURL()+"?replace="+strings.Repeat("0", 64), genPNG(t, 200, 300), nil)).Code; c != 409 {
		t.Fatalf("stale replace: %d", c)
	}
	if p.version(t, "photo:aa") != a {
		t.Fatal("old photo must stay")
	}
	if c := p.do(uploadReq(t, p.savedURL()+"?replace="+a, genPNG(t, 200, 300), nil)).Code; c != 303 {
		t.Fatalf("replace with the stored version: %d", c)
	}
	if p.version(t, "photo:aa") == a {
		t.Fatal("photo must be replaced")
	}
}

// c5: Remove deletes with the stored version and refuses a stale one.
func TestFoodPhotoRemove(t *testing.T) {
	p := newPhotoRig(t)
	p.do(uploadReq(t, p.myURL(), genPNG(t, 100, 100), nil))
	id := fmt.Sprintf("health_food:%d", p.myID)
	post := func(sha string) int {
		r := httptest.NewRequest(http.MethodPost, p.myURL()+"/remove", strings.NewReader(url.Values{"sha": {sha}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return p.do(r).Code
	}
	if c := post(strings.Repeat("0", 64)); c != 409 || p.version(t, id) == "" {
		t.Fatalf("stale remove: %d", c)
	}
	if c := post(p.version(t, id)); c != 303 || p.version(t, id) != "" {
		t.Fatalf("remove: %d", c)
	}
}

// Security: cross-site, auth off, bad files, unknown and inactive foods store nothing.
func TestFoodPhotoUploadRefusals(t *testing.T) {
	p := newPhotoRig(t)
	count := func() int {
		var n int
		p.db.QueryRow(`SELECT count(*) FROM nutrition_food_photos`).Scan(&n)
		return n
	}
	png1 := genPNG(t, 50, 50)
	for _, c := range []struct {
		name string
		req  *http.Request
		want int
	}{
		{"cross-site", uploadReq(t, p.savedURL(), png1, map[string]string{"Sec-Fetch-Site": "cross-site"}), 403},
		{"foreign origin", uploadReq(t, p.savedURL(), png1, map[string]string{"Origin": "http://evil.example"}), 403},
		{"text file", uploadReq(t, p.savedURL(), []byte("hello, not an image"), nil), 415},
		{"heic", uploadReq(t, p.savedURL(), append([]byte{0, 0, 0, 24}, []byte("ftypheic\x00\x00\x00\x00heicmif1")...), nil), 415},
		{"over 8 MB", uploadReq(t, p.savedURL(), append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 9<<20)...), nil), 413},
		{"50 MP header", uploadReq(t, p.savedURL(), bombPNG(), nil), 400},
		{"unknown saved food", uploadReq(t, "/health/foods/saved/99999/photo", png1, nil), 404},
		{"unknown my food", uploadReq(t, "/health/foods/99999/photo", png1, nil), 404},
		{"GET on upload", httptest.NewRequest(http.MethodGet, p.savedURL(), nil), 405},
	} {
		// The two 403s above come from the sign-in middleware, before the route.
		rec := p.do(c.req)
		if rec.Code != c.want || (c.want != 403 && rec.Header().Get("Cache-Control") != "no-store") {
			t.Errorf("%s: %d (want %d) cache %q", c.name, rec.Code, c.want, rec.Header().Get("Cache-Control"))
		}
	}
	// Auth off: Authenticated() would serve the route with no session, so the
	// route refuses on its own, for upload and remove.
	p.h.AuthDisabled = true
	if c := p.do(uploadReq(t, p.savedURL(), png1, nil)).Code; c != 403 {
		t.Errorf("upload with auth off: %d", c)
	}
	rm := httptest.NewRequest(http.MethodPost, p.savedURL()+"/remove", strings.NewReader("sha=x"))
	rm.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if c := p.do(rm).Code; c != 403 {
		t.Errorf("remove with auth off: %d", c)
	}
	p.h.AuthDisabled = false
	if count() != 0 {
		t.Fatalf("a refused request stored %d photos", count())
	}
}

// An Inactive food and an old saved-food version take no photo.
func TestFoodPhotoInactiveAndOldVersion(t *testing.T) {
	p := newPhotoRig(t)
	f, err := p.h.Service.Repo.GetHealthFood(p.myID)
	if err != nil {
		t.Fatal(err)
	}
	f.Active = false
	if err := p.h.Service.Repo.UpdateHealthFood(f); err != nil {
		t.Fatal(err)
	}
	if c := p.do(uploadReq(t, p.myURL(), genPNG(t, 50, 50), nil)).Code; c != 404 {
		t.Fatalf("inactive my food: %d", c)
	}
	old := p.saved
	row, _ := p.h.Service.Repo.GetSavedFood(old)
	in := services.SavedFoodFormOf(row)
	in.Kcal = "250"
	if _, err := p.h.Service.EditSavedFood(t.Context(), services.DiaryActor{}, old, in); err != nil {
		t.Fatal(err)
	}
	if c := p.do(uploadReq(t, p.savedURL(), genPNG(t, 50, 50), nil)).Code; c != 404 {
		t.Fatalf("old saved-food version: %d", c)
	}
}

// Failed photo read: the route answers 200 with a transparent PNG, so the
// category icon under the <img> shows and no page or request becomes a 500.
func TestFoodPhotoGetReadErrorAnswersBlankImage(t *testing.T) {
	p := newPhotoRig(t)
	p.do(uploadReq(t, p.savedURL(), genPNG(t, 100, 100), nil))
	if _, err := p.db.Exec(`ALTER TABLE nutrition_food_photos RENAME TO nutrition_food_photos_gone`); err != nil {
		t.Fatal(err)
	}
	rec := p.do(httptest.NewRequest(http.MethodGet, "/health/foods/photo/photo:aa", nil))
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" || rec.Header().Get("Cache-Control") != "no-store" ||
		rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("read error: %d %v", rec.Code, rec.Header())
	}
	img, err := png.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, a := img.At(0, 0).RGBA(); img.Bounds().Dx() != 1 || a != 0 || bytes.Contains(rec.Body.Bytes(), []byte{0xFF, 0xD8, 0xFF}) {
		t.Fatal("want a 1x1 transparent PNG")
	}
}

// The request log never holds a food id or token: the photo route is one label.
func TestFoodPhotoRouteLabelHidesTheId(t *testing.T) {
	for _, p := range []string{"/health/foods/photo/photo:abc123", "/health/foods/photo/health_food:7"} {
		if got := routeLabel(p); got != "/health/foods/photo/:param" {
			t.Errorf("routeLabel(%q) = %q", p, got)
		}
	}
}

func bombPNG() []byte {
	var b bytes.Buffer
	b.WriteString("\x89PNG\r\n\x1a\n")
	chunk := func(typ string, data []byte) {
		binary.Write(&b, binary.BigEndian, uint32(len(data)))
		b.WriteString(typ)
		b.Write(data)
		crc := crc32.NewIEEE()
		crc.Write([]byte(typ))
		crc.Write(data)
		binary.Write(&b, binary.BigEndian, crc.Sum32())
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], 8000)
	binary.BigEndian.PutUint32(ihdr[4:], 6250)
	ihdr[8] = 8
	chunk("IHDR", ihdr)
	chunk("IDAT", []byte{0})
	return b.Bytes()
}

// GYST-245 security finding: a failed My food lookup on the photo route is a
// 500, and it must still say no-store (a photo route is never cached).
func TestMyFoodPhotoServerErrorIsNoStore(t *testing.T) {
	p := newPhotoRig(t)
	if _, err := p.db.Exec(`ALTER TABLE health_foods RENAME TO health_foods_gone`); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{p.myURL(), p.myURL() + "/remove"} {
		rec := p.do(uploadReq(t, path, genPNG(t, 50, 50), nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s: want 500, got %d", path, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control %q, want no-store", path, got)
		}
	}
}

// T8: an upload, a replace and a remove log no file name, food name, id or
// image bytes. Red if a handler logs the multipart file name or the food.
func TestFoodPhotoLogsHoldNoFileOrFoodName(t *testing.T) {
	p := newPhotoRig(t)
	var logs bytes.Buffer
	p.h.Logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p.do(uploadReq(t, p.savedURL(), genPNG(t, 100, 100), nil))
	a := p.version(t, "photo:aa")
	p.do(uploadReq(t, p.savedURL()+"?replace="+a, genPNG(t, 120, 90), nil))
	r := httptest.NewRequest(http.MethodPost, p.savedURL()+"/remove", strings.NewReader(url.Values{"sha": {p.version(t, "photo:aa")}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if c := p.do(r).Code; c != 303 {
		t.Fatalf("remove: %d", c)
	}
	got := logs.String()
	for _, bad := range []string{"x.png", "Test goulash", "Test oats", "photo:aa", "\xff\xd8\xff", "PNG"} {
		if strings.Contains(got, bad) {
			t.Errorf("log holds %q: %s", bad, got)
		}
	}
}

// After sign-out the same cookie gets no photo bytes, and a conditional GET is
// never a 304; the photo has no Last-Modified.
func TestFoodPhotoGoneAfterSignOutAndNoLastModified(t *testing.T) {
	p := newPhotoRig(t)
	p.do(uploadReq(t, p.savedURL(), genPNG(t, 100, 100), nil))
	ok := p.do(httptest.NewRequest(http.MethodGet, "/health/foods/photo/photo:aa", nil))
	if ok.Code != 200 || ok.Header().Get("Last-Modified") != "" || ok.Header().Get("ETag") != "" {
		t.Fatalf("signed in: %d %v", ok.Code, ok.Header())
	}
	if _, err := p.h.Service.RevokeSession(p.cookie.Value); err != nil {
		t.Fatal(err)
	}
	rec := p.do(httptest.NewRequest(http.MethodGet, "/health/foods/photo/photo:aa", nil))
	if rec.Code == 200 || bytes.Contains(rec.Body.Bytes(), []byte{0xFF, 0xD8, 0xFF}) {
		t.Fatalf("served after sign-out: %d", rec.Code)
	}
}

// Anything but GET or HEAD on the photo route is 405 with no-store; a malformed
// id (encoded slash, tab, health_food:1x) is 404 with no-store.
func TestFoodPhotoRouteMethodAndMalformedId(t *testing.T) {
	p := newPhotoRig(t)
	p.do(uploadReq(t, p.savedURL(), genPNG(t, 100, 100), nil))
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := p.do(httptest.NewRequest(m, "/health/foods/photo/photo:aa", nil))
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %q", m, rec.Code, rec.Header().Get("Cache-Control"))
		}
	}
	for _, id := range []string{"photo:a%2Fb", "photo:a%09b", "health_food:1x", "health_food:0"} {
		rec := p.do(httptest.NewRequest(http.MethodGet, "/health/foods/photo/"+id, nil))
		if rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "no-store" || bytes.Contains(rec.Body.Bytes(), []byte{0xFF, 0xD8, 0xFF}) {
			t.Errorf("%s: %d %q", id, rec.Code, rec.Header().Get("Cache-Control"))
		}
	}
}
