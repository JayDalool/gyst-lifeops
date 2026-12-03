package handlers

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
)

// GYST-241 c8: the helper of the two-binaries check. Part B (the writer of
// saved foods) is not built when A merges, so the check writes the rows the way
// B will: provider "user", provider_id "photo:...", the mask written by
// models.FoodAIMask. It runs only when GYST241_CHAIN_DB names a throwaway,
// already migrated database (never a real one); the base build and this build
// then run against that one file, in turn. The record is in
// /srv/server/artifacts/gyst/evidence/gyst-241/build-*/.
// Fictional foods and numbers.
func TestWriteSavedFoodsForTwoBinaryCheck(t *testing.T) {
	path := os.Getenv("GYST241_CHAIN_DB")
	if path == "" {
		t.Skip("only for the two-binaries check")
	}
	database, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	repo := repository.New(database)
	at := clock.FormatInstant(time.Now())
	for _, f := range []struct {
		id, name, prov string
		ai             models.EstimatedValues
		n              models.Nutrients
	}{
		{"photo:chain-1", "Test chain goulash", "ai_estimate", models.EstimatedValues{Kcal: true, ProteinG: true, CarbsG: true, FatG: true}, zN(200, 10, 20, 6)},
		{"photo:chain-2", "Test chain tart", "ai_estimate", models.EstimatedValues{ProteinG: true}, zN(300, 5, 40, 12)},
		{"photo:chain-3", "Test chain pie", "user", models.EstimatedValues{}, zN(210, 9, 25, 7)},
	} {
		if _, err := repo.UpsertNutritionFoodVersion(context.Background(), models.NutritionFood{Provider: "user", ProviderID: f.id, Name: f.name,
			NormalizedName: strings.ToLower(f.name), Basis: "per_100g", Nutrients: f.n, DataProvenance: f.prov, DatasetVersion: models.FoodAIMask(f.ai)}, at); err != nil {
			t.Fatal(err)
		}
	}
}
