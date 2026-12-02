package foodimport

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The pins in code and in docs/DATA_SOURCES.md are one fact written twice.
func TestPinsMatchDataSourcesDoc(t *testing.T) {
	doc := readRepoFile(t, "docs/DATA_SOURCES.md")
	for _, s := range Sources {
		for _, want := range []string{s.URL, s.SHA256, strconv.FormatInt(s.Bytes, 10), s.DatasetVersion, "`" + s.Key + "`"} {
			if !strings.Contains(doc, want) {
				t.Errorf("%s: docs/DATA_SOURCES.md lacks %q", s.Key, want)
			}
		}
		if !strings.HasPrefix(s.DatasetVersion, s.Family) || len(s.DatasetVersion) > 40 {
			t.Errorf("%s: dataset_version %q must start with %q and fit 40 characters", s.Key, s.DatasetVersion, s.Family)
		}
	}
}

// Licence conditions (technical review condition 4).
func TestDataSourcesDocCarriesTheLicenceText(t *testing.T) {
	doc := readRepoFile(t, "docs/DATA_SOURCES.md")
	for _, want := range []string{
		"(Canadian Nutrient File, Health Canada, 2026)",
		"https://open.canada.ca/en/open-government-licence-canada",
		"USDA FoodData Central is the\n  source",
		"CC0 1.0",
		"Canadian Nutrient File\" in the app",
		"verified:    integrity_check ok",
		"cd /srv/server/repos/gyst-lifeops",
		"outside that checkout",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/DATA_SOURCES.md lacks %q", want)
		}
	}
}

func TestGitignoreGuardsDatasetFiles(t *testing.T) {
	ig := readRepoFile(t, ".gitignore")
	for _, want := range []string{"FoodData_Central_*", "cnf_fcen_*"} {
		if !strings.Contains(ig, want) {
			t.Errorf(".gitignore lacks %q", want)
		}
	}
}

// The archive SQL in the rollback section works as written on a database holding
// a CNF import, hides exactly that family, and leaves the others.
func TestDocumentedRollbackSQLArchivesOneFamily(t *testing.T) {
	doc := readRepoFile(t, "docs/DATA_SOURCES.md")
	m := regexp.MustCompile("(?s)```sql\n(UPDATE nutrition_foods SET archived_at.*?;)\n```").FindStringSubmatch(doc)
	if m == nil {
		t.Fatal("no rollback SQL in docs/DATA_SOURCES.md")
	}
	repo, d := testRepo(t, true)
	mustRun(t, repo, cnfSrc, cnfZip(t, []cnfRow{{"1", "Test CNF food", "20", "5"}}, []cnfAmt{{"1", "208", "10"}}), true, at1)
	mustRun(t, repo, foundationSrc, fdcZip(t, "FoundationFoods", fdcFoodJSON(2, "Test FDC food", "", nut{1008, 1})), true, at1)
	if _, err := d.Exec(m[1]); err != nil {
		t.Fatalf("documented SQL failed: %v", err)
	}
	if rowCount(t, d, `provider = 'cnf' AND archived_at IS NOT NULL`) != 1 || rowCount(t, d, `provider = 'usda_fdc' AND archived_at IS NULL`) != 1 {
		t.Fatal("the documented SQL did not archive exactly the CNF family")
	}
	found, err := repo.SearchNutritionFoods("test", 20)
	if err != nil || len(found) != 1 || found[0].Provider != "usda_fdc" {
		t.Fatalf("%+v %v", found, err)
	}
}
