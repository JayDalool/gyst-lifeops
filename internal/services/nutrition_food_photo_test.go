package services

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"strings"
	"sync"
	"testing"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
)

// GYST-245: the photo of a saved food. Generated images, fictional foods.

func photoBytes(t *testing.T, shade uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for y := 0; y < 48; y++ {
		for x := 0; x < 64; x++ {
			img.Set(x, y, color.RGBA{shade, uint8(x * 4), uint8(y * 5), 255})
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func photoSHA(t *testing.T, s *Service, key repository.FoodKey) string {
	t.Helper()
	v, err := s.Repo.FoodPhotoVersions(context.Background(), []repository.FoodKey{key})
	if err != nil {
		t.Fatal(err)
	}
	return v[key]
}

func photoRows(t *testing.T, s *Service) int {
	t.Helper()
	var n int
	if err := savedDBs[s].QueryRow(`SELECT count(*) FROM nutrition_food_photos`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func photoAudits(t *testing.T, s *Service) []repository.AuditEvent {
	t.Helper()
	ev, err := s.Repo.RecentAuditEvents(context.Background(), 20)
	if err != nil {
		t.Fatal(err)
	}
	var out []repository.AuditEvent
	for _, e := range ev {
		if strings.HasPrefix(e.Action, "nutrition.food.photo.") {
			out = append(out, e)
		}
	}
	return out
}

// c2 (19A F3): a second photo never replaces the first silently. Red if
// SetFoodPhoto replaced on a post with no version.
func TestSetFoodPhotoReplacesOnlyWithTheStoredVersion(t *testing.T) {
	s, _ := savedSvc(t)
	f := savedFood(t, s, "photo:aa", "Test goulash", "ai_estimate", zAll, models.Nutrients{Kcal: cp(200)})
	key := repository.FoodKey{Provider: "user", ProviderID: f.ProviderID}
	ctx := context.Background()
	a, b := photoBytes(t, 10), photoBytes(t, 200)
	if err := s.SetFoodPhoto(ctx, DiaryActor{}, key, a, ""); err != nil {
		t.Fatal(err)
	}
	shaA := photoSHA(t, s, key)
	if shaA == "" {
		t.Fatal("no photo stored")
	}
	if err := s.SetFoodPhoto(ctx, DiaryActor{}, key, b, ""); !errors.Is(err, ErrPhotoExists) {
		t.Fatalf("no replace: want ErrPhotoExists, got %v", err)
	}
	if err := s.SetFoodPhoto(ctx, DiaryActor{}, key, b, strings.Repeat("0", 64)); !errors.Is(err, ErrPhotoMoved) {
		t.Fatalf("stale replace: want ErrPhotoMoved, got %v", err)
	}
	if photoSHA(t, s, key) != shaA || photoRows(t, s) != 1 {
		t.Fatal("the old photo must stay after a refused replace")
	}
	if err := s.SetFoodPhoto(ctx, DiaryActor{}, key, b, shaA); err != nil {
		t.Fatal(err)
	}
	if got := photoSHA(t, s, key); got == shaA || got == "" || photoRows(t, s) != 1 {
		t.Fatalf("replace with the stored version must store B: %q", got)
	}
}

// c4: only an existing, active food takes a photo, and bytes that are not a
// small JPEG are refused before anything is written.
func TestSetFoodPhotoRefusesUnknownInactiveAndBadBytes(t *testing.T) {
	s, _ := savedSvc(t)
	ctx := context.Background()
	f := savedFood(t, s, "photo:aa", "Test goulash", "ai_estimate", zAll, models.Nutrients{Kcal: cp(200)})
	key := repository.FoodKey{Provider: "user", ProviderID: f.ProviderID}
	if err := s.SetFoodPhoto(ctx, DiaryActor{}, repository.FoodKey{Provider: "user", ProviderID: "photo:zz"}, photoBytes(t, 1), ""); !errors.Is(err, ErrPhotoFoodGone) {
		t.Fatalf("unknown food: %v", err)
	}
	if err := s.SetFoodPhoto(ctx, DiaryActor{}, MyFoodPhotoKey(99), photoBytes(t, 1), ""); !errors.Is(err, ErrPhotoFoodGone) {
		t.Fatalf("unknown My food: %v", err)
	}
	for _, bad := range [][]byte{nil, []byte("not an image"), append([]byte{0xFF, 0xD8, 0xFF}, bytes.Repeat([]byte{1}, 20)...)} {
		if err := s.SetFoodPhoto(ctx, DiaryActor{}, key, bad, ""); !errors.Is(err, ErrPhotoRejected) {
			t.Fatalf("bad bytes: %v", err)
		}
	}
	in := post(f)
	in.Active = "0"
	if _, err := edited(t, s, f, in); err != nil {
		t.Fatal(err)
	}
	if err := s.SetFoodPhoto(ctx, DiaryActor{}, key, photoBytes(t, 1), ""); !errors.Is(err, ErrPhotoFoodGone) {
		t.Fatalf("inactive food: %v", err)
	}
	if photoRows(t, s) != 0 {
		t.Fatal("nothing may be stored")
	}
}

// c5: Remove needs the stored version; set and remove leave fixed-word audit rows.
func TestRemoveFoodPhotoAndAuditRows(t *testing.T) {
	s, _ := savedSvc(t)
	ctx := context.Background()
	f := savedFood(t, s, "photo:aa", "Test secret goulash", "ai_estimate", zAll, models.Nutrients{Kcal: cp(200)})
	key := repository.FoodKey{Provider: "user", ProviderID: f.ProviderID}
	if err := s.RemoveFoodPhoto(ctx, DiaryActor{}, key, "x"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("no photo: %v", err)
	}
	if err := s.SetFoodPhoto(ctx, DiaryActor{}, key, photoBytes(t, 5), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveFoodPhoto(ctx, DiaryActor{}, key, strings.Repeat("a", 64)); !errors.Is(err, ErrPhotoMoved) {
		t.Fatalf("stale sha: %v", err)
	}
	if err := s.RemoveFoodPhoto(ctx, DiaryActor{}, key, photoSHA(t, s, key)); err != nil {
		t.Fatal(err)
	}
	if photoRows(t, s) != 0 {
		t.Fatal("photo must be gone")
	}
	ev := photoAudits(t, s)
	if len(ev) != 2 {
		t.Fatalf("want set and remove rows, got %d", len(ev))
	}
	for _, e := range ev {
		if strings.Contains(strings.ToLower(e.Detail+e.TargetRef), "secret") || strings.Contains(e.TargetRef, "aa") {
			t.Errorf("audit row carries a name or token: %+v", e)
		}
	}
}

// c4/Q1: Inactive deletes the photo for good; Active again restores nothing.
// Red if UpdateSavedFood leaves the row.
func TestSavedFoodInactiveDeletesPhotoActiveDoesNotRestore(t *testing.T) {
	for _, withValueChange := range []bool{false, true} {
		s, _ := savedSvc(t)
		ctx := context.Background()
		f := savedFood(t, s, "photo:aa", "Test goulash", "ai_estimate", zAll, models.Nutrients{Kcal: cp(200)})
		key := repository.FoodKey{Provider: "user", ProviderID: f.ProviderID}
		if err := s.SetFoodPhoto(ctx, DiaryActor{}, key, photoBytes(t, 5), ""); err != nil {
			t.Fatal(err)
		}
		in := post(f)
		in.Active = "0"
		if withValueChange {
			in.Kcal = "210" // the new-version branch of UpdateSavedFood
		}
		out, err := edited(t, s, f, in)
		if err != nil {
			t.Fatal(err)
		}
		if photoRows(t, s) != 0 {
			t.Fatalf("valueChange=%v: photo must be deleted with Inactive", withValueChange)
		}
		if got := photoAudits(t, s); len(got) != 2 || got[0].Action != "nutrition.food.photo.remove" {
			t.Fatalf("valueChange=%v: want a remove audit row, got %+v", withValueChange, got)
		}
		in = post(out)
		in.Active = "1"
		if _, err := edited(t, s, out, in); err != nil {
			t.Fatal(err)
		}
		if photoRows(t, s) != 0 {
			t.Fatal("Active again must not restore the photo")
		}
	}
}

// A failed audit write rolls the photo back (the two commit together).
func TestSetFoodPhotoAuditFailureRollsBack(t *testing.T) {
	s, _ := savedSvc(t)
	f := savedFood(t, s, "photo:aa", "Test goulash", "ai_estimate", zAll, models.Nutrients{Kcal: cp(200)})
	key := repository.FoodKey{Provider: "user", ProviderID: f.ProviderID}
	// A control character in the actor ref fails validateAudit.
	err := s.SetFoodPhoto(context.Background(), DiaryActor{Ref: "bad ref\n"}, key, photoBytes(t, 5), "")
	if !errors.Is(err, ErrAuditInvalid) {
		t.Fatalf("want ErrAuditInvalid, got %v", err)
	}
	if photoRows(t, s) != 0 {
		t.Fatal("photo must roll back with the failed audit row")
	}
}

// GYST-245 security finding: the removal audit row of an Inactive change commits
// with the photo delete. A failed audit write must keep the photo and fail the
// save, for a saved food (both branches) and a My food.
func TestInactiveAuditFailureKeepsPhoto(t *testing.T) {
	bad := DiaryActor{Ref: "bad ref\n"} // a control character fails validateAudit
	for _, withValueChange := range []bool{false, true} {
		s, _ := savedSvc(t)
		f := savedFood(t, s, "photo:aa", "Test goulash", "ai_estimate", zAll, models.Nutrients{Kcal: cp(200)})
		key := repository.FoodKey{Provider: "user", ProviderID: f.ProviderID}
		if err := s.SetFoodPhoto(context.Background(), DiaryActor{}, key, photoBytes(t, 5), ""); err != nil {
			t.Fatal(err)
		}
		in := post(f)
		in.Active = "0"
		if withValueChange {
			in.Kcal = "210"
		}
		if _, err := s.EditSavedFood(context.Background(), bad, f.ID, in); !errors.Is(err, ErrAuditInvalid) {
			t.Fatalf("valueChange=%v: want ErrAuditInvalid, got %v", withValueChange, err)
		}
		if photoRows(t, s) != 1 {
			t.Fatalf("valueChange=%v: photo deleted although its audit row failed", withValueChange)
		}
		cur, err := s.Repo.GetSavedFood(f.ID)
		if err != nil || cur.ArchivedAt != "" || cur.SupersededAt != "" {
			t.Fatalf("valueChange=%v: the status change must roll back too: %+v %v", withValueChange, cur, err)
		}
	}

	s, _ := savedSvc(t)
	mineNew := models.HealthFood{Name: "Test shake", Serving: "1 bottle", Kcal: cp(180), Active: true}
	if err := s.Repo.CreateHealthFood(&mineNew); err != nil {
		t.Fatal(err)
	}
	id := mineNew.ID
	key := MyFoodPhotoKey(id)
	if err := s.SetFoodPhoto(context.Background(), DiaryActor{}, key, photoBytes(t, 5), ""); err != nil {
		t.Fatal(err)
	}
	mine, err := s.Repo.GetHealthFood(id)
	if err != nil {
		t.Fatal(err)
	}
	mine.Active = false
	if err := s.UpdateMyFoodAudited(bad, mine); !errors.Is(err, ErrAuditInvalid) {
		t.Fatalf("my food: want ErrAuditInvalid, got %v", err)
	}
	if photoRows(t, s) != 1 {
		t.Fatal("my food: photo deleted although its audit row failed")
	}
	if got, _ := s.Repo.GetHealthFood(id); !got.Active {
		t.Fatal("my food: still Active expected after the rollback")
	}
	// With a valid actor the delete and its row land together.
	if err := s.UpdateMyFoodAudited(DiaryActor{}, mine); err != nil {
		t.Fatal(err)
	}
	if photoRows(t, s) != 0 {
		t.Fatal("my food: photo must be deleted with Inactive")
	}
	if a := photoAudits(t, s); len(a) != 2 || a[0].Action != "nutrition.food.photo.remove" {
		t.Fatalf("my food: want a remove audit row, got %+v", a)
	}
}

// Review fix (b): set and remove run in one BEGIN IMMEDIATE transaction, so
// writers racing for the same food never get a lock-upgrade 500. Every caller
// gets a clean answer: stored, or the 409 sentinel. Red with a deferred tx.
func TestSetAndRemoveFoodPhotoUnderConcurrentWriters(t *testing.T) {
	s, _ := savedSvc(t)
	f := savedFood(t, s, "photo:cc", "Test goulash", "ai_estimate", zAll, models.Nutrients{Kcal: cp(200)})
	key := repository.FoodKey{Provider: "user", ProviderID: f.ProviderID}
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			errs <- s.SetFoodPhoto(ctx, DiaryActor{}, key, photoBytes(t, uint8(10+i*30)), "")
		}(i)
		go func() {
			defer wg.Done()
			errs <- s.RemoveFoodPhoto(ctx, DiaryActor{}, key, strings.Repeat("0", 64))
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil && !errors.Is(err, ErrPhotoExists) && !errors.Is(err, ErrPhotoMoved) && !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("unexpected error under concurrent writers: %v", err)
		}
	}
	if photoRows(t, s) != 1 {
		t.Fatalf("want exactly one photo, got %d", photoRows(t, s))
	}
}
