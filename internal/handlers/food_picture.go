package handlers

import (
	"context"

	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// foodPicture is the one picture of a food row: GYST-242's contract. Icon is
// the sprite symbol of the food's category and is never empty. Src and Credit
// stay empty until GYST-244/245 fill a real picture; the page and the camera
// JSON already have the slot, so they need no rename then.
type foodPicture struct {
	Icon   string `json:"icon"`
	Src    string `json:"src,omitempty"`
	Credit string `json:"credit,omitempty"`
	// Group is the category ("fruit" ... "other"), for the tile's colour and
	// data-group. It is not in the camera JSON: the template tile carries it.
	Group string `json:"-"`
}

// categoryIcon is the sprite symbol drawn for each category. health.foodPicture
// has one literal branch per entry (check-icons refuses a computed name).
var categoryIcon = map[string]string{
	services.CategoryFruit: "apple", services.CategoryVegetable: "carrot", services.CategoryMeat: "meat",
	services.CategoryFish: "fish", services.CategoryDairy: "milk", services.CategoryGrain: "grain",
	services.CategoryDrink: "cup", services.CategorySweet: "sweet", services.CategoryOther: "bowl",
}

// pictureForGroup turns a stored group into a picture. Unknown or empty is "other".
func pictureForGroup(group string) foodPicture {
	cat := services.FoodCategory(group)
	return foodPicture{Icon: categoryIcon[cat], Group: cat}
}

// otherPicture is the picture of a food with no catalogue group: My foods, saved
// photo foods and camera items that point at no catalogue row.
func otherPicture() foodPicture { return pictureForGroup("") }

// foodPictureSet answers "which picture for this food" for one page, from one
// batched read.
type foodPictureSet struct{ groups map[repository.FoodKey]string }

// of is the picture of a catalogue food. A food with no stored group is "other".
func (s foodPictureSet) of(k repository.FoodKey) foodPicture {
	return pictureForGroup(s.groups[k])
}

// foodPictures reads the groups of keys in one batched read per page. A failed
// read is logged and the rows draw "other": a decorative icon must never take a
// diary or search page down.
func (h *Handler) foodPictures(ctx context.Context, keys []repository.FoodKey) foodPictureSet {
	var want []repository.FoodKey
	seen := map[repository.FoodKey]bool{}
	for _, k := range keys {
		if k.Provider == "" || k.Provider == "user" || seen[k] { // My foods have no group
			continue
		}
		seen[k] = true
		want = append(want, k)
	}
	set := foodPictureSet{groups: map[repository.FoodKey]string{}}
	if len(want) == 0 {
		return set
	}
	groups, err := h.Service.Repo.FoodGroups(ctx, want)
	if err != nil {
		h.log().Error("food groups not loaded; rows show the other icon", "err", err)
		return set
	}
	set.groups = groups
	return set
}

// foodKeysByID resolves diary item food ids (any version) to food keys. A
// failed read is logged and the items draw "other".
func (h *Handler) foodKeysByID(ctx context.Context, ids []int64) map[int64]repository.FoodKey {
	if len(ids) == 0 {
		return nil
	}
	keys, err := h.Service.Repo.FoodKeysByID(ctx, ids)
	if err != nil {
		h.log().Error("food keys not loaded; rows show the other icon", "err", err)
		return nil
	}
	return keys
}

// foodKeyOf is the catalogue key of a search result; ok is false for My foods
// ("hf:" refs) and saved user foods, which have no group.
func foodKeyOf(provider, providerID string) (repository.FoodKey, bool) {
	if provider == "" || provider == "user" || providerID == "" {
		return repository.FoodKey{}, false
	}
	return repository.FoodKey{Provider: provider, ProviderID: providerID}, true
}

// allFoodPictures is one picture per category, in the documented order.
func allFoodPictures() []foodPicture {
	out := make([]foodPicture, 0, len(services.FoodCategories))
	for _, c := range services.FoodCategories {
		out = append(out, foodPicture{Icon: categoryIcon[c], Group: c})
	}
	return out
}
