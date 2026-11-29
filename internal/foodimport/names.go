package foodimport

import (
	"strings"
	"unicode/utf8"
)

const (
	// maxNameRunes is the nutrition_foods CHECK on name and normalized_name.
	maxNameRunes = 120

	// olderNumbersSuffix marks fast-food rows whose numbers are old brand data
	// (Jay's answer to Q2, GYST-194). It is part of the stored name, so it shows
	// in search and in diary history without any screen change.
	olderNumbersSuffix = " (older numbers)"
)

// finalName shortens description to the column limit and adds the fast-food
// suffix. The suffix is added after the cut, with its room reserved first:
// cutting the suffixed name would remove the very mark it exists to show.
//
// A name over the limit is cut at the last ", " or "; " that leaves room for
// the ellipsis, else hard at the limit. The rule is deterministic, so a re-run
// produces the same names and the import stays idempotent. Only names are
// shortened; nutrient values are never touched.
func finalName(description string, fastFood bool) (name string, shortened bool) {
	name = strings.TrimSpace(description)
	limit := maxNameRunes
	if fastFood {
		limit -= utf8.RuneCountInString(olderNumbersSuffix)
	}
	if runes := []rune(name); len(runes) > limit {
		shortened = true
		// The cut keeps runes[:cut] plus "…", so the separator must start at or
		// before rune limit-1.
		cut := -1
		for i := limit - 1; i > 0; i-- {
			if runes[i] == ',' || runes[i] == ';' {
				if i+1 < len(runes) && runes[i+1] == ' ' {
					cut = i
					break
				}
			}
		}
		if cut <= 0 {
			cut = limit - 1
		}
		name = strings.TrimRight(string(runes[:cut]), " ") + "…"
	}
	if fastFood {
		name += olderNumbersSuffix
	}
	return name, shortened
}
