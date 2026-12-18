package repository

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-243: the group of a catalogue food, kept beside it. Fictional foods.

func groupedFood(id, name, group string) models.NutritionFood {
	k := 10.0
	return models.NutritionFood{Provider: "usda_fdc", ProviderID: id, Name: name, NormalizedName: strings.ToLower(name),
		Basis: "per_100g", Nutrients: models.Nutrients{Kcal: &k}, DataProvenance: "database", DatasetVersion: "fdc-test-1", FoodGroup: group}
}

func TestFoodGroupsBatchAndKeysByID(t *testing.T) {
	r := testRepository(t)
	ctx := context.Background()
	if _, err := r.ApplyNutritionFoodBatch(ctx, []models.NutritionFood{
		groupedFood("1", "Test candy", "fdc:Sweets"),
		groupedFood("2", "Test bread", "fdc:Baked Products"),
		groupedFood("3", "Test ungrouped", ""),
	}, savedAt); err != nil {
		t.Fatal(err)
	}
	got, err := r.FoodGroups(ctx, []FoodKey{{"usda_fdc", "1"}, {"usda_fdc", "2"}, {"usda_fdc", "3"}, {"cnf", "1"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[FoodKey{"usda_fdc", "1"}] != "fdc:Sweets" || got[FoodKey{"usda_fdc", "2"}] != "fdc:Baked Products" {
		t.Fatalf("groups %v", got)
	}
	// An older version's id still resolves to the food's key.
	changed := groupedFood("1", "Test candy v2", "fdc:Sweets")
	if _, err := r.ApplyNutritionFoodBatch(ctx, []models.NutritionFood{changed}, savedLater); err != nil {
		t.Fatal(err)
	}
	var oldID int64
	if err := r.db.QueryRow(`SELECT id FROM nutrition_foods WHERE provider_id = '1' AND version = 1`).Scan(&oldID); err != nil {
		t.Fatal(err)
	}
	keys, err := r.FoodKeysByID(ctx, []int64{oldID, 99999})
	if err != nil || len(keys) != 1 || keys[oldID] != (FoodKey{"usda_fdc", "1"}) {
		t.Fatalf("keys %v err %v", keys, err)
	}
}

// More keys than one statement may bind still come back whole.
func TestFoodGroupsPastOneStatement(t *testing.T) {
	r := testRepository(t)
	var foods []models.NutritionFood
	var keys []FoodKey
	for i := 0; i < maxFoodKeysPerQuery*2+5; i++ {
		id := fmt.Sprint(i + 1)
		foods = append(foods, groupedFood(id, "Test food "+id, "fdc:Sweets"))
		keys = append(keys, FoodKey{"usda_fdc", id})
	}
	if _, err := r.ApplyNutritionFoodBatch(context.Background(), foods, savedAt); err != nil {
		t.Fatal(err)
	}
	got, err := r.FoodGroups(context.Background(), keys)
	if err != nil || len(got) != len(keys) {
		t.Fatalf("got %d of %d, err %v", len(got), len(keys), err)
	}
}

func TestFoodGroupsRefuseBadRows(t *testing.T) {
	r := testRepository(t)
	for name, args := range map[string][]any{
		"unknown provider": {"nope", "1", "fdc:Sweets"},
		"empty id":         {"usda_fdc", "", "fdc:Sweets"},
		"empty group":      {"usda_fdc", "1", ""},
		"over-long group":  {"usda_fdc", "1", strings.Repeat("x", 121)},
	} {
		if _, err := r.db.Exec(`INSERT INTO nutrition_food_groups (provider, provider_id, food_group) VALUES (?, ?, ?)`, args...); err == nil {
			t.Errorf("%s: the table accepted the row", name)
		}
	}
}
