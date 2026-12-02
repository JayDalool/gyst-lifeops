package foodimport

import (
	"strings"
	"testing"
)

type cnfRow struct{ Code, Name, Source, Group string }
type cnfAmt struct{ Code, Nutrient, Amount string }

// cnfZip builds a CNF-shaped zip: UTF-8 with a BOM and CRLF line ends, as the
// Health Canada files are, with every column the importer does not read left
// empty. The foods and numbers are invented.
func cnfZip(t *testing.T, foods []cnfRow, amts []cnfAmt) string {
	t.Helper()
	var names strings.Builder
	names.WriteString("\xEF\xBB\xBFFood_Code,Food_Description_EN,Food_Description_FR,Alternate_Description_EN,Alternate_Description_FR,Food_Source_Code,USDA_NDB_Code,CNF_Food_Group_Code,Comment_EN,Comment_FR,ScientificName,Food_Last_Updated_Date\r\n")
	for _, f := range foods {
		names.WriteString(f.Code + `,"` + strings.ReplaceAll(f.Name, `"`, `""`) + `",,,,` + f.Source + `,,` + f.Group + ",,,,2026-01-01\r\n")
	}
	var am strings.Builder
	am.WriteString("\xEF\xBB\xBFFood_Code,Nutrient_Code,Nutrient_Amount,STD_Error,Observations,Nutrient_Source_Code,Nutrient_Last_Updated_Date\r\n")
	for _, a := range amts {
		am.WriteString(a.Code + "," + a.Nutrient + "," + a.Amount + ",0.0,0.0,51,2026-01-01\r\n")
	}
	return writeZip(t, map[string]string{"Food_Name.csv": names.String(), "Nutrient_Amount.csv": am.String()})
}

// Condition 4: values stored exactly as published, a missing nutrient NULL, the
// Q1 skip of unchanged USDA copies, and the fast-food group suffix.
func TestCNFMapping(t *testing.T) {
	repo, d := testRepo(t, true)
	file := cnfZip(t,
		[]cnfRow{
			{"7001", "Test Maple Toast", "20", "5"},
			{"7002", "Test, with comma and \"quotes\"", "23", "5"},
			{"7003", "Test copied from USDA", "0", "5"},     // Food_Source_Code 0: skipped (Q1)
			{"7004", "Test Drive-Thru Combo", "26", "21"},   // group 21 Fast Foods: suffix
			{"7005", "Test with nothing", "20", "5"},        // no nutrients
			{"7006", "Test with a blank amount", "20", "5"}, // blank is NULL, not 0
			{"7007", "Test negative", "20", "5"},
			{"7001", "Test Maple Toast again", "20", "5"},
		},
		[]cnfAmt{
			{"7001", "208", "250.500000000"}, {"7001", "203", "7.123456789"}, {"7001", "205", "0.000000000"},
			{"7001", "204", "12.3"}, {"7001", "301", "99"}, // calcium is not read
			{"7002", "208", "100"}, {"7002", "291", "3.3333333333"},
			{"7003", "208", "300"},
			{"7004", "208", "400"},
			{"7006", "208", "50"}, {"7006", "203", ""},
			{"7007", "205", "-1"},
		})
	res := mustRun(t, repo, cnfSrc, file, true, at1)
	want := map[string]int{"cnf_usda_copy": 1, "no_nutrients": 1, "out_of_range_carbs_g": 1, "duplicate_id": 1}
	for k, n := range want {
		if res.Skipped[k] != n {
			t.Errorf("skipped[%s] = %d (all %v)", k, res.Skipped[k], res.Skipped)
		}
	}
	if res.Read != 8 || res.Inserted != 4 || res.Read != res.Inserted+res.SkippedTotal() {
		t.Fatalf("%+v", res)
	}
	var kcal, prot, carbs, fat, fibre *float64
	d.QueryRow(`SELECT kcal, protein_g, carbs_g, fat_g, fiber_g FROM nutrition_foods WHERE provider_id = '7001'`).Scan(&kcal, &prot, &carbs, &fat, &fibre)
	if *kcal != 250.5 || *prot != 7.123456789 || carbs == nil || *carbs != 0 || *fat != 12.3 || fibre != nil {
		t.Fatalf("7001: %v %v %v %v %v", deref(kcal), deref(prot), deref(carbs), deref(fat), deref(fibre))
	}
	d.QueryRow(`SELECT kcal, protein_g, fiber_g FROM nutrition_foods WHERE provider_id = '7002'`).Scan(&kcal, &prot, &fibre)
	if *kcal != 100 || prot != nil || *fibre != 3.3333333333 {
		t.Fatalf("7002: %v %v %v", deref(kcal), deref(prot), deref(fibre))
	}
	if rowCount(t, d, `provider_id = '7006' AND protein_g IS NULL AND kcal = 50`) != 1 {
		t.Fatal("a blank amount was not NULL")
	}
	if rowCount(t, d, `provider_id = '7004' AND name = 'Test Drive-Thru Combo (older numbers)'`) != 1 {
		t.Fatal("fast food group not marked")
	}
	if rowCount(t, d, `provider_id = '7002' AND name = 'Test, with comma and "quotes"'`) != 1 || rowCount(t, d, `provider_id = '7003'`) != 0 {
		t.Fatal("quoted name or copy handling wrong")
	}
	// A re-run is a no-op, and the skipped copy is not archived or counted as dropped.
	again := mustRun(t, repo, cnfSrc, file, true, at2)
	if again.Inserted+again.Versioned+again.Archived != 0 {
		t.Fatalf("%+v", again)
	}
}

func TestCNFRequiresItsColumns(t *testing.T) {
	repo, _ := testRepo(t, true)
	file := writeZip(t, map[string]string{
		"Food_Name.csv":       "Food_Code,Food_Description_EN\n1,Test\n",
		"Nutrient_Amount.csv": "Food_Code,Nutrient_Code,Nutrient_Amount\n",
	})
	if _, err := run(t, repo, cnfSrc, file, true, at1); err == nil {
		t.Fatal("accepted a Food_Name.csv without Food_Source_Code")
	}
}
