package foodimport

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"lifeops-tracker/internal/models"
)

// FoodData Central nutrient ids, all per 100 g (docs/DATA_SOURCES.md). The
// fallbacks are only the ones the data publishes for the same quantity:
// Foundation foods often lack 1008 but carry an Atwater energy. Carbohydrate has
// no fallback: 1050 "by summation" is a different measure.
var (
	fdcKcal    = []int{1008, 2048, 2047}
	fdcProtein = []int{1003}
	fdcCarbs   = []int{1005}
	fdcFat     = []int{1004, 1085}
	fdcFibre   = []int{1079, 2033}
)

// fdcTopKey is the JSON object member that holds the food list.
var fdcTopKey = map[string]string{"foundation": "FoundationFoods", "sr_legacy": "SRLegacyFoods", "survey": "SurveyFoods"}

type fdcFood struct {
	FdcID        *int64                        `json:"fdcId"`
	Description  string                        `json:"description"`
	FoodCategory *struct{ Description string } `json:"foodCategory"`
	// FNDDS has no foodCategory; it has wweiaFoodCategory. Its numeric code is
	// not the WWEIA code (a different number for each food), so only the
	// description is read (GYST-243).
	WweiaFoodCategory *struct {
		Description string `json:"wweiaFoodCategoryDescription"`
	} `json:"wweiaFoodCategory"`
	FoodNutrients []struct {
		Nutrient *struct {
			ID int `json:"id"`
		} `json:"nutrient"`
		Amount *float64 `json:"amount"`
	} `json:"foodNutrients"`
}

// parseFDC streams the one JSON member of the zip a food at a time: SR Legacy
// is 210 MB unzipped and must not be held in memory.
func parseFDC(zr *zip.Reader, src Source) (*parsed, error) {
	var entry *zip.File
	for _, f := range zr.File {
		if strings.HasSuffix(strings.ToLower(f.Name), ".json") {
			entry = f
			break
		}
	}
	if entry == nil {
		return nil, fmt.Errorf("%w: no .json file in the zip", ErrWrongShape)
	}
	rc, err := entry.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	dec := json.NewDecoder(rc)
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("%w: not a JSON object", ErrWrongShape)
	}
	want := fdcTopKey[src.Kind]
	p := newParsed()
	found := false
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrWrongShape, err)
		}
		key, _ := keyTok.(string)
		if key != want {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return nil, fmt.Errorf("%w: %v", ErrWrongShape, err)
			}
			continue
		}
		found = true
		if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
			return nil, fmt.Errorf("%w: %s is not a list", ErrWrongShape, want)
		}
		for dec.More() {
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return nil, fmt.Errorf("%w: %v", ErrWrongShape, err)
			}
			var f *fdcFood // a JSON null leaves nil: counted as malformed
			err := json.Unmarshal(raw, &f)
			var typeErr *json.UnmarshalTypeError
			if errors.As(err, &typeErr) {
				// A food whose id is readable is recorded as seen, so a later release
				// that cannot decode it does not archive the stored copy as missing.
				var idOnly struct {
					FdcID *int64 `json:"fdcId"`
				}
				id := ""
				if json.Unmarshal(raw, &idOnly) == nil && idOnly.FdcID != nil && *idOnly.FdcID > 0 {
					id = strconv.FormatInt(*idOnly.FdcID, 10)
				}
				p.add(models.NutritionFood{}, id, "malformed")
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("%w: %v", ErrWrongShape, err)
			}
			mapFDC(src, f, p)
		}
		if _, err := dec.Token(); err != nil { // the closing ]
			return nil, fmt.Errorf("%w: %v", ErrWrongShape, err)
		}
	}
	if !found {
		return nil, fmt.Errorf("%w: no %s list", ErrWrongShape, want)
	}
	return p, nil
}

func mapFDC(src Source, f *fdcFood, p *parsed) {
	if f == nil || f.FdcID == nil || *f.FdcID <= 0 {
		p.add(models.NutritionFood{}, "", "malformed")
		return
	}
	id := strconv.FormatInt(*f.FdcID, 10)
	amounts := map[int]float64{}
	ambiguous := map[int]bool{}
	for _, n := range f.FoodNutrients {
		if n.Nutrient == nil || n.Amount == nil {
			continue
		}
		if math.IsNaN(*n.Amount) || math.IsInf(*n.Amount, 0) {
			p.add(models.NutritionFood{}, id, "malformed")
			return
		}
		if prev, dup := amounts[n.Nutrient.ID]; dup && prev != *n.Amount {
			ambiguous[n.Nutrient.ID] = true
		}
		amounts[n.Nutrient.ID] = *n.Amount
	}
	// First id with a value wins. A used id published twice with different
	// amounts is not guessed at: the row is skipped.
	pick := func(ids []int) (*float64, bool) {
		for _, nid := range ids {
			if v, ok := amounts[nid]; ok {
				if ambiguous[nid] {
					return nil, false
				}
				return &v, true
			}
		}
		return nil, true // absent stays NULL, never 0
	}
	var n models.Nutrients
	for _, c := range []struct {
		dst *(*float64)
		ids []int
	}{{&n.Kcal, fdcKcal}, {&n.ProteinG, fdcProtein}, {&n.CarbsG, fdcCarbs}, {&n.FatG, fdcFat}, {&n.FiberG, fdcFibre}} {
		v, ok := pick(c.ids)
		if !ok {
			p.add(models.NutritionFood{}, id, "ambiguous_nutrient")
			return
		}
		*c.dst = v
	}
	// SR Legacy brand data for restaurants is older than the dataset's own
	// recipes; mark it in the name (Q2). FNDDS "fast food" survey items are
	// current survey foods and stay unmarked.
	fast := src.Kind == "sr_legacy" && f.FoodCategory != nil &&
		(f.FoodCategory.Description == "Fast Foods" || f.FoodCategory.Description == "Restaurant Foods")
	row, reason := food(src, id, f.Description, fast, n, p)
	switch {
	case src.Kind == "survey" && f.WweiaFoodCategory != nil:
		row.FoodGroup = groupOf("fndds:", f.WweiaFoodCategory.Description)
	case src.Kind != "survey" && f.FoodCategory != nil:
		row.FoodGroup = groupOf("fdc:", f.FoodCategory.Description)
	}
	p.add(row, id, reason)
}
