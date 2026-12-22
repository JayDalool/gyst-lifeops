package handlers

import (
	"strings"

	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/services"
)

// GYST-304: one photo of a mixed plate came back as the same food twice, or as
// a dish plus its own parts ("curry with rice", "curry", "rice"), and every one
// was saved. The prompt now asks for each food once, but the model is not
// trusted to obey: this is the server-side guard. It only ever looks at the
// model's photo items, never at rows Jay typed or at the saved diary.

// photoName is the one name form the guard compares: trimmed, spaces
// collapsed, lower-cased (the same form the diary uses for food names). Nothing
// fuzzier on purpose: shared words never make two foods "the same".
func photoName(s string) string { return services.NormalizeFoodName(s) }

// plainName is a name for a note: trimmed and collapsed, case kept.
func plainName(s string) string { return strings.Join(strings.Fields(s), " ") }

// dishParts splits a combined dish name at " with " and " and ". Names without
// a joiner have no parts.
func dishParts(norm string) []string {
	padded := " " + norm + " "
	if !strings.Contains(padded, " with ") && !strings.Contains(padded, " and ") {
		return nil
	}
	var parts []string
	for _, chunk := range strings.Split(strings.ReplaceAll(padded, " and ", " with "), " with ") {
		if p := strings.TrimSpace(chunk); p != "" {
			parts = append(parts, p)
		}
	}
	return parts
}

// mergePhotoItems says which model items to show for review (keep, ascending
// original indexes) and a plain note for each one it left out.
//
//   - Pass 1: an item whose name equals an earlier item's is dropped; the first
//     is kept and the amounts are not added (Jay, 2026-12-21).
//   - Pass 2: a name with " with " or " and " is a dish made of parts. A part
//     counts only when another kept item has exactly that name. Two or more
//     listed parts drop the dish; exactly one drops that part (the dish already
//     contains it); none keeps the dish as one item.
func mergePhotoItems(items []healthcoach.FoodPhotoItem) (keep []int, notes []string) {
	dropped := make([]bool, len(items))
	norm := make([]string, len(items))
	first := map[string]int{}
	for i, it := range items {
		norm[i] = photoName(it.Name)
		if _, dup := first[norm[i]]; dup && norm[i] != "" {
			dropped[i] = true
			notes = append(notes, plainName(it.Name)+" was listed twice; kept once. Change its grams if there were two portions.")
			continue
		}
		first[norm[i]] = i
	}
	for i, it := range items {
		if dropped[i] {
			continue
		}
		var listed []int // kept items that are exactly one part of this dish
		seen := map[string]bool{}
		for _, part := range dishParts(norm[i]) {
			if seen[part] {
				continue
			}
			seen[part] = true
			if j, ok := first[part]; ok && j != i && !dropped[j] {
				listed = append(listed, j)
			}
		}
		switch {
		case len(listed) >= 2:
			dropped[i] = true
			names := make([]string, len(listed))
			for k, j := range listed {
				names[k] = plainName(items[j].Name)
			}
			notes = append(notes, plainName(it.Name)+" was left out because "+strings.Join(names, " and ")+" are listed on their own.")
		case len(listed) == 1:
			j := listed[0]
			dropped[j] = true
			notes = append(notes, plainName(items[j].Name)+" was left out because it is already part of "+plainName(it.Name)+".")
		}
	}
	for i := range items {
		if !dropped[i] {
			keep = append(keep, i)
		}
	}
	return keep, notes
}
