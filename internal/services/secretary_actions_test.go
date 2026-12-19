package services

import (
	"encoding/json"
	"strings"
	"testing"
)

// GYST-269: the payload rules of the two Actions, with each edge. Made-up text.

func TestTaskCreateValidate(t *testing.T) {
	a := &taskCreate{}
	ok, err := a.Validate([]byte(`{"title":"  Water the example ferns  ","due_date":"2028-02-29"}`))
	if err != nil {
		t.Fatal(err)
	}
	var p taskPayload
	_ = json.Unmarshal(ok, &p)
	if p.Title != "Water the example ferns" || p.Priority != "medium" || p.Category != "personal" || p.DueDate != "2028-02-29" {
		t.Fatalf("canonical %+v", p)
	}
	for name, raw := range map[string]string{
		"empty title":      `{"title":"   "}`,
		"title 201 runes":  `{"title":"` + strings.Repeat("é", 201) + `"}`,
		"description 2001": `{"title":"x","description":"` + strings.Repeat("a", 2001) + `"}`,
		"not a leap day":   `{"title":"x","due_date":"2027-02-29"}`,
		"bad date shape":   `{"title":"x","due_date":"24/12/2026"}`,
		"unknown field":    `{"title":"x","reminder_time":"09:00"}`,
		"trailing":         `{"title":"x"}x`,
		"bidi in title":    "{\"title\":\"a\\u202Eb\"}",
		"newline in title": `{"title":"a\nb"}`,
		"bad priority":     `{"title":"x","priority":"urgent"}`,
		"bad category":     `{"title":"x","category":"sim rig"}`,
	} {
		if _, err := a.Validate([]byte(raw)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := a.Validate([]byte(`{"title":"` + strings.Repeat("é", 200) + `"}`)); err != nil {
		t.Errorf("200 runes refused: %v", err)
	}
}

func TestProjectCreateValidate(t *testing.T) {
	a := &projectCreate{}
	if _, err := a.Validate([]byte(`{"name":"Example garden plan","start_date":"2026-12-01","target_date":"2026-12-01","category":"sim rig"}`)); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{
		"target before start": `{"name":"x","start_date":"2026-12-02","target_date":"2026-12-01"}`,
		"no name":             `{"description":"x"}`,
		"bad category":        `{"name":"x","category":"finance"}`,
		"unknown field":       `{"name":"x","parent_project_id":3}`,
	} {
		if _, err := a.Validate([]byte(raw)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestSecretaryActionsAreAdditionsOnly(t *testing.T) {
	s := &Service{}
	for _, a := range s.SecretaryActions() {
		if !a.AllowedWhenTainted() || a.Agent() != "secretary" || a.StepUp() != 0 {
			t.Errorf("%s has unexpected policy", a.Kind())
		}
	}
}
