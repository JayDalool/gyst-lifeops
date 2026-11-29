package foodimport

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"

	"lifeops-tracker/internal/models"
)

// Canadian Nutrient File nutrient codes, per 100 g.
const (
	cnfKcal    = "208"
	cnfProtein = "203"
	cnfCarbs   = "205"
	cnfFat     = "204"
	cnfFibre   = "291"
)

const (
	// cnfUSDACopySource is Food_Source_Code 0, "Food based on data from USDA: No
	// changes". Jay's answer to Q1: skip those, the USDA import already holds
	// them, so "Banana, raw" is not stored twice.
	cnfUSDACopySource = "0"
	// cnfFastFoodGroup is CNF_Food_Group_Code 21, "Fast Foods".
	cnfFastFoodGroup = "21"
)

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// csvFromZip opens one CSV by base name and returns a reader positioned after
// the BOM, with the header's column indexes.
func csvFromZip(zr *zip.ReadCloser, name string, need ...string) (*csv.Reader, io.Closer, map[string]int, error) {
	var entry *zip.File
	for _, f := range zr.File {
		if path.Base(f.Name) == name {
			entry = f
			break
		}
	}
	if entry == nil {
		return nil, nil, nil, fmt.Errorf("%w: %s is not in the zip", ErrWrongShape, name)
	}
	rc, err := entry.Open()
	if err != nil {
		return nil, nil, nil, err
	}
	br := &bomStripper{r: rc}
	cr := csv.NewReader(br)
	cr.FieldsPerRecord = -1
	cr.ReuseRecord = false
	header, err := cr.Read()
	if err != nil {
		rc.Close()
		return nil, nil, nil, fmt.Errorf("%w: %s header: %v", ErrWrongShape, name, err)
	}
	cols := map[string]int{}
	for i, h := range header {
		cols[strings.TrimSpace(h)] = i
	}
	for _, c := range need {
		if _, ok := cols[c]; !ok {
			rc.Close()
			return nil, nil, nil, fmt.Errorf("%w: %s has no %s column", ErrWrongShape, name, c)
		}
	}
	return cr, rc, cols, nil
}

// bomStripper drops a leading UTF-8 byte order mark (the CNF files have one).
type bomStripper struct {
	r     io.Reader
	begun bool
}

func (b *bomStripper) Read(p []byte) (int, error) {
	if b.begun {
		return b.r.Read(p)
	}
	b.begun = true
	head := make([]byte, 3)
	n, err := io.ReadFull(b.r, head)
	head = head[:n]
	if bytes.HasPrefix(head, utf8BOM) {
		head = head[3:]
	}
	if len(head) == 0 {
		return 0, err
	}
	return copy(p, head), nil // 3 bytes at most; p is never smaller than that for csv's bufio
}

type cnfAmounts struct {
	vals      map[string]float64
	ambiguous map[string]bool
	bad       bool
}

func parseCNF(path string, src Source) (*parsed, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrWrongShape, err)
	}
	defer zr.Close()

	// Amounts first: 565,000 rows, but only the five wanted codes are kept.
	cr, closer, cols, err := csvFromZip(zr, "Nutrient_Amount.csv", "Food_Code", "Nutrient_Code", "Nutrient_Amount")
	if err != nil {
		return nil, err
	}
	wanted := map[string]bool{cnfKcal: true, cnfProtein: true, cnfCarbs: true, cnfFat: true, cnfFibre: true}
	byFood := map[string]*cnfAmounts{}
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			closer.Close()
			return nil, fmt.Errorf("%w: Nutrient_Amount.csv: %v", ErrWrongShape, err)
		}
		code := field(rec, cols["Nutrient_Code"])
		if !wanted[code] {
			continue
		}
		food := field(rec, cols["Food_Code"])
		a := byFood[food]
		if a == nil {
			a = &cnfAmounts{vals: map[string]float64{}, ambiguous: map[string]bool{}}
			byFood[food] = a
		}
		raw := field(rec, cols["Nutrient_Amount"])
		if raw == "" {
			continue // no value published: NULL, not 0
		}
		v, perr := strconv.ParseFloat(raw, 64)
		if perr != nil {
			a.bad = true
			continue
		}
		if prev, dup := a.vals[code]; dup && prev != v {
			a.ambiguous[code] = true
		}
		a.vals[code] = v
	}
	closer.Close()

	cr, closer, cols, err = csvFromZip(zr, "Food_Name.csv", "Food_Code", "Food_Description_EN", "Food_Source_Code", "CNF_Food_Group_Code")
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	p := newParsed()
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: Food_Name.csv: %v", ErrWrongShape, err)
		}
		mapCNF(src, rec, cols, byFood[field(rec, cols["Food_Code"])], p)
	}
	return p, nil
}

func field(rec []string, i int) string {
	if i < 0 || i >= len(rec) {
		return ""
	}
	return strings.TrimSpace(rec[i])
}

func mapCNF(src Source, rec []string, cols map[string]int, a *cnfAmounts, p *parsed) {
	id := field(rec, cols["Food_Code"])
	if id == "" {
		p.add(models.NutritionFood{}, "", "malformed")
		return
	}
	if field(rec, cols["Food_Source_Code"]) == cnfUSDACopySource {
		p.add(models.NutritionFood{}, id, "cnf_usda_copy")
		return
	}
	if a == nil {
		a = &cnfAmounts{}
	}
	if a.bad {
		p.add(models.NutritionFood{}, id, "malformed")
		return
	}
	var n models.Nutrients
	for _, c := range []struct {
		dst  **float64
		code string
	}{{&n.Kcal, cnfKcal}, {&n.ProteinG, cnfProtein}, {&n.CarbsG, cnfCarbs}, {&n.FatG, cnfFat}, {&n.FiberG, cnfFibre}} {
		if a.ambiguous[c.code] {
			p.add(models.NutritionFood{}, id, "ambiguous_nutrient")
			return
		}
		if v, ok := a.vals[c.code]; ok {
			v := v
			*c.dst = &v
		}
	}
	fast := field(rec, cols["CNF_Food_Group_Code"]) == cnfFastFoodGroup
	row, reason := food(src, id, field(rec, cols["Food_Description_EN"]), fast, n, p)
	p.add(row, id, reason)
}
