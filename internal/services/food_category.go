package services

import "strings"

// Food categories (GYST-243): the nine groups a food row's icon stands for.
// A catalogue food is stored with the group its dataset published, and this
// file turns that group into a category when a row is drawn, so a change here
// needs no re-import.
const (
	CategoryFruit     = "fruit"
	CategoryVegetable = "vegetable"
	CategoryMeat      = "meat"
	CategoryFish      = "fish"
	CategoryDairy     = "dairy"
	CategoryGrain     = "grain"
	CategoryDrink     = "drink"
	CategorySweet     = "sweet"
	CategoryOther     = "other"
)

// FoodCategories lists the nine, in the order the icons are documented.
var FoodCategories = []string{CategoryFruit, CategoryVegetable, CategoryMeat, CategoryFish, CategoryDairy,
	CategoryGrain, CategoryDrink, CategorySweet, CategoryOther}

// foodCategoryTable is category -> stored group values. Every group the pinned
// datasets publish has an entry, "other" ones included, so a test can tell a
// deliberate "other" from a group nobody mapped yet. A group a newer release
// adds is not in the table and shows as "other", never blank.
//
// Rules: eggs go with dairy (SR and CNF group them so); legumes are vegetables;
// juices are fruit at SR/CNF group level, but FNDDS juice rows are drinks;
// ice cream, pudding, candy and cakes are sweet; breads, cereals, rice, pasta
// and crackers are grain; mixed dishes, sandwiches, pizza, soups, sauces, fats,
// nuts, spices, snacks, baby foods, formula, protein powders and "Not included"
// are other. FNDDS is keyed by the group description: its numeric category code
// is not the WWEIA code (GYST-243 plan finding).
var foodCategoryTable = map[string][]string{
	CategoryFruit: {
		"fdc:Fruits and Fruit Juices", "cnf:9",
		"fndds:Apples", "fndds:Bananas", "fndds:Blueberries and other berries", "fndds:Citrus fruits", "fndds:Dried fruits",
		"fndds:Grapes", "fndds:Mango and papaya", "fndds:Melons", "fndds:Other fruits and fruit salads",
		"fndds:Peaches and nectarines", "fndds:Pears", "fndds:Pineapple", "fndds:Strawberries",
	},
	CategoryVegetable: {
		"fdc:Vegetables and Vegetable Products", "fdc:Legumes and Legume Products", "cnf:11", "cnf:16",
		"fndds:Bean, pea, legume dishes", "fndds:Beans, peas, legumes", "fndds:Broccoli", "fndds:Cabbage", "fndds:Carrots",
		"fndds:Coleslaw, non-lettuce salads", "fndds:Corn", "fndds:French fries and other fried white potatoes",
		"fndds:Fried vegetables", "fndds:Lettuce and lettuce salads", "fndds:Mashed potatoes and white potato mixtures",
		"fndds:Olives, pickles, pickled vegetables", "fndds:Onions", "fndds:Other dark green vegetables",
		"fndds:Other red and orange vegetables", "fndds:Other starchy vegetables", "fndds:Other vegetables and combinations",
		"fndds:Spinach", "fndds:String beans", "fndds:Tomatoes", "fndds:Vegetable dishes", "fndds:Vegetables on a sandwich",
		"fndds:White potatoes, baked or boiled",
	},
	CategoryMeat: {
		"fdc:Beef Products", "fdc:Lamb, Veal, and Game Products", "fdc:Pork Products", "fdc:Poultry Products",
		"fdc:Sausages and Luncheon Meats", "cnf:5", "cnf:7", "cnf:10", "cnf:13", "cnf:17",
		"fndds:Bacon", "fndds:Beef, excludes ground", "fndds:Chicken patties, nuggets and tenders", "fndds:Chicken, whole pieces",
		"fndds:Cold cuts and cured meats", "fndds:Frankfurters", "fndds:Ground beef", "fndds:Lamb, goat, game",
		"fndds:Liver and organ meats", "fndds:Pork", "fndds:Sausages", "fndds:Turkey, duck, other poultry",
	},
	CategoryFish: {
		"fdc:Finfish and Shellfish Products", "cnf:15", "fndds:Fish", "fndds:Shellfish",
	},
	CategoryDairy: {
		"fdc:Dairy and Egg Products", "cnf:1",
		"fndds:Cheese", "fndds:Cottage/ricotta cheese", "fndds:Cream and cream substitutes",
		"fndds:Cream cheese, sour cream, whipped cream", "fndds:Eggs and omelets",
		"fndds:Flavored milk, lowfat", "fndds:Flavored milk, nonfat", "fndds:Flavored milk, reduced fat", "fndds:Flavored milk, whole",
		"fndds:Milk, lowfat", "fndds:Milk, nonfat", "fndds:Milk, reduced fat", "fndds:Milk, whole",
		"fndds:Yogurt, Greek", "fndds:Yogurt, regular",
	},
	CategoryGrain: {
		"fdc:Baked Products", "fdc:Breakfast Cereals", "fdc:Cereal Grains and Pasta", "cnf:8", "cnf:18", "cnf:20",
		"fndds:Bagels and English muffins", "fndds:Biscuits, muffins, quick breads", "fndds:Cereal bars",
		"fndds:Crackers, excludes saltines", "fndds:Grits and other cooked cereals", "fndds:Oatmeal",
		"fndds:Pancakes, waffles, French toast", "fndds:Pasta, noodles, cooked grains",
		"fndds:Ready-to-eat cereal, higher sugar (>21.2g/100g)", "fndds:Ready-to-eat cereal, lower sugar (=<21.2g/100g)",
		"fndds:Rice", "fndds:Rolls and buns", "fndds:Saltine crackers", "fndds:Tortillas",
		"fndds:Turnovers and other grain-based items", "fndds:Yeast breads",
	},
	CategoryDrink: {
		"fdc:Beverages", "cnf:14",
		"fndds:Apple juice", "fndds:Baby juice", "fndds:Baby water", "fndds:Beer", "fndds:Bottled water", "fndds:Citrus juice",
		"fndds:Coffee", "fndds:Diet soft drinks", "fndds:Diet sport and energy drinks", "fndds:Enhanced water",
		"fndds:Flavored or carbonated water", "fndds:Fruit drinks", "fndds:Liquor and cocktails",
		"fndds:Milk shakes and other dairy drinks", "fndds:Nutritional beverages", "fndds:Other diet drinks",
		"fndds:Other fruit juice", "fndds:Plant-based milk", "fndds:Smoothies and grain drinks", "fndds:Soft drinks",
		"fndds:Sport and energy drinks", "fndds:Tap water", "fndds:Tea", "fndds:Vegetable juice", "fndds:Wine",
	},
	CategorySweet: {
		"fdc:Sweets", "cnf:19",
		"fndds:Cakes and pies", "fndds:Candy containing chocolate", "fndds:Candy not containing chocolate",
		"fndds:Cookies and brownies", "fndds:Doughnuts, sweet rolls, pastries", "fndds:Gelatins, ices, sorbets",
		"fndds:Ice cream and frozen dairy desserts", "fndds:Jams, syrups, toppings", "fndds:Pudding",
		"fndds:Sugar substitutes", "fndds:Sugars and honey",
	},
	CategoryOther: {
		"fdc:American Indian/Alaska Native Foods", "fdc:Baby Foods", "fdc:Fast Foods", "fdc:Fats and Oils",
		"fdc:Meals, Entrees, and Side Dishes", "fdc:Nut and Seed Products", "fdc:Restaurant Foods", "fdc:Snacks",
		"fdc:Soups, Sauces, and Gravies", "fdc:Spices and Herbs",
		"cnf:2", "cnf:3", "cnf:4", "cnf:6", "cnf:12", "cnf:21", "cnf:22", "cnf:25",
		"fndds:Baby food: cereals", "fndds:Baby food: fruit", "fndds:Baby food: vegetables", "fndds:Baby food: meat and dinners", "fndds:Baby food: mixtures",
		"fndds:Baby food: snacks and sweets", "fndds:Baby food: yogurt", "fndds:Burgers", "fndds:Burritos and tacos",
		"fndds:Butter and animal fats", "fndds:Cheese sandwiches", "fndds:Chicken fillet sandwiches",
		"fndds:Deli and cured meat sandwiches", "fndds:Dips, gravies, other sauces", "fndds:Egg rolls, dumplings, sushi",
		"fndds:Egg/breakfast sandwiches", "fndds:Formula, prepared from powder", "fndds:Formula, ready-to-feed",
		"fndds:Frankfurter sandwiches", "fndds:Fried rice and lo/chow mein", "fndds:Human milk",
		"fndds:Macaroni and cheese", "fndds:Margarine", "fndds:Mayonnaise", "fndds:Meat and BBQ sandwiches",
		"fndds:Meat mixed dishes", "fndds:Mustard and other condiments", "fndds:Nachos", "fndds:Not included in a food category",
		"fndds:Nutrition bars", "fndds:Nuts and seeds", "fndds:Other Mexican mixed dishes",
		"fndds:Pasta mixed dishes, excludes macaroni and cheese", "fndds:Pasta sauces, tomato-based",
		"fndds:Peanut butter and jelly sandwiches", "fndds:Pizza", "fndds:Plant-based yogurt", "fndds:Popcorn",
		"fndds:Potato chips", "fndds:Poultry mixed dishes", "fndds:Pretzels/snack mix", "fndds:Protein and nutritional powders",
		"fndds:Ramen and Asian broth-based soups", "fndds:Rice mixed dishes", "fndds:Salad dressings and vegetable oils",
		"fndds:Seafood mixed dishes", "fndds:Seafood sandwiches", "fndds:Soups, broth-based", "fndds:Soups, cream-based",
		"fndds:Soy and meat-alternative products", "fndds:Soy-based condiments", "fndds:Stir-fry and soy-based sauce mixtures",
		"fndds:Tomato-based condiments", "fndds:Tortilla, corn, other chips", "fndds:Vegetable sandwiches/burgers",
	},
}

var foodCategoryByGroup = func() map[string]string {
	m := map[string]string{}
	for cat, groups := range foodCategoryTable {
		for _, g := range groups {
			m[g] = cat
		}
	}
	return m
}()

// FoodCategoryMapped reports the category of a stored group and whether the
// table has an explicit entry for it.
func FoodCategoryMapped(group string) (string, bool) {
	cat, ok := foodCategoryByGroup[strings.TrimSpace(group)]
	return cat, ok
}

// FoodCategory is the category a food row's icon stands for. An empty or
// unmapped group is "other": a row never has no icon.
func FoodCategory(group string) string {
	if cat, ok := FoodCategoryMapped(group); ok {
		return cat
	}
	return CategoryOther
}
