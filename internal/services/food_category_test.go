package services

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// GYST-243 c6. Only published group names appear here (USDA public domain,
// CNF codes); no food values.

var srGroups = []string{
	"American Indian/Alaska Native Foods", "Baby Foods", "Baked Products", "Beef Products", "Beverages", "Breakfast Cereals",
	"Cereal Grains and Pasta", "Dairy and Egg Products", "Fast Foods", "Fats and Oils", "Finfish and Shellfish Products",
	"Fruits and Fruit Juices", "Lamb, Veal, and Game Products", "Legumes and Legume Products", "Meals, Entrees, and Side Dishes",
	"Nut and Seed Products", "Pork Products", "Poultry Products", "Restaurant Foods", "Sausages and Luncheon Meats", "Snacks",
	"Soups, Sauces, and Gravies", "Spices and Herbs", "Sweets", "Vegetables and Vegetable Products",
}

func isCategory(c string) bool {
	for _, k := range FoodCategories {
		if k == c {
			return true
		}
	}
	return false
}

func TestFoodCategoryMapping(t *testing.T) {
	if len(srGroups) != 25 {
		t.Fatalf("test list has %d SR groups", len(srGroups))
	}
	for _, g := range srGroups {
		if cat, ok := FoodCategoryMapped("fdc:" + g); !ok || !isCategory(cat) {
			t.Errorf("SR/Foundation %q: %q, explicit %v", g, cat, ok)
		}
	}
	codes := 0
	for c := 1; c <= 25; c++ {
		if c > 22 && c != 25 {
			continue
		}
		codes++
		g := "cnf:" + strconv.Itoa(c)
		if cat, ok := FoodCategoryMapped(g); !ok || !isCategory(cat) {
			t.Errorf("CNF %q: %q, explicit %v", g, cat, ok)
		}
	}
	if codes != 23 {
		t.Fatalf("checked %d CNF codes", codes)
	}
	raw, err := os.ReadFile("testdata/fndds_wweia_2024-10-31.txt")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 172 {
		t.Fatalf("%d FNDDS descriptions, want 172", len(lines))
	}
	for _, d := range lines {
		if cat, ok := FoodCategoryMapped("fndds:" + d); !ok || !isCategory(cat) {
			t.Errorf("FNDDS %q: %q, explicit %v", d, cat, ok)
		}
	}
	// Every table entry is a real published group (no stray or duplicated key).
	n := 0
	for cat, groups := range foodCategoryTable {
		if !isCategory(cat) {
			t.Errorf("table category %q", cat)
		}
		n += len(groups)
	}
	if n != len(foodCategoryByGroup) || n != 25+23+172 {
		t.Errorf("table has %d entries, %d distinct, want %d", n, len(foodCategoryByGroup), 25+23+172)
	}
}

func TestFoodCategorySpotChecks(t *testing.T) {
	for group, want := range map[string]string{
		"fdc:Finfish and Shellfish Products":        CategoryFish,
		"cnf:19":                                    CategorySweet,
		"fndds:Yogurt, Greek":                       CategoryDairy,
		"fndds:Baby food: fruit":                    CategoryOther, // baby foods are other, not fruit
		"fndds:Baby food: vegetables":               CategoryOther,
		"fndds:Pizza":                               CategoryOther,
		"fdc:Fruits and Fruit Juices":               CategoryFruit,
		"fndds:Apple juice":                         CategoryDrink, // WWEIA juice rows are drinks
		"fdc:Dairy and Egg Products":                CategoryDairy, // eggs go with dairy
		"fdc:Legumes and Legume Products":           CategoryVegetable,
		"fndds:Ice cream and frozen dairy desserts": CategorySweet,
		"fndds:Rice":                                CategoryGrain,
		"fdc:Sweets":                                CategorySweet,
		"fdc:Beef Products":                         CategoryMeat,
		"":                                          CategoryOther,
		"fdc:A group no release has yet":            CategoryOther,
		"fndds:Fish":                                CategoryFish,
		"cnf:9":                                     CategoryFruit,
	} {
		if got := FoodCategory(group); got != want {
			t.Errorf("%q = %q, want %q", group, got, want)
		}
	}
}
