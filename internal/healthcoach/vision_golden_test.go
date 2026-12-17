package healthcoach

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"reflect"
	"strings"
	"testing"
)

// GYST-180: the photo request to each provider is pinned by a golden body.
// GYST-180 goldens skipped the schema, so a schema change could pass unseen.
// Since GYST-239 the schema is pinned too: only the system/instructions text
// may change without a test failure. A schema change needs
// -update-vision-golden and a reviewed diff. The model, limits, image slot and
// the user sentence must stay as captured. The image base64 is replaced by a
// placeholder so the file holds no photo.

var updateGolden = flag.Bool("update-vision-golden", false, "rewrite the vision request goldens (review the diff by hand)")

const goldenUserText = "Identify the foods in this meal photo."

// goldenBody replaces the image data and returns an indented, key-sorted body.
func goldenBody(t *testing.T, req map[string]any, openai bool) ([]byte, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(req)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if openai {
		content := m["input"].([]any)[0].(map[string]any)["content"].([]any)
		for _, p := range content {
			part := p.(map[string]any)
			if part["type"] == "input_image" {
				part["image_url"] = "data:image/jpeg;base64,<IMAGE_BASE64>"
			}
		}
	} else {
		content := m["messages"].([]any)[0].(map[string]any)["content"].([]any)
		for _, p := range content {
			part := p.(map[string]any)
			if part["type"] == "image" {
				part["source"].(map[string]any)["data"] = "<IMAGE_BASE64>"
			}
		}
	}
	out, _ := json.MarshalIndent(m, "", "  ")
	return append(out, '\n'), m
}

// withoutPrompt drops the only part a golden may change without review: the
// system/instructions text. The schema subtree stays in the compare.
func withoutPrompt(m map[string]any, openai bool) map[string]any {
	raw, _ := json.Marshal(m)
	var c map[string]any
	_ = json.Unmarshal(raw, &c)
	if openai {
		delete(c, "instructions")
	} else {
		delete(c, "system")
	}
	return c
}

// goldenMismatch reports whether a request differs from the golden anywhere
// outside system/instructions.
func goldenMismatch(got, want map[string]any, openai bool) bool {
	return !reflect.DeepEqual(withoutPrompt(got, openai), withoutPrompt(want, openai))
}

// loadGolden reads a golden file into a map.
func loadGolden(t *testing.T, file string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + file)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func checkGolden(t *testing.T, file string, req map[string]any, openai bool) {
	t.Helper()
	body, got := goldenBody(t, req, openai)
	path := "testdata/" + file
	if *updateGolden {
		if err := os.WriteFile(path, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var wantMap map[string]any
	if err := json.Unmarshal(want, &wantMap); err != nil {
		t.Fatal(err)
	}
	if goldenMismatch(got, wantMap, openai) {
		t.Fatalf("request differs from the golden outside system/instructions:\n%s\nwant:\n%s", body, want)
	}
	if bytes.Contains(want, []byte("/9j/")) || bytes.Contains(want, []byte("ZmFrZS1pbWFnZQ")) {
		t.Fatal("golden holds image bytes")
	}
}

func TestAnthropicRequestGolden(t *testing.T) {
	a, f := newFake(t, textMessage("end_turn", goodVision))
	a.WithPhotoModel("claude-photo-test")
	if _, err := a.AnalyzeFoodPhoto(context.Background(), fakeJPEG); err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "anthropic_food_photo_request.golden.json", f.requests[0], false)
	// The user text is byte-identical and is the only text block.
	content := f.requests[0]["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if len(content) != 2 || content[1].(map[string]any)["text"] != goldenUserText {
		t.Fatalf("user content %v", content)
	}
}

func TestOpenAIRequestGolden(t *testing.T) {
	o, f := newOAIFake(t, jsonReply(200, visionReply(goodVision)))
	o.WithVisionModel("vision-test-model")
	if _, err := o.AnalyzeFoodPhoto(context.Background(), fakeJPEG); err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "openai_food_photo_request.golden.json", f.requests[0], true)
	content := f.requests[0]["input"].([]any)[0].(map[string]any)["content"].([]any)
	if len(content) != 2 || content[0].(map[string]any)["text"] != goldenUserText ||
		!strings.HasPrefix(content[1].(map[string]any)["image_url"].(string), "data:image/jpeg;base64,") {
		t.Fatalf("user content %v", content)
	}
}

// goldenAdapters lists the two photo goldens and where their schema sits.
var goldenAdapters = []struct {
	name   string
	file   string
	openai bool
}{
	{"anthropic", "anthropic_food_photo_request.golden.json", false},
	{"openai", "openai_food_photo_request.golden.json", true},
}

// schemaOf returns the strict JSON schema inside a request body.
func schemaOf(m map[string]any, openai bool) map[string]any {
	if openai {
		return m["text"].(map[string]any)["format"].(map[string]any)["schema"].(map[string]any)
	}
	return m["output_config"].(map[string]any)["format"].(map[string]any)["schema"].(map[string]any)
}

// clone returns a deep copy of a decoded JSON map.
func clone(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var c map[string]any
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// TestGoldenComparisonPinsSchema: every schema mutation must be seen by the
// golden compare, and a system/instructions-only change must not be.
func TestGoldenComparisonPinsSchema(t *testing.T) {
	for _, ad := range goldenAdapters {
		t.Run(ad.name, func(t *testing.T) {
			golden := loadGolden(t, ad.file)
			if goldenMismatch(clone(t, golden), golden, ad.openai) {
				t.Fatal("an unchanged copy of the golden mismatches")
			}
			item := func(s map[string]any) map[string]any {
				return s["properties"].(map[string]any)["items"].(map[string]any)["items"].(map[string]any)
			}
			prop := func(s map[string]any, name string) map[string]any {
				return item(s)["properties"].(map[string]any)[name].(map[string]any)
			}
			mutations := []struct {
				name  string
				apply func(s map[string]any)
			}{
				{"a extra item property", func(s map[string]any) {
					item(s)["properties"].(map[string]any)["extra"] = map[string]any{"type": "string"}
				}},
				{"b item additionalProperties true", func(s map[string]any) {
					item(s)["additionalProperties"] = true
				}},
				{"c name dropped from items.required", func(s map[string]any) {
					req := item(s)["required"].([]any)
					item(s)["required"] = req[1:]
				}},
				{"d role enum value dropped", func(s map[string]any) {
					e := prop(s, "role")["enum"].([]any)
					prop(s, "role")["enum"] = e[:len(e)-1]
				}},
				{"e est_kcal type number only", func(s map[string]any) {
					prop(s, "est_kcal")["type"] = "number"
				}},
				{"f top-level required dropped", func(s map[string]any) {
					s["required"] = []any{"items", "uncertainties"}
				}},
				{"g uncertainties items type changed", func(s map[string]any) {
					s["properties"].(map[string]any)["uncertainties"].(map[string]any)["items"] = map[string]any{"type": "number"}
				}},
			}
			for _, m := range mutations {
				c := clone(t, golden)
				m.apply(schemaOf(c, ad.openai))
				if !goldenMismatch(c, golden, ad.openai) {
					t.Errorf("mutation %s not detected", m.name)
				}
			}
			// Control: only the prompt text changes, so the compare must pass.
			c := clone(t, golden)
			if ad.openai {
				c["instructions"] = "changed prompt text"
			} else {
				c["system"].([]any)[0].(map[string]any)["text"] = "changed prompt text"
			}
			if goldenMismatch(c, golden, ad.openai) {
				t.Error("a system/instructions-only change was reported as a mismatch")
			}
		})
	}
}
