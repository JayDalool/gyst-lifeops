package handlers

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// AI food camera review and save (Issue #211). Analyze (food_photo.go) returns
// what the model identified plus a one-time nonce. Nothing is saved until
// POST /health/nutrition/photo/confirm carries that nonce with the items Jay
// reviewed. The AI's gram and nutrition estimates stay on the server, keyed by
// the nonce, so the stored "AI estimate" cannot be edited from the browser. The nonce doubles
// as the meal's idempotency key.

const (
	// cameraNonceTTL is longer than the 2 minutes of 09 §C: that figure is for
	// a confirmation page, while this nonce must outlive editing a review.
	cameraNonceTTL     = 15 * time.Minute
	cameraMaxNonces    = 50
	cameraConfirmBytes = 32 << 10
)

const (
	nonceFresh = iota
	nonceInflight
	nonceUsed
)

type cameraNonce struct {
	session string
	expires time.Time
	est     []*float64
	// estNut is the AI's own nutrition per item (at est's grams), parallel to
	// est. Set only for items with no database match (GYST-180); nil otherwise.
	estNut []*models.Nutrients
	aiFood []bool // the item's server-held match is an AI food
	state  int
}

// cameraStore holds issued nonces in memory. The zero value is ready. A
// restart drops them, which only means the photo is analysed again.
type cameraStore struct {
	mu sync.Mutex
	m  map[string]*cameraNonce
}

// sessionKey is what the store keeps in place of the raw session token.
func sessionKey(session string) string {
	sum := sha256.Sum256([]byte("camera-nonce:" + session))
	return hex.EncodeToString(sum[:])
}

func (c *cameraStore) issue(session string, est []*float64, now time.Time) string {
	return c.issueWithNutrition(session, est, nil, now)
}

func (c *cameraStore) issueWithNutrition(session string, est []*float64, estNut []*models.Nutrients, now time.Time) string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	nonce := hex.EncodeToString(b)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]*cameraNonce{}
	}
	for k, v := range c.m {
		if now.After(v.expires) {
			delete(c.m, k)
		}
	}
	if len(c.m) >= cameraMaxNonces { // drop the soonest to expire
		var oldest string
		for k, v := range c.m {
			if oldest == "" || v.expires.Before(c.m[oldest].expires) {
				oldest = k
			}
		}
		delete(c.m, oldest)
	}
	c.m[nonce] = &cameraNonce{session: sessionKey(session), expires: now.Add(cameraNonceTTL), est: est, estNut: estNut}
	return nonce
}

func (c *cameraStore) setAIFood(nonce string, v []bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := c.m[nonce]; n != nil {
		n.aiFood = v
	}
}

type claimResult int

const (
	claimOK claimResult = iota
	claimInvalid
	claimInflight // the first confirm is still saving
	claimAlready  // already saved
)

// claim marks a fresh nonce in flight. A nonce that is unknown, expired or
// issued to another session is invalid; one already in flight or used is
// "already".
func (c *cameraStore) claim(nonce, session string, now time.Time) (*cameraNonce, claimResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.m[nonce]
	if n == nil || now.After(n.expires) || n.session != sessionKey(session) {
		return nil, claimInvalid
	}
	switch n.state {
	case nonceInflight:
		return n, claimInflight
	case nonceUsed:
		return n, claimAlready
	}
	n.state = nonceInflight
	return n, claimOK
}

func (c *cameraStore) finish(nonce string, saved bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := c.m[nonce]; n != nil {
		if saved {
			n.state = nonceUsed
		} else {
			n.state = nonceFresh
		}
	}
}

// photoMatch is a candidate from GYST's own foods, per 100 g, to prefill the
// review. Values come from the database or label, never from the model.
type photoMatch struct {
	Ref    string           `json:"food_ref"` // "nf:<id>"
	Name   string           `json:"name"`
	Source string           `json:"source"` // "My foods" or "database"
	Per100 models.Nutrients `json:"per_100g"`
	AI     map[string]bool  `json:"ai,omitempty"` // values the AI gave, by name
	// Unit is "serving" for a My food with no weight (PerServing x servings;
	// Per100 is empty); absent means grams, scaled from Per100, so a gram row's
	// JSON is the page it was before GYST-181. Serving and Note are set only for
	// the serving unit; Note says what is missing.
	Unit       string            `json:"unit,omitempty"`
	PerServing *models.Nutrients `json:"per_serving,omitempty"`
	Serving    string            `json:"serving,omitempty"`
	Note       string            `json:"note,omitempty"`
	// Picture is set only in the find list (GYST-243, GYST-242 contract item 4):
	// the review JSON keeps its bytes. food-camera.js clones the tile for Icon.
	Picture *foodPicture `json:"picture,omitempty"`
}

type photoReviewItem struct {
	healthcoach.FoodPhotoItem
	Idx   int         `json:"idx"`
	Match *photoMatch `json:"match"`
	// AskGrams: low confidence or likely hidden. The review leaves grams
	// blank so Jay must type a value; the estimate is still kept server-side.
	AskGrams bool `json:"ask_grams"`
}

type photoReview struct {
	Items         []photoReviewItem `json:"items"`
	Uncertainties []string          `json:"uncertainties"`
	Questions     []string          `json:"questions"`
	Nonce         string            `json:"nonce"`
}

// buildPhotoReview matches each identified name against GYST's foods and
// issues the nonce. A food with a per-100 g match takes the database values and
// the AI's own macros are discarded here, so they never reach the browser or
// the nonce (GYST-180, criterion 2). A food with no match carries the AI's
// estimate, kept server-side beside the grams it is for, and shown labelled as
// an AI estimate; with no estimate either, the review asks Jay for the values.
func (h *Handler) buildPhotoReview(r *http.Request, res healthcoach.FoodPhotoResult) photoReview {
	out := photoReview{Items: make([]photoReviewItem, 0, len(res.Items)), Uncertainties: res.Uncertainties, Questions: res.Questions}
	// GYST-304: the stored estimates below cover every model item, so each kept
	// row keeps its original Idx; confirm reads the estimate that belongs to it,
	// never a neighbour's, whichever items the merge leaves out.
	keep, notes := mergePhotoItems(res.Items)
	out.Uncertainties = append(append([]string{}, res.Uncertainties...), notes...)
	kept := make(map[int]bool, len(keep))
	for _, i := range keep {
		kept[i] = true
	}
	est := make([]*float64, len(res.Items))
	estNut := make([]*models.Nutrients, len(res.Items))
	aiFood := make([]bool, len(res.Items))
	for i, it := range res.Items {
		est[i] = it.EstGrams
		match := h.matchFood(r, it.Name)
		aiFood[i] = match != nil && match.AI != nil
		if match != nil || it.EstGrams == nil {
			it.Est = nil
		}
		if it.Est != nil {
			kcal, p, c, f := it.Est.Kcal, it.Est.ProteinG, it.Est.CarbsG, it.Est.FatG
			estNut[i] = &models.Nutrients{Kcal: &kcal, ProteinG: &p, CarbsG: &c, FatG: &f}
		}
		if !kept[i] {
			continue
		}
		out.Items = append(out.Items, photoReviewItem{FoodPhotoItem: it, Idx: i, Match: match, AskGrams: it.Confidence < 0.5 || !it.Visible})
	}
	out.Nonce = h.camera.issueWithNutrition(sessionToken(r), est, estNut, h.Service.Now())
	h.camera.setAIFood(out.Nonce, aiFood)
	return out
}

// per100Of is a catalogue food's nutrients per 100 g, when that can be known.
func per100Of(f models.NutritionFood) (models.Nutrients, bool) {
	per := f.Nutrients
	switch {
	case f.Basis == "per_100g":
	case f.Basis == "per_serving" && f.ServingGrams != nil && *f.ServingGrams > 0:
		per = scalePer(f.Nutrients, 100 / *f.ServingGrams)
	default:
		return per, false
	}
	return per, per.Any()
}

// rawOK lists the foods people eat raw, where a database row named "<item>,
// raw" describes what is on the plate. For anything else (rice, chicken, beef,
// pasta) a photo shows a cooked food, and the raw row has about a third of the
// calories: it is never offered (GYST-194, Jay's answer to Q3).
var rawOK = map[string]bool{
	"apple": true, "apricot": true, "avocado": true, "banana": true, "blackberry": true, "blueberry": true,
	"cantaloupe": true, "carrot": true, "celery": true, "cherry": true, "cucumber": true, "grape": true, "grapefruit": true,
	"honeydew": true, "kiwi": true, "lemon": true, "lettuce": true, "lime": true, "mango": true, "melon": true,
	"nectarine": true, "orange": true, "peach": true, "pear": true, "pineapple": true, "plum": true, "pomegranate": true,
	"raspberry": true, "spinach": true, "strawberry": true, "tomato": true, "watermelon": true,
}

// singularOf is a rough English singular, enough for the food words the
// databases use ("bananas", "strawberries", "tomatoes").
func singularOf(w string) string {
	switch {
	case strings.HasSuffix(w, "ies"):
		return strings.TrimSuffix(w, "ies") + "y"
	case strings.HasSuffix(w, "oes"):
		return strings.TrimSuffix(w, "es")
	case strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss"):
		return strings.TrimSuffix(w, "s")
	}
	return w
}

// matchNames lists the exact catalogue names a photo item may take its
// nutrition from, best first: the item itself, "<item>, nfs" (FNDDS "not
// further specified"), and "<item>, raw" only for rawOK foods. Singular and
// plural both count, since the databases use "Banana, raw" and "Bananas, raw".
func matchNames(item string) []string {
	base := services.NormalizeFoodName(item)
	if base == "" {
		return nil
	}
	one := singularOf(base)
	forms := []string{base}
	if one != base {
		forms = append(forms, one)
	} else {
		forms = append(forms, base+"s")
	}
	var out []string
	for _, suffix := range []string{"", ", nfs", ", raw"} {
		for _, f := range forms {
			if rawName(f + suffix) {
				// Any candidate that names a raw row, the item as typed included,
				// needs a raw-eaten food: "chicken breast, raw" from a vision model
				// must not prefill raw values for a cooked plate.
				if stem := strings.TrimSuffix(f+suffix, ", raw"); !rawOK[stem] && !rawOK[singularOf(stem)] {
					continue
				}
			}
			out = append(out, f+suffix)
		}
	}
	return out
}

func rawName(n string) bool { return strings.HasSuffix(n, ", raw") }

// matchFood prefills nutrition only from a database row whose whole name is the
// item (or its nfs/raw form, see matchNames). The old rule took the first
// search hit, which with a full catalogue turns "egg" into "Eggnog" and "milk"
// into "Milk, human". With no such row there is no match: Jay picks with Swap.
func (h *Handler) matchFood(r *http.Request, name string) *photoMatch {
	names := matchNames(name)
	if len(names) == 0 {
		return nil
	}
	// A gram-eligible My food on the item's own name comes first (GYST-181).
	if mine, err := h.Service.MyFoodsByName(name); err == nil {
		for _, f := range mine {
			if m, ok := matchOfMyFood(f); ok && m.Unit == "" {
				return &m
			}
		}
	}
	foods, err := h.Service.CatalogueFoodsByName(r.Context(), names)
	if err != nil {
		return nil
	}
	pick := func(want string, ok func(models.NutritionFood) bool) *photoMatch {
		for _, f := range foods { // foods are in source order
			if f.NormalizedName != want || !ok(f.NutritionFood) {
				continue
			}
			if m, ok := matchOf(f); ok {
				return &m
			}
		}
		return nil
	}
	// The owner's own saved food, then the database (every name form), then an
	// AI-saved food; a saved food only on the photo's own name (GYST-236).
	base := services.NormalizeFoodName(name)
	if m := pick(base, func(f models.NutritionFood) bool { return f.SavedFood() && !f.Estimated().Any() }); m != nil {
		return m
	}
	for _, want := range names {
		if m := pick(want, func(f models.NutritionFood) bool { return !f.SavedFood() }); m != nil {
			return m
		}
	}
	return pick(base, models.NutritionFood.SavedFood)
}

// foodSource is the one text for where a catalogue food's numbers come from.
func foodSource(f models.NutritionFood) string {
	switch {
	case f.SavedFood() && f.Estimated().Any():
		return "My foods, AI estimate"
	case f.SavedFood():
		return "My foods"
	}
	return "database"
}

// aiPartNote names the AI values of a saved food that only partly is the AI's
// ("AI: protein, fat"), and is empty when all its present values are, or none.
func aiPartNote(f models.NutritionFood) string {
	e := f.Estimated()
	if !e.Any() {
		return ""
	}
	var ai []string
	rest := false
	for _, v := range []struct {
		name    string
		ai, has bool
	}{{"calories", e.Kcal, f.Kcal != nil}, {"protein", e.ProteinG, f.ProteinG != nil}, {"carbs", e.CarbsG, f.CarbsG != nil}, {"fat", e.FatG, f.FatG != nil}} {
		switch {
		case v.ai:
			ai = append(ai, v.name)
		case v.has:
			rest = true
		}
	}
	if !rest {
		return ""
	}
	return " (AI: " + strings.Join(ai, ", ") + ")"
}

// missingWeightNote is the line under a serving row of a My food with no weight.
const missingWeightNote = "No serving weight yet. A meal photo can only match foods with a weight in grams. You can still log this one by the serving."

// matchOfMyFood offers a My food by grams when it has a weight and calories,
// else by the serving with the missing-weight line (GYST-181).
func matchOfMyFood(f services.FoodChoice) (photoMatch, bool) {
	hf := models.HealthFood{Active: true, ServingGrams: f.ServingGrams, Kcal: f.Kcal, ProteinG: f.ProteinG, CarbsG: f.CarbsG, FatG: f.FatG, FiberG: f.FiberG}
	if per, ok := services.MyFoodPer100(hf); ok {
		return photoMatch{Ref: f.Ref, Name: f.Name, Source: "My foods", Per100: per}, true
	}
	if services.MyFoodServingOnly(hf) {
		n := f.Nutrients
		return photoMatch{Ref: f.Ref, Name: f.Name, Source: "My foods", Unit: "serving", PerServing: &n, Serving: f.ServingLabel, Note: missingWeightNote}, true
	}
	return photoMatch{}, false
}

func matchOf(f services.FoodChoice) (photoMatch, bool) {
	if strings.HasPrefix(f.Ref, "hf:") {
		return matchOfMyFood(f)
	}
	per, ok := per100Of(f.NutritionFood)
	if !ok {
		return photoMatch{}, false
	}
	e := f.Estimated()
	m := photoMatch{Ref: f.Ref, Name: f.Name, Source: foodSource(f.NutritionFood), Per100: per}
	if e.Any() {
		m.AI = map[string]bool{"kcal": e.Kcal, "protein_g": e.ProteinG, "carbs_g": e.CarbsG, "fat_g": e.FatG}
	}
	return m, true
}

func scalePer(n models.Nutrients, k float64) models.Nutrients {
	m := func(v *float64) *float64 {
		if v == nil {
			return nil
		}
		x := *v * k
		return &x
	}
	return models.Nutrients{Kcal: m(n.Kcal), ProteinG: m(n.ProteinG), CarbsG: m(n.CarbsG), FatG: m(n.FatG), FiberG: m(n.FiberG)}
}

type cameraConfirmItem struct {
	Idx     *int     `json:"idx"`
	FoodRef string   `json:"food_ref"` // set only while the values are the untouched prefill
	Name    string   `json:"name"`
	Grams   float64  `json:"grams"`
	Kcal    *float64 `json:"kcal"`
	P       *float64 `json:"protein_g"`
	C       *float64 `json:"carbs_g"`
	F       *float64 `json:"fat_g"`
	Fib     *float64 `json:"fiber_g"`
	// Unit is absent or "g" for a gram row (an older cached script posts none),
	// or "serving" for a My food with no weight, with Servings (GYST-181).
	Unit     string   `json:"unit"`
	Servings *float64 `json:"servings"`
}

type cameraConfirm struct {
	Nonce string              `json:"nonce"`
	Slot  string              `json:"slot"`
	Items []cameraConfirmItem `json:"items"`
	// Portion is the whole-meal slider; absent means x1. A text value fails to
	// decode and is refused with the other unreadable reviews.
	Portion *float64 `json:"portion"`
	// Script names the review script; only an exact match stores the per-value
	// decision (GYST-195). It never carries a value.
	Script string `json:"script"`
}

// healthFoodPhotoConfirm saves a reviewed photo meal: POST
// /health/nutrition/photo/confirm with JSON.
func (h *Handler) healthFoodPhotoConfirm(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		methodNotAllowed(w)
		return
	}
	if requireSameOrigin(w, r) {
		return
	}
	var in cameraConfirm
	r.Body = http.MaxBytesReader(w, r.Body, cameraConfirmBytes)
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSONError(w, http.StatusBadRequest, "That review could not be read. Take the photo again.")
		return
	}
	n, res := h.camera.claim(in.Nonce, sessionToken(r), h.Service.Now())
	switch res {
	case claimInvalid:
		writeJSONError(w, http.StatusGone, "This review expired. Take the photo again.")
		return
	case claimInflight:
		writeJSONError(w, http.StatusConflict, "Still saving\u2026")
		return
	case claimAlready:
		writeCameraDone(w, true)
		return
	}
	saved := false
	defer func() { h.camera.finish(in.Nonce, saved) }()

	if in.Slot == "" {
		in.Slot = slotForHour(h.Service.Now().In(h.Service.Location()).Hour())
	}
	meal := services.CameraMeal{IdempotencyKey: in.Nonce, MealSlot: in.Slot, Portion: in.Portion,
		Decide: in.Script == services.CameraReviewScript}
	seen := map[int]bool{}
	seenName := map[string]bool{}
	for _, it := range in.Items {
		if it.Idx != nil {
			if seen[*it.Idx] {
				writeJSONError(w, http.StatusBadRequest, "Check the review: the same photo item appears twice.")
				return
			}
			seen[*it.Idx] = true
			// GYST-304: two photo rows of one food would be saved as two entries.
			// Only rows from the photo (with idx) are compared: a row Jay added by
			// hand, or food already in the diary, is his to repeat.
			if k := photoName(it.Name); k != "" {
				if seenName[k] {
					writeJSONError(w, http.StatusBadRequest, "Check the review: "+plainName(it.Name)+" is listed twice. Change the grams of one, or remove one. Nothing was saved.")
					return
				}
				seenName[k] = true
			}
			if *it.Idx < 0 || *it.Idx >= len(n.est) {
				writeJSONError(w, http.StatusBadRequest, "Check the review: unknown photo item.")
				return
			}
		}
		if it.Unit != "" && it.Unit != "g" && it.Unit != "serving" {
			writeJSONError(w, http.StatusBadRequest, "Check the review: unknown unit.")
			return
		}
		ci := services.CameraItem{Name: it.Name, Grams: it.Grams,
			Nutrients: models.Nutrients{Kcal: it.Kcal, ProteinG: it.P, CarbsG: it.C, FatG: it.F, FiberG: it.Fib}}
		if it.Idx != nil && *it.Idx >= 0 && *it.Idx < len(n.est) {
			ci.AIEstGrams = n.est[*it.Idx]
			if *it.Idx < len(n.estNut) {
				ci.AIEstNutrients = n.estNut[*it.Idx]
			}
		}
		if err := h.linkPrefill(&ci, it.FoodRef, it.Unit, it.Servings); err != nil {
			writeJSONError(w, http.StatusBadRequest, "Check the review: "+err.Error()+".")
			return
		}
		if it.Idx != nil && ci.FoodID == nil && ci.MyFood == nil && *it.Idx < len(n.aiFood) && n.aiFood[*it.Idx] {
			writeJSONError(w, http.StatusBadRequest, "Check the review: pick this food again with Swap.")
			return
		}
		// GYST-241 P2: a saved AI food that did not link (swapped or added, or its
		// link lost) would store the owner's numbers without the AI label.
		if ci.FoodID == nil && ci.MyFood == nil && h.aiSavedFoodItem(r, it.FoodRef, it.Name) {
			writeJSONError(w, http.StatusBadRequest, "Check the review: pick this food again with Swap.")
			return
		}
		meal.Items = append(meal.Items, ci)
	}
	out, err := h.Service.AddCameraMeal(r.Context(), diaryActor(r), meal)
	var invalid *services.HealthValidationError
	switch {
	case errors.As(err, &invalid):
		writeJSONError(w, http.StatusBadRequest, "Check the review: "+invalid.Error()+".")
		return
	case err != nil:
		h.log().Error("camera meal save failed", "request_id", requestIDFrom(r.Context()))
		writeJSONError(w, http.StatusInternalServerError, "Could not save the meal. Nothing was saved. Try again.")
		return
	}
	saved = true
	writeCameraDone(w, !out.Created)
}

func writeCameraDone(w http.ResponseWriter, already bool) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	redirect := diaryPage + "?added=1#diary"
	if already {
		redirect = diaryPage + "?dup=1#diary"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "already": already, "redirect": redirect})
}

// errDatabaseMacros is the refusal for a posted nutrient that disagrees with
// the database food it claims to come from.
var errDatabaseMacros = errors.New("nutrition of a database food can't be edited; change the grams instead")

// linkPrefill points the item at the catalogue food it was prefilled from. The
// nutrition of such an item is the database's, so the server computes it from
// the grams and stores its own figure: a posted value that differs by more than
// the review's rounding is refused (never silently kept as "user"), and one
// that is close is replaced. A ref that does not resolve (unknown, superseded,
// archived, a My food) is ignored and the item stays Jay's own free-form row.
// GYST-179: a forged or edited value is never attributed to the database.
// aiSavedFoodItem says the item is an AI-estimated saved food: the food its
// ref names, or else the one its typed name matches. Such an item must link to
// the food (GYST-241 P2); otherwise its AI values would be saved unlabelled.
func (h *Handler) aiSavedFoodItem(r *http.Request, ref, name string) bool {
	kind, raw, _ := strings.Cut(ref, ":")
	if id, err := strconv.ParseInt(raw, 10, 64); kind == "nf" && err == nil && id > 0 {
		if f, err := h.Service.Repo.GetNutritionFood(id); err == nil && f.SavedFood() && f.Estimated().Any() {
			return true
		}
	}
	m := h.matchFood(r, name)
	return m != nil && m.AI != nil
}

// errMyFoodChanged is the refusal for a My food that no longer fits the row the
// review showed (edited, weight added or cleared, switched off, deleted).
var errMyFoodChanged = errors.New("this food changed. Pick it again with Swap")

// linkMyFood links a row to the live My food it names. The server computes the
// figure from the live row (per 100 g at the grams, or per serving at the
// servings) and refuses a posted nutrient that is off by more than the review's
// rounding, so a stale or forged value is never saved as the owner's numbers.
// The mirror version itself is written with the meal, in one transaction.
func (h *Handler) linkMyFood(ci *services.CameraItem, id int64, unit string, servings *float64) error {
	hf, err := h.Service.Repo.GetHealthFood(id)
	if err != nil || !hf.Active {
		return errMyFoodChanged
	}
	if unit == "serving" {
		if !services.MyFoodServingOnly(hf) {
			return errMyFoodChanged
		}
		if servings == nil || math.IsNaN(*servings) || math.IsInf(*servings, 0) || *servings <= 0 {
			return errors.New("servings must be more than 0")
		}
		sv := math.Round(*servings*100) / 100
		if sv <= 0 {
			return errors.New("servings must be more than 0")
		}
		per := models.Nutrients{Kcal: hf.Kcal, ProteinG: hf.ProteinG, CarbsG: hf.CarbsG, FatG: hf.FatG, FiberG: hf.FiberG}
		if services.NutrientsContradict(ci.Nutrients, services.CameraScale(per, *servings, 1)) {
			return errMyFoodChanged
		}
		ci.Unit, ci.Servings = "serving", sv
		ci.Nutrients = services.RoundNutrients(services.CameraScale(per, sv, 1))
		ci.MyFood = &hf
		return nil
	}
	per, ok := services.MyFoodPer100(hf)
	if !ok {
		return errMyFoodChanged
	}
	if services.NutrientsContradict(ci.Nutrients, services.CameraScale(per, ci.Grams, 100)) {
		return errMyFoodChanged
	}
	ci.Nutrients = services.RoundNutrients(services.CameraScale(per, services.Round1(ci.Grams), 100))
	ci.MyFood = &hf
	return nil
}

func (h *Handler) linkPrefill(ci *services.CameraItem, ref, unit string, servings *float64) error {
	kind, raw, _ := strings.Cut(ref, ":")
	id, err := strconv.ParseInt(raw, 10, 64)
	if unit == "serving" && (kind != "hf" || err != nil || id <= 0) {
		return errors.New("servings are only for a My food with no weight")
	}
	if kind == "hf" && err == nil && id > 0 {
		return h.linkMyFood(ci, id, unit, servings)
	}
	if kind != "nf" || err != nil || id <= 0 {
		return nil
	}
	f, err := h.Service.Repo.GetNutritionFood(id)
	// A saved food that was changed or made Inactive while the review was open
	// still links to the exact (immutable) version the review showed. Dropping
	// the link would store its AI numbers as the owner's (GYST-236 B2).
	stale := f.SupersededAt != "" || f.ArchivedAt != ""
	if err != nil || (stale && !f.SavedFood()) ||
		(f.Provider == "user" && strings.HasPrefix(f.ProviderID, "health_food:")) {
		return nil
	}
	per, ok := per100Of(f)
	if !ok {
		return nil
	}
	// The script scales the grams as typed; the stored grams are rounded to 0.1
	// first, so compare against the posted grams and store from the rounded.
	if services.NutrientsContradict(ci.Nutrients, services.CameraScale(per, ci.Grams, 100)) {
		return errDatabaseMacros
	}
	ci.Nutrients = services.RoundNutrients(services.CameraScale(per, services.Round1(ci.Grams), 100))
	foodID, ver := f.ID, f.Version
	ci.FoodID, ci.FoodVersion, ci.NutritionProv = &foodID, &ver, f.DataProvenance
	return nil
}

const (
	photoFoodsBytes   = 1 << 10
	photoFoodsResults = 8
)

// healthFoodPhotoFoods searches the catalogue for the review's Swap and Add: POST
// /health/nutrition/photo/foods with {"q": "..."}. POST with a body, not a URL,
// so the search text never reaches a proxy log or the browser history; nothing
// is logged here and nothing is written. No AI is called.
func (h *Handler) healthFoodPhotoFoods(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		methodNotAllowed(w)
		return
	}
	if requireSameOrigin(w, r) {
		return
	}
	var in struct {
		Q string `json:"q"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, photoFoodsBytes)
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "That search is too long.")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "That search could not be read.")
		return
	}
	found, err := h.Service.SearchPhotoFoods(r.Context(), in.Q)
	var invalid *services.HealthValidationError
	switch {
	case errors.As(err, &invalid):
		writeJSONError(w, http.StatusBadRequest, "Type 1 to 80 characters to search.")
		return
	case err != nil:
		h.log().Error("camera food search failed", "request_id", requestIDFrom(r.Context()))
		writeJSONError(w, http.StatusInternalServerError, "Search is not available right now.")
		return
	}
	out := make([]photoMatch, 0, photoFoodsResults)
	var matched []services.FoodChoice
	var keys []repository.FoodKey
	for _, f := range found {
		if _, ok := matchOf(f); !ok { // only foods a gram row can be scaled from
			continue
		}
		matched = append(matched, f)
		if k, ok := foodKeyOf(f.Provider, f.ProviderID); ok && !strings.HasPrefix(f.Ref, "hf:") {
			keys = append(keys, k)
		}
		if len(matched) == photoFoodsResults {
			break
		}
	}
	pics := h.foodPictures(r.Context(), keys)
	for _, f := range matched {
		m, _ := matchOf(f)
		pic := otherPicture()
		if k, ok := foodKeyOf(f.Provider, f.ProviderID); ok && !strings.HasPrefix(f.Ref, "hf:") {
			pic = pics.of(k)
		}
		m.Picture = &pic
		out = append(out, m)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(out)
}
