package services

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"image/jpeg"
	"strconv"
	"strings"

	"lifeops-tracker/internal/clock"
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
	tx, err := s.Repo.BeginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if ok, err := repository.FoodIsActiveTx(tx, key); err != nil {
		return err
	} else if !ok {
		return ErrPhotoFoodGone
	}
	stored, err := repository.StoredPhotoVersionTx(tx, key)
	if err != nil {
		return err
	}
	switch {
	case stored == "":
	case replaceSHA == "":
		return ErrPhotoExists
	case replaceSHA != stored:
		return ErrPhotoMoved
	}
	if err := repository.PutFoodPhotoTx(tx, key, p, clock.FormatInstant(s.Now())); err != nil {
		return err
	}
	if err := s.RecordAuditTx(ctx, tx, actor.event(AuditActionNutritionFoodPhotoSet, photoAuditTarget(key), "photo kept", AuditOutcomeSuccess)); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveFoodPhoto deletes the photo of key when sha is its stored version.
// No photo is sql.ErrNoRows; a different version is ErrPhotoMoved.
func (s *Service) RemoveFoodPhoto(ctx context.Context, actor DiaryActor, key repository.FoodKey, sha string) error {
	tx, err := s.Repo.BeginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stored, err := repository.StoredPhotoVersionTx(tx, key)
	if err != nil {
		return err
	}
	if stored == "" {
		return sql.ErrNoRows
	}
	if stored != sha {
		return ErrPhotoMoved
	}
	if _, err := repository.DeleteFoodPhotoTx(tx, key); err != nil {
		return err
	}
	if err := s.RecordAuditTx(ctx, tx, actor.event(AuditActionNutritionFoodPhotoRemove, photoAuditTarget(key), "photo removed", AuditOutcomeSuccess)); err != nil {
		return err
	}
	return tx.Commit()
}

// AuditMyFoodPhotoRemoved records that making a My food Inactive deleted its
// photo (UpdateHealthFood does the delete).
func (s *Service) AuditMyFoodPhotoRemoved(ctx context.Context, actor DiaryActor, id int64) {
	s.auditDiary(ctx, actor, AuditActionNutritionFoodPhotoRemove, photoAuditTarget(MyFoodPhotoKey(id)), "photo removed: made inactive")
}
