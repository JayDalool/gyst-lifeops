package services

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image/jpeg"
	"strconv"
	"strings"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
)

// One photo per saved food (GYST-245). The image arrives already normalised by
// imageintake.StoredPhoto; this file decides whether it may be kept.

var (
	ErrPhotoExists   = repository.ErrPhotoExists
	ErrPhotoMoved    = repository.ErrPhotoMoved
	ErrPhotoFoodGone = repository.ErrPhotoFoodGone
	// ErrPhotoRejected means the bytes are not a JPEG this service made: a
	// caller bug, never user input, so it is not shown to the user.
	ErrPhotoRejected = errors.New("photo bytes rejected")
)

// MyFoodPhotoKey is the photo key of a typed My food.
func MyFoodPhotoKey(id int64) repository.FoodKey {
	return repository.FoodKey{Provider: "user", ProviderID: "health_food:" + strconv.FormatInt(id, 10)}
}

// photoAuditTarget is a fixed-shape target: a My food's number, or the word
// "saved_food". A saved photo food's token is never put in the audit log.
func photoAuditTarget(key repository.FoodKey) string {
	if strings.HasPrefix(key.ProviderID, "health_food:") {
		return key.ProviderID
	}
	return "saved_food"
}

// SavedFoodPhotoKey resolves the id in a saved-food URL to the food's photo
// key. Only the current version opens: any other row is sql.ErrNoRows.
func (s *Service) SavedFoodPhotoKey(id int64) (repository.FoodKey, error) {
	f, err := s.SavedFoodForPage(id)
	if err != nil {
		return repository.FoodKey{}, err
	}
	return repository.FoodKey{Provider: f.Provider, ProviderID: f.ProviderID}, nil
}

// SetFoodPhoto keeps jpegBytes as the photo of key. With no photo yet it
// inserts. With one, it replaces only when replaceSHA is the stored version
// (19A F3): no replaceSHA is ErrPhotoExists, a stale one ErrPhotoMoved, and the
// old photo stays. The food must exist and be active. The photo row and its
// audit row commit together; a failed audit rolls the photo back.
func (s *Service) SetFoodPhoto(ctx context.Context, actor DiaryActor, key repository.FoodKey, jpegBytes []byte, replaceSHA string) error {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpegBytes))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 800 || cfg.Height > 800 ||
		len(jpegBytes) > 250000 || len(jpegBytes) < 3 || jpegBytes[0] != 0xFF || jpegBytes[1] != 0xD8 || jpegBytes[2] != 0xFF {
		return ErrPhotoRejected
	}
	sum := sha256.Sum256(jpegBytes)
	p := repository.Photo{JPEG: jpegBytes, Width: cfg.Width, Height: cfg.Height, SHA256: hex.EncodeToString(sum[:])}
	return s.Repo.SetFoodPhoto(ctx, key, p, replaceSHA, clock.FormatInstant(s.Now()),
		s.photoAudit(actor, AuditActionNutritionFoodPhotoSet, photoAuditTarget(key), "photo kept"))
}

// RemoveFoodPhoto deletes the photo of key when sha is its stored version.
// No photo is sql.ErrNoRows; a different version is ErrPhotoMoved.
func (s *Service) RemoveFoodPhoto(ctx context.Context, actor DiaryActor, key repository.FoodKey, sha string) error {
	return s.Repo.RemoveFoodPhoto(ctx, key, sha,
		s.photoAudit(actor, AuditActionNutritionFoodPhotoRemove, photoAuditTarget(key), "photo removed"))
}

// photoRemovedAudit is the audit row of a photo that making a food Inactive
// deletes. The repository writes it in the delete's own transaction (GYST-245),
// so it is built lazily: a food with no photo needs no valid actor.
func (s *Service) photoRemovedAudit(actor DiaryActor, target string) repository.PhotoRemovedAudit {
	return s.photoAudit(actor, AuditActionNutritionFoodPhotoRemove, target, "photo removed: made inactive")
}

// photoAudit builds a photo audit row lazily, validated and sanitised like
// RecordAuditTx, so the repository writes it inside the photo's transaction.
func (s *Service) photoAudit(actor DiaryActor, action, target, detail string) repository.PhotoRemovedAudit {
	return func() (repository.AuditEvent, error) {
		e := actor.event(action, target, detail, AuditOutcomeSuccess)
		if err := validateAudit(e); err != nil {
			return e, err
		}
		e.Detail = sanitizeAuditDetail(e.Detail)
		e.At = clock.FormatInstant(s.Now())
		return e, nil
	}
}

// UpdateMyFoodAudited saves a My food; when Inactive deletes its photo, the
// audit row commits or rolls back with that delete.
func (s *Service) UpdateMyFoodAudited(actor DiaryActor, f models.HealthFood) error {
	return s.Repo.UpdateHealthFoodAudited(context.Background(), f, s.photoRemovedAudit(actor, photoAuditTarget(MyFoodPhotoKey(f.ID))))
}
