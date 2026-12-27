package handlers

import (
	"context"

	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// foodPicture is the one picture of a food row: GYST-242's contract. Icon is
// the sprite symbol of the food's category and is never empty. Src and Credit
// are set only by foodPictureSet.of from a same-origin photo source.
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

// productPicture is a product photo with the credit its source asks for.
type productPicture struct{ Src, Credit string }

// pictureSources are the optional photo readers behind the one picture order
// (GYST-242). Each takes the page's keys in one call and returns what it has.
// own stays nil until GYST-245 plugs in its photo read; product stays nil
// until GYST-244. groups nil means Repo.FoodGroups.
type pictureSources struct {
	groups  func(ctx context.Context, keys []repository.FoodKey) (map[repository.FoodKey]string, error)
	own     func(ctx context.Context, keys []repository.FoodKey) (map[repository.FoodKey]string, error)
	product func(ctx context.Context, keys []repository.FoodKey) (map[repository.FoodKey]productPicture, error)
}

// sameOriginPath reports whether src is a path on this site. CSP allows
// img-src 'self' only; anything else (an outside URL, "//host", "/\host",
// "javascript:") is dropped so the icon shows instead of a broken image.
func sameOriginPath(src string) bool {
	if len(src) < 1 || src[0] != '/' || (len(src) > 1 && (src[1] == '/' || src[1] == '\\')) {
		return false
	}
	for _, c := range src {
		if c == '\\' || c <= ' ' || c == 0x7f {
			return false
		}
	}
	return true
}

// foodPictureSet answers "which picture for this food" for one page, from one
// batched read per source.
type foodPictureSet struct {
	groups  map[repository.FoodKey]string
	own     map[repository.FoodKey]string
	product map[repository.FoodKey]productPicture
}

// of is the one picture order: the food's own photo, else its product photo
// (with credit), else the category icon. Icon and Group are always set, so the
// icon sits under any photo. A food with no stored group is "other".
func (s foodPictureSet) of(k repository.FoodKey) foodPicture {
	pic := pictureForGroup(s.groups[k])
	if src := s.own[k]; sameOriginPath(src) {
		pic.Src = src
	} else if p := s.product[k]; sameOriginPath(p.Src) {
		pic.Src, pic.Credit = p.Src, p.Credit
	}
	return pic
}

// foodPictures reads each source at most once for the page's keys. A failed
// read is logged (no food names) and that tier is skipped: a decorative picture
// must never take a diary or search page down.
func (h *Handler) foodPictures(ctx context.Context, keys []repository.FoodKey) foodPictureSet {
	var all, catalogue []repository.FoodKey
	seen := map[repository.FoodKey]bool{}
	for _, k := range keys {
		if k.Provider == "" || k.ProviderID == "" || seen[k] {
			continue
		}
		seen[k] = true
		all = append(all, k)
		if k.Provider != "user" { // My foods have no group
			catalogue = append(catalogue, k)
		}
	}
	set := foodPictureSet{}
	if len(all) == 0 {
		return set
	}
	if len(catalogue) > 0 {
		groups := h.pictures.groups
		if groups == nil {
			groups = h.Service.Repo.FoodGroups
		}
		g, err := groups(ctx, catalogue)
		if err != nil {
			h.log().Error("food groups not loaded; rows show the other icon", "err", err)
		} else {
			set.groups = g
		}
	}
	if h.pictures.own != nil {
		if o, err := h.pictures.own(ctx, all); err != nil {
			h.log().Error("own food photos not loaded; rows show the icon", "err", err)
		} else {
			set.own = o
		}
	}
	if h.pictures.product != nil {
		if p, err := h.pictures.product(ctx, all); err != nil {
			h.log().Error("product food photos not loaded; rows show the icon", "err", err)
		} else {
			set.product = p
		}
	}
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

// foodKeyOf is the key of a search result. My foods ("user", "health_food:<id>")
// and saved photo foods ("user", "photo:...") have no group but can have an own
// photo, so they get a key too; ok is false only for an empty key.
func foodKeyOf(provider, providerID string) (repository.FoodKey, bool) {
	if provider == "" || providerID == "" {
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
