package handlers

import "testing"

// GYST-331: at 188 px the diary row (picture, copy column, nowrap Remove button) left the copy
// column a sliver, so the food name broke one letter per line and Remove ran off the edge. The
// row must wrap so Remove drops under the text, and the copy column keeps a readable basis.
func TestDiaryRowWrapsAtNarrowWidth(t *testing.T) {
	var row, copyCol map[string]string
	for _, r := range parseCSS(readStatic(t, "css/ui-health-v3.css")) {
		if r.Media != "" {
			continue
		}
		switch r.Selector {
		case "#diary .hv3-row":
			row = r.Decls
		case "#diary .hv3-row-copy":
			copyCol = r.Decls
		}
	}
	if row == nil || row["flex-wrap"] != "wrap" {
		t.Errorf("#diary .hv3-row must set flex-wrap: wrap, got %v", row)
	}
	if copyCol == nil || copyCol["flex"] != "1 1 7rem" {
		t.Errorf("#diary .hv3-row-copy must set flex: 1 1 7rem, got %v", copyCol)
	}
}
