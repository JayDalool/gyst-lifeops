package handlers

import (
	"regexp"
	"testing"
)

// GYST-266: the Secretary page loads ui-health-v3.css on its own, so its ?v= pin must be the one
// layout.html ships. A stale pin serves installed apps an old copy of the same file.
func TestAssistantHealthV3PinMatchesLayout(t *testing.T) {
	re := regexp.MustCompile(`/static/css/ui-health-v3\.css\?v=[\w.-]+`)
	layout := re.FindAllString(readTemplate(t, "layout.html"), -1)
	assistant := re.FindAllString(readTemplate(t, "assistant.html"), -1)
	if len(layout) != 1 || len(assistant) != 1 {
		t.Fatalf("want one ui-health-v3.css link in each template, got layout %v, assistant %v", layout, assistant)
	}
	if layout[0] != assistant[0] {
		t.Errorf("assistant.html pins %s but layout.html pins %s", assistant[0], layout[0])
	}
}
