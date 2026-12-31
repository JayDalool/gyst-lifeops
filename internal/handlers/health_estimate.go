package handlers

import (
	"strconv"
	"strings"

	"lifeops-tracker/internal/models"
)

// AI estimate labels (GYST-180). A GYST day's total can include macros the
// photo AI estimated. Every screen that shows that total, and the Coach and
// the Secretary, take their wording from DayIntake.Estimated through the
// helpers in this file, so no surface counts provenance or phrases the label
// on its own and none can forget it. Each surface shows its note only when its
// own value is estimated (GYST-332), so a protein-only AI food never labels calories. Numbers use formatThousands, the same
// whole-number rounding as the totals they sit beside.

// HealthEstimateView is the label for one day's AI-estimated share.
type HealthEstimateView struct {
	Present  bool
	Items    int
	Kcal     HealthMetricView // nil sum: not Present
	ProteinG HealthMetricView
	// Macros: some protein, carbs or fat is still an AI estimate. Gates the
	// macros notes, as Kcal gates the calorie ones.
	Macros bool
	// CarbsG and FatG: that macro is still an AI estimate (GYST-334).
	CarbsG, FatG bool
	// Note is "Includes AI estimates: 2 items, about 410 kcal".
	Note string
	// ProteinNote labels a protein figure (the checklist row): "Includes AI
	// estimates: about 22 g protein". Empty when no protein is still estimated.
	ProteinNote string
}

func itemsText(n int) string {
	if n == 1 {
		return "1 item"
	}
	return strconv.Itoa(n) + " items"
}

// estimateNote is the one sentence every day-total screen shows. The kcal part
// is left out, never zeroed, when no estimated item has calories.
func estimateNote(e models.EstimatedIntake) string {
	if e.Items <= 0 {
		return ""
	}
	n := "Includes AI estimates: " + itemsText(e.Items)
	if e.Kcal != nil {
		n += ", about " + formatThousands(*e.Kcal) + " kcal"
	}
	return n
}

func buildEstimateView(e models.EstimatedIntake) HealthEstimateView {
	if e.Items <= 0 {
		return HealthEstimateView{}
	}
	v := HealthEstimateView{Present: true, Items: e.Items, Kcal: metricFromFloat(e.Kcal, "kcal"),
		ProteinG: metricFromFloat(e.ProteinG, "g"), Macros: e.Macros, CarbsG: e.CarbsG, FatG: e.FatG, Note: estimateNote(e)}
	if e.ProteinG != nil {
		v.ProteinNote = "Includes AI estimates: about " + formatThousands(*e.ProteinG) + " g protein"
	}
	return v
}

// estimateDaysNote labels a multi-day figure: "Includes AI estimates on 3 of
// 7 days". suffix is appended for the plan comparison ("counted").
func estimateDaysNote(withEstimates, of int, suffix string) string {
	if withEstimates <= 0 {
		return ""
	}
	n := "Includes AI estimates on " + strconv.Itoa(withEstimates) + " of " + strconv.Itoa(of) + " days"
	if suffix != "" {
		n += " " + suffix
	}
	return n
}

// estimateValueDaysNote names one value for the plan comparison (GYST-333):
// "Calories include AI estimates on 2 of 6 days counted".
func estimateValueDaysNote(name string, withEstimates, of int) string {
	if withEstimates <= 0 {
		return ""
	}
	verb := "includes"
	if name == "Calories" {
		verb = "include"
	}
	return name + " " + verb + " AI estimates on " + strconv.Itoa(withEstimates) + " of " + strconv.Itoa(of) + " days counted"
}

// aiEstimated is the Coach's and the brief's aggregate: counts and totals of
// values already inside the day's totals, never names, photos, ids or dates.
// It is nil (key absent) when the day has no estimated item.
func (e HealthEstimateView) aiEstimated(note string) map[string]any {
	if !e.Present {
		return nil
	}
	return map[string]any{
		"items":     e.Items,
		"kcal":      metricOrNil(e.Kcal),
		"protein_g": metricOrNil(e.ProteinG),
		"note":      note,
	}
}

// aiChecklistCoachNote is the note of the checklist tool's ai_estimated: its
// measured protein row includes AI estimates.
const aiChecklistCoachNote = "The protein value in this checklist includes AI estimates from meal photos; treat it as approximate, not measured, and call it an AI estimate."

// aiEstimatedCoachNoteFor tells the model how to treat the numbers, naming only
// the figures that include an AI-estimated amount (GYST-334), as the screens
// do. The totals it sends (eaten, budget, energy balance) all use the same
// intake. A fully estimated day keeps the earlier sentence word for word.
func aiEstimatedCoachNoteFor(e HealthEstimateView) string {
	var parts []string
	if e.Kcal.Present {
		parts = append(parts, "eaten calories", "the budget", "energy_balance_so_far")
	}
	var macros []string
	if e.CarbsG {
		macros = append(macros, "carbs")
	}
	if e.FatG {
		macros = append(macros, "fat")
	}
	if e.ProteinG.Present {
		macros = append(macros, "protein")
	}
	if len(macros) > 0 {
		total := "totals"
		if len(macros) == 1 {
			total = "total"
		}
		parts = append(parts, "the "+joinAnd(macros)+" "+total+" in macros")
	}
	if len(parts) == 0 {
		parts = []string{"the food totals"}
	}
	return "These totals include AI estimates from meal photos: " + joinAnd(parts) + ". items counts the estimated foods even when kcal or protein_g here is null. Treat all of them as approximate, not measured, and call them an AI estimate."
}

// joinAnd renders "a", "a and b", "a, b and c".
func joinAnd(p []string) string {
	switch len(p) {
	case 0:
		return ""
	case 1:
		return p[0]
	}
	return strings.Join(p[:len(p)-1], ", ") + " and " + p[len(p)-1]
}
