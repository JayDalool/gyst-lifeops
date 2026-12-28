package guard

import (
	"regexp"
	"strings"
)

// Canadian provincial health-card numbers (S16 names the health-card kind; the
// plan's c3 detector list is the spec). Two classes:
//
//   - strong shapes hit alone: Ontario (10 digits, 2-letter version code, mod
//     10), Quebec (4 letters and 8 digits), BC (10 digits starting 9, grouped
//     4-3-3, mod 11);
//   - weak shapes (9, 8, 10, 12 digits, letter plus 7) hit only with a context
//     word within 100 characters, English or French, or a province name.
//
// Plan note, unconfirmed at build time: the Ontario mod-10 rule rests on a
// vendor page, BC's official check routine was not read, and Newfoundland and
// Labrador's 12 digits rest on "provision for 12 digits". The strong shapes
// therefore require their check; the weak shapes with a context word never
// drop a hit because a check fails, so an error in a rule costs only a false
// positive. Nine digits that pass Luhn and are grouped 3-3-3 are a SIN hit
// anyway (hasSIN).

var (
	// reHCContext is the health-card words. reHCProvince is a province name on
	// its own: GYST-204 P3 review, a date or phone number near "Manitoba" is
	// not a health card, so a province name never qualifies a date-shaped or
	// phone-shaped run (see shapedRuns); only a health-card word does.
	reHCContext  = regexp.MustCompile(`(?i)(?:health ?card|health (?:insurance|number|care number|services? number)|personal health|\bphin\b|\bphn\b|\bmcp\b|\bmsp\b|\bohip\b|\bramq\b|\bhcn\b|medicare|carte[- ]sant[ée]|assurance[- ]maladie)`)
	reHCProvince = regexp.MustCompile(`(?i)(?:manitoba|alberta|saskatchewan|new brunswick|nova scotia|prince edward|newfoundland|labrador|yukon|nunavut|northwest territories|ontario|qu[ée]bec|british columbia|nouveau-brunswick|nouvelle-[ée]cosse|colombie-britannique)`)
	reHCBC       = regexp.MustCompile(`\b9\d{3}[- ]\d{3}[- ]\d{3}\b`)
	reHCNWT      = regexp.MustCompile(`(?i)\b[A-Z]\d{7}\b`)
)

// hcWords gate reHCContext: the regexp runs only when one of these is in the
// text.
var hcWords = []string{"health", "phin", "phn", "mcp", "msp", "ohip", "ramq", "hcn", "medicare", "sant", "maladie",
	"manitoba", "alberta", "saskatchewan", "brunswick", "nova scotia", "prince edward", "newfoundland", "labrador",
	"yukon", "nunavut", "northwest", "ontario", "qu", "british columbia", "colombie", "cosse"}

func isUpper(c byte) bool  { return c >= 'A' && c <= 'Z' }
func isLetter(c byte) bool { return isUpper(c) || (c >= 'a' && c <= 'z') }

func (sc *scan) hasHealthCard() bool {
	t := sc.compact
	for _, r := range sc.runs {
		// Ontario: 10 digits, then an optional space or dash, then two letters.
		if len(r.s) == 10 && luhn(r.s) {
			k := r.end
			if k < len(t) && (t[k] == ' ' || t[k] == '-') {
				k++
			}
			// Capitals only: "ms" after a Unix time is not a version code.
			if k+2 <= len(t) && isUpper(t[k]) && isUpper(t[k+1]) && (k+2 == len(t) || !isLetter(t[k+2])) {
				return true
			}
		}
		// Quebec: 4 capitals then 8 digits.
		if len(r.s) == 8 {
			k := r.start
			if k > 0 && (t[k-1] == ' ' || t[k-1] == '-') {
				k--
			}
			if k >= 4 && isUpper(t[k-1]) && isUpper(t[k-2]) && isUpper(t[k-3]) && isUpper(t[k-4]) && (k == 4 || !isLetter(t[k-5])) {
				return true
			}
		}
		// BC: 10 digits starting 9 with the mod 11 check, grouped 4-3-3 in the
		// original text.
		if len(r.s) == 10 && r.s[0] == '9' && bcCheck(r.s) && reHCBC.MatchString(sc.folded) {
			return true
		}
	}
	// Weak shapes: need a context word within 100 characters.
	if !containsAny(sc.lowC, hcWords...) {
		return false
	}
	shaped := sc.shapedRuns()
	notShaped := func(r run) bool { return !shaped[r.s] }
	for _, n := range []int{8, 9, 10, 12} {
		if sc.runNearContext(reHCContext, 100, n, n, nil) || sc.runNearContext(reHCProvince, 100, n, n, notShaped) {
			return true
		}
	}
	if strings.ContainsAny(t, "0123456789") {
		for _, re := range []*regexp.Regexp{reHCContext, reHCProvince} {
			for _, loc := range re.FindAllStringIndex(t, -1) {
				if reHCNWT.MatchString(window(t, loc[0], loc[1], 100)) {
					return true
				}
			}
		}
	}
	return false
}

// shapedRuns holds the digit strings that are written as a date (4-2-2 with
// "-", "/" or ".") or a phone number (3-3-4).
// Their compact form is 8 or 10 digits, the same as a health-card number, but
// only a health-card word makes them one.
func (sc *scan) shapedRuns() map[string]bool {
	out := map[string]bool{}
	t := sc.folded
	for _, ch := range sc.chains {
		for i := 0; i+2 < len(ch); i++ {
			a, b, c := ch[i], ch[i+1], ch[i+2]
			g1, g2 := t[a.end:b.start], t[b.end:c.start]
			switch {
			case len(a.s) == 4 && len(b.s) == 2 && len(c.s) == 2 && isDateSep(g1) && g1 == g2:
				out[a.s+b.s+c.s] = true
			case len(a.s) == 3 && len(b.s) == 3 && len(c.s) == 4 && isPhoneGap(g1) && isPhoneGap(g2):
				out[a.s+b.s+c.s] = true
			}
		}
	}
	return out
}

func isDateSep(g string) bool { return g == "-" || g == "/" || g == "." }

// A bracketed area code "(204) 555 0123" is not chained at all (the bracket
// breaks the digit run), so it never reaches a 10-digit run.
func isPhoneGap(g string) bool { return g == " " || g == "-" || g == "." }

// bcCheck is the BC personal health number check: weights 2,4,8,5,10,9,7,3
// over digits 2 to 9, check digit = 11 - (sum mod 11), where a remainder of 0
// or 1 gives no valid number.
func bcCheck(d string) bool {
	if len(d) != 10 || d[0] != '9' {
		return false
	}
	w := [8]int{2, 4, 8, 5, 10, 9, 7, 3}
	sum := 0
	for i, wt := range w {
		sum += wt * int(d[i+1]-'0')
	}
	rem := sum % 11
	if rem < 2 {
		return false
	}
	return 11-rem == int(d[9]-'0')
}
