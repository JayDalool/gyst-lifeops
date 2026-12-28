package guard

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// GYST-204 P3 code review cycle 1: one named test per finding. Values are
// published test numbers or fictional.

// Finding 1: a card or SIN is tested on its own digits, so a number that follows
// it after one separator cannot hide it.
func TestFilterCardWithExpiryAndCvvIsDetected(t *testing.T) {
	for name, text := range map[string]string{
		"expiry and cvv": "card 4111 1111 1111 1111 12/28 cvv 123",
		"expiry newline": "4111 1111 1111 1111\n12/28",
		"cvv only":       "visa 4111 1111 1111 1111 123",
		"two spaces":     "4111  1111  1111  1111 12/28",
		"spaced dash":    "4111 - 1111 - 1111 - 1111 12/28",
	} {
		s16Want(t, name, text, KindCard)
	}
}

func TestFilterSINFollowedByYearIsDetected(t *testing.T) {
	sin := s16Group(s16Luhn("24645428"), 3, " ")
	for name, text := range map[string]string{
		"year with word":    "SIN: " + sin + " 2026",
		"year no word":      sin + " 2026",
		"year before":       "in 2026 " + sin,
		"dashed with year":  strings.ReplaceAll(sin, " ", "-") + " 2026",
		"word and run next": "SIN " + s16Luhn("24645428") + " 2026",
	} {
		s16Want(t, name, text, KindSIN)
	}
}

// Finding 2: skip by exact path, so the same key names inside a tool_use input
// or a tool result are read.
func TestFilterBodyReadsCardUnderToolUseInputData(t *testing.T) {
	card := "4111111111111111"
	for name, body := range map[string]string{
		"tool_use input data": fmt.Sprintf(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"save","input":{"data":"%s"}}]}]}`, card),
		"metadata role":       `{"metadata":{"role":"password: Tr0ub4dor&3"}}`,
		"tool_result data":    fmt.Sprintf(`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":{"data":"%s"}}]}]}`, card),
		"nested id":           fmt.Sprintf(`{"profile":{"id":"%s"}}`, card),
		"nested model":        fmt.Sprintf(`{"profile":{"model":"%s"}}`, card),
	} {
		if !ScreenBody([]byte(body)).Hit() {
			t.Errorf("%s: not caught", name)
		}
	}
	// The named identifier paths are still skipped.
	skipped := fmt.Sprintf(`{"model":"%s","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"%s"}},{"type":"tool_result","tool_use_id":"%s","content":"hi"}]}]}`, card, card, card)
	if ScreenBody([]byte(skipped)).Hit() {
		t.Error("an identifier path was read")
	}
}

// Finding 3: a seeded corpus of the number shapes Jay's own text is full of.
// The plan's limit is no hit in bare numbers without context. Two shapes
// cannot reach it and are measured and capped here, not hidden: three
// space-separated 3-digit numbers (the tech review's condition 5 makes a
// grouped 3-3-3 Luhn-valid run a SIN, about 1 in 10 pass Luhn) and four
// space-separated 4-digit numbers (a card-shaped run).
func TestFilterSeededFalsePositiveRate(t *testing.T) {
	const n = 2000
	rng := rand.New(rand.NewSource(204))
	digits := func(k int) string {
		var b strings.Builder
		b.WriteByte(byte('1' + rng.Intn(9)))
		for i := 1; i < k; i++ {
			b.WriteByte(byte('0' + rng.Intn(10)))
		}
		return b.String()
	}
	list := func(count, width int, sep string) string {
		parts := make([]string, count)
		for i := range parts {
			parts[i] = digits(width)
		}
		return strings.Join(parts, sep)
	}
	shapes := []struct {
		name string
		max  float64 // percent
		gen  func() string
	}{
		{"step list (7 days, comma)", 0, func() string { return "Steps this week: " + list(7, 4+rng.Intn(2), ", ") }},
		{"step list (7 days, space)", 0, func() string { return "Steps: " + list(7, 5, " ") }},
		{"macro list (3 x 3-digit, comma)", 0, func() string { return "Macros " + list(3, 3, ", ") }},
		{"sets and reps (NxN at W)", 0, func() string {
			return fmt.Sprintf("Squat %dx%d at %d lb, bench %dx%d at %d lb", 3+rng.Intn(4), 3+rng.Intn(8), 100+rng.Intn(200), 3+rng.Intn(4), 3+rng.Intn(8), 100+rng.Intn(150))
		}},
		// Four 4-digit numbers one space apart ARE a card-shaped run; the ones
		// with an issuer prefix and a valid Luhn check are read as a card.
		{"four 4-digit numbers (space)", 4, func() string { return "Meal plan " + list(4, 4, " ") }},
		{"unix timestamp", 0, func() string { return fmt.Sprintf("Synced at %d", 1700000000+rng.Intn(100000000)) }},
		{"ISO date", 0, func() string {
			return fmt.Sprintf("Dentist on 20%02d-%02d-%02d", 20+rng.Intn(10), 1+rng.Intn(12), 1+rng.Intn(28))
		}},
		{"phone (3-3-4)", 0, func() string { return fmt.Sprintf("Call 204-555-%04d", rng.Intn(10000)) }},
		{"phone near Manitoba", 0, func() string {
			return fmt.Sprintf("Winnipeg, Manitoba 204-%03d-%04d", 200+rng.Intn(800), rng.Intn(10000))
		}},
		{"EAN-13 food barcode", 0, func() string { return "Oats, barcode " + ean13(rng, digits(12)) }},
		{"three 3-digit numbers (space)", 12, func() string { return "Order " + list(3, 3, " ") }},
	}
	for _, s := range shapes {
		hits := 0
		for i := 0; i < n; i++ {
			if Screen(s.gen()).Hit() {
				hits++
			}
		}
		rate := 100 * float64(hits) / n
		t.Logf("false-positive rate %-34s %d of %d = %.2f%% (limit %.0f%%)", s.name, hits, n, rate, s.max)
		if rate > s.max {
			t.Errorf("%s: %.2f%% over the %.0f%% limit", s.name, rate, s.max)
		}
	}
}

// ean13 appends the EAN-13 check digit (weights 1,3) to 12 digits.
func ean13(_ *rand.Rand, d12 string) string {
	sum := 0
	for i := 0; i < 12; i++ {
		w := 1
		if i%2 == 1 {
			w = 3
		}
		sum += int(d12[i]-'0') * w
	}
	return d12 + fmt.Sprint((10-sum%10)%10)
}

// Finding 4: a province name alone is not enough for a date or a phone number.
func TestFilterManitobaDateAndPhoneAreNotHealthCards(t *testing.T) {
	for _, text := range []string{
		"Moved to Manitoba on 2026-12-28",
		"Winnipeg, Manitoba 204-555-0123",
		"Manitoba (204) 555 0123",
		"Dentist in Ontario on 2026/12/28",
		"Quebec office 514-555-0188",
		"Unix time 1700000000 ms 568",
	} {
		if r := Screen(text); r.Hit() {
			t.Errorf("hit %v: %q", r.kinds, text)
		}
	}
	// A real health-card word still reads a date-shaped or phone-shaped run.
	s16Want(t, "health card word", "health card 2045550123", KindHealthCard)
	s16Want(t, "province with plain run", "Manitoba 12345678", KindHealthCard)
}

// Finding 5: full-width digits are folded without x/text.
func TestFilterFullwidthCardIsDetected(t *testing.T) {
	full := s16Rep("4111111111111111", func(r rune) string { return string(r - '0' + 0xFF11 - 1) })
	// 0xFF10 is the full-width zero; U+FF11..U+FF19 cover 1..9.
	if !strings.ContainsRune(full, 0xFF14) || !strings.ContainsRune(full, 0xFF11) {
		t.Fatalf("not full-width: %q", full)
	}
	s16Want(t, "fullwidth card", "card "+full, KindCard)
	s16Want(t, "fullwidth spaced", "\uff14\uff11\uff11\uff11 \uff11\uff11\uff11\uff11 \uff11\uff11\uff11\uff11 \uff11\uff11\uff11\uff11", KindCard)
}

// Finding 6: a SIN alone needs 3-3-3 grouping or a context word.
func TestFilterBareSINNeedsGroupingOrContext(t *testing.T) {
	bare := s16Luhn("24645428")
	if !luhn(bare) || len(bare) != 9 {
		t.Fatalf("setup: %q", bare)
	}
	for _, text := range []string{bare, "Order " + bare + " shipped", "ref " + bare} {
		if r := Screen(text); r.Hit() {
			t.Errorf("bare run hit %v: %q", r.kinds, text)
		}
	}
	grouped := s16Group(bare, 3, " ")
	for name, text := range map[string]string{
		"grouped spaces": grouped,
		"grouped dashes": strings.ReplaceAll(grouped, " ", "-"),
		"grouped dots":   strings.ReplaceAll(grouped, " ", "."),
		"context word":   "SIN " + bare,
		"context french": "NAS: " + bare,
		"context long":   "my social insurance number is " + bare,
	} {
		s16Want(t, name, text, KindSIN)
	}
}
