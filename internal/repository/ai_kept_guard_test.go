package repository

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// GYST-195 guard: the four ai_kept_* columns are written by the camera confirm
// path only, and read through models.ItemEstimated only. A future editor of a
// free-form item (an amount edit, a new insert) must reset or set them
// deliberately, so any new writer of a value column on nutrition_meal_items,
// or any new mention of the decision, fails here until a reviewer registers it.

var (
	keptWriteRe = regexp.MustCompile("(?is)(INSERT(?: OR \\w+)? INTO|REPLACE INTO|UPDATE)\\s+nutrition_meal_items\\b[^`\"]*")
	keptSetRe   = regexp.MustCompile(`(?is)\bSET\b(.*)`)
	// value columns whose change can make a stored decision stale
	keptValueRe = regexp.MustCompile(`(?i)\b(amount|grams|kcal|protein_g|carbs_g|fat_g|fiber_g|nutrition_provenance|ai_est_\w+)\s*=`)
)

// registered Go files allowed to name the decision at all
var keptNamers = map[string]bool{
	"internal/models/nutrition.go":          true, // AIKept type, the one reader ItemEstimated
	"internal/repository/nutrition.go":      true, // INSERT and SELECT of the columns
	"internal/services/nutrition_camera.go": true, // the camera confirm writer
}

// registered writers of nutrition_meal_items by kind (at most this many)
var keptWriters = map[string]map[string]int{
	"internal/repository/nutrition.go": {
		"insert-with-decision": 1, // CreateMealWithItems (camera)
		"insert":               1, // CreateMealWithMirroredFood (linked rows, columns stay NULL)
		"update-value":         1, // UpdateDiaryItemAmount (linked rows only, services refuses a free-form row)
	},
}

func keptScan(files map[string]string) []string {
	var bad []string
	count := map[string]int{}
	for name, src := range files {
		if !keptNamers[name] && (strings.Contains(src, "AIKept") || strings.Contains(src, "ai_kept_")) {
			bad = append(bad, name+": names the per-value decision but is not a registered writer or reader")
		}
		if !strings.HasSuffix(name, "internal/models/nutrition.go") && name != "internal/repository/nutrition.go" && strings.Contains(src, "ItemEstimated(") {
			bad = append(bad, name+": calls ItemEstimated; the day total and the diary row are the only readers")
		}
		for _, m := range keptWriteRe.FindAllString(src, -1) {
			upd := strings.HasPrefix(strings.ToUpper(strings.TrimSpace(m)), "UPDATE")
			kind := "insert"
			switch {
			case upd && strings.Contains(m, "ai_kept_"):
				bad = append(bad, name+": an UPDATE sets ai_kept_*")
				continue
			case upd:
				set := ""
				if g := keptSetRe.FindStringSubmatch(m); g != nil {
					set = g[1]
				}
				if !keptValueRe.MatchString(set) {
					continue // archived_at and the like
				}
				kind = "update-value"
			case strings.Contains(m, "ai_kept_"):
				kind = "insert-with-decision"
			}
			count[name+"|"+kind]++
		}
	}
	for k, n := range count {
		i := strings.LastIndex(k, "|")
		if n > keptWriters[k[:i]][k[i+1:]] {
			bad = append(bad, k[:i]+": unregistered "+k[i+1:]+" of nutrition_meal_items")
		}
	}
	return bad
}

func repoGoFiles(t *testing.T) map[string]string {
	t.Helper()
	root := filepath.Join("..", "..")
	out := map[string]string{}
	for _, dir := range []string{"internal", "cmd"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			b, rerr := os.ReadFile(p)
			if rerr != nil {
				t.Fatal(rerr)
			}
			rel, _ := filepath.Rel(root, p)
			out[filepath.ToSlash(rel)] = string(b)
			return nil
		})
	}
	if len(out) < 50 {
		t.Fatalf("scan found only %d Go files: wrong root", len(out))
	}
	return out
}

func TestOnlyTheCameraConfirmPathWritesAIKept(t *testing.T) {
	if bad := keptScan(repoGoFiles(t)); len(bad) != 0 {
		t.Fatalf("GYST-195 guard:\n%s", strings.Join(bad, "\n"))
	}
}

// Shown red: each planted site is caught, and the real tree has none.
func TestAIKeptGuardCatchesPlantedSites(t *testing.T) {
	real := repoGoFiles(t)
	for name, plant := range map[string]map[string]string{
		"a handler writes the decision": {"internal/handlers/x.go": "var _ = `UPDATE nutrition_meal_items SET ai_kept_kcal = 1 WHERE id = ?`"},
		"a service names the decision":  {"internal/services/other.go": "func f(it models.DiaryItem) { it.AIKept.Kcal = nil }"},
		"a second value update":         {"internal/repository/nutrition.go": real["internal/repository/nutrition.go"] + "\nvar _ = `UPDATE nutrition_meal_items SET kcal = ? WHERE id = ?`"},
		"a second insert":               {"internal/repository/nutrition.go": real["internal/repository/nutrition.go"] + "\nvar _ = `INSERT INTO nutrition_meal_items (meal_id) VALUES (1)`"},
		"an insert in another file":     {"internal/services/other.go": "var _ = `INSERT INTO nutrition_meal_items (meal_id) VALUES (1)`"},
		"a second reader":               {"internal/handlers/x.go": "var _ = models.ItemEstimated(a, b)"},
	} {
		files := map[string]string{}
		for k, v := range real {
			files[k] = v
		}
		for k, v := range plant {
			files[k] = v
		}
		if len(keptScan(files)) == 0 {
			t.Errorf("%s: not caught", name)
		}
	}
}
