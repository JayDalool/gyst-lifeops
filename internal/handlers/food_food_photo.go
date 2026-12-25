package handlers

import (
	"bytes"
	"database/sql"
	"errors"
	"image"
	"image/png"
	"net/http"
	"net/url"
	"strconv"

	"lifeops-tracker/internal/imageintake"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// The photo of a saved food (GYST-245). Every response and POST here sends
// Cache-Control: no-store, never an ETag, so a photo is not kept by the browser
// after sign-out and never answered with a 304.

const foodPhotoUploadField = "photo"

// blankPNG is the answer to a photo read that failed: a 1x1 transparent image,
// so the category icon under the <img> shows and the page never gets a 500
// (Jay's rule on GYST-242 and GYST-245).
var blankPNG = func() []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 1, 1)))
	return b.Bytes()
}()

// foodPhotoGet serves GET /health/foods/photo/{provider_id}: the stored JPEG to
// a signed-in session (the middleware refuses every other request).
func (h *Handler) foodPhotoGet(w http.ResponseWriter, r *http.Request, providerID string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		methodNotAllowed(w)
		return
	}
	p, err := h.Service.Repo.FoodPhoto(r.Context(), repository.FoodKey{Provider: "user", ProviderID: providerID})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		notFound(w, r)
		return
	case err != nil:
		// One line, no id or food name.
		h.log().Error("food photo not read; the icon shows", "event", "food.photo.read_failed")
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(blankPNG)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Length", strconv.Itoa(len(p.JPEG)))
	_, _ = w.Write(p.JPEG)
}

// foodPhotoPost handles POST .../photo (upload) and .../photo/remove for the
// food behind key. editURL is where the answer goes back to.
func (h *Handler) foodPhotoPost(w http.ResponseWriter, r *http.Request, key repository.FoodKey, editURL string, remove bool) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		methodNotAllowed(w)
		return
	}
	// Same-origin before the body is read, so a cross-site post costs nothing.
	if requireSameOrigin(w, r) {
		return
	}
	// Authenticated() serves every route with no session when auth is off, so
	// a write of a personal photo checks for itself: auth off refuses, and the
	// cookie must name a live session right now.
	if h.AuthDisabled || h.Service.ValidateSession(sessionToken(r)) != nil {
		http.Error(w, "sign in to change a photo", http.StatusForbidden)
		return
	}
	actor := diaryActor(r)
	if remove {
		r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		err := h.Service.RemoveFoodPhoto(r.Context(), actor, key, r.PostForm.Get("sha"))
		h.foodPhotoDone(w, r, editURL, "removed", err)
		return
	}
	if !h.foodPhotoMu.TryLock() {
		http.Error(w, "another photo is being saved; try again in a moment", http.StatusTooManyRequests)
		return
	}
	defer h.foodPhotoMu.Unlock()
	jpegBytes, err := imageintake.ReadUploadAs(w, r, foodPhotoUploadField, imageintake.StoredPhoto)
	if err != nil {
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, imageintake.ErrTooLarge):
			status = http.StatusRequestEntityTooLarge
		case errors.Is(err, imageintake.ErrUnsupported):
			status = http.StatusUnsupportedMediaType
		}
		// imageintake errors are fixed, user-safe sentences; nothing is logged
		// from the file.
		http.Error(w, err.Error(), status)
		return
	}
	err = h.Service.SetFoodPhoto(r.Context(), actor, key, jpegBytes, r.URL.Query().Get("replace"))
	h.foodPhotoDone(w, r, editURL, "set", err)
}

func (h *Handler) foodPhotoDone(w http.ResponseWriter, r *http.Request, editURL, word string, err error) {
	switch {
	case err == nil:
		http.Redirect(w, r, editURL+"?photo="+url.QueryEscape(word), http.StatusSeeOther)
	case errors.Is(err, services.ErrPhotoFoodGone), errors.Is(err, sql.ErrNoRows):
		notFound(w, r)
	case errors.Is(err, services.ErrPhotoExists), errors.Is(err, services.ErrPhotoMoved):
		http.Error(w, "this food's photo changed; reload the page and try again", http.StatusConflict)
	default:
		serverError(w, err)
	}
}

// myFoodPhoto routes /health/foods/{id}/photo[/remove]. An unknown or Inactive
// My food is 404 before any body is read.
func (h *Handler) myFoodPhoto(w http.ResponseWriter, r *http.Request, rawID string, remove bool) {
	id, ok := parseID(rawID)
	if !ok {
		notFound(w, r)
		return
	}
	f, err := h.Service.Repo.GetHealthFood(id)
	if err != nil || !f.Active {
		// no-store before any write, also on the 500 path (GYST-245 security finding).
		w.Header().Set("Cache-Control", "no-store")
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			serverError(w, err)
			return
		}
		notFound(w, r)
		return
	}
	h.foodPhotoPost(w, r, services.MyFoodPhotoKey(id), "/health/foods/"+strconv.FormatInt(id, 10), remove)
}

// savedFoodPhoto routes /health/foods/saved/{id}/photo[/remove]. Only the
// current version of a saved food opens.
func (h *Handler) savedFoodPhoto(w http.ResponseWriter, r *http.Request, rawID string, remove bool) {
	id, ok := parseID(rawID)
	if !ok {
		notFound(w, r)
		return
	}
	key, err := h.Service.SavedFoodPhotoKey(id)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		notFoundOrError(w, err)
		return
	}
	h.foodPhotoPost(w, r, key, "/health/foods/saved/"+strconv.FormatInt(id, 10), remove)
}
