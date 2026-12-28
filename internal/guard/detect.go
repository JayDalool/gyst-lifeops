package guard

import (
	"math"
	"regexp"
	"strings"
)

// Kind is one of S16's eleven kinds. It exists so tests can prove each
// detector fires; callers outside this package only see Result.Hit, because
// S16 forbids logging the kind or a position.
type Kind string

const (
	KindProductKey    Kind = "product-key"
	KindAPIKey        Kind = "api-key"
	KindPrivateKey    Kind = "private-key"
	KindPassword      Kind = "password"
	KindOneTimeCode   Kind = "one-time-code"
	KindCard          Kind = "card"
	KindBankNumber    Kind = "bank-number"
	KindSIN           Kind = "sin"
	KindDriverLicence Kind = "driver-licence"
	KindPassport      Kind = "passport"
	KindHealthCard    Kind = "health-card"
)

// run is one maximal digit run of the compact text.
type run struct {
	s          string
	start, end int
}

// scan is one normalized text plus what every detector shares, computed once.
// Each detector is gated on a cheap strings.Contains of its own words before
// any regexp runs: a 256 KB question must screen in tens of milliseconds, and
// most text holds none of the words.
type scan struct {
	folded, compact string
	lowF, lowC      string
	runs            []run
}

func newScan(f forms) *scan {
	sc := &scan{folded: f.Folded, compact: f.Compact, lowF: strings.ToLower(f.Folded), lowC: strings.ToLower(f.Compact)}
	t := f.Compact
	for i := 0; i < len(t); {
		if !isDigit(t[i]) {
			i++
			continue
		}
		j := i
		for j < len(t) && isDigit(t[j]) {
			j++
		}
		sc.runs = append(sc.runs, run{t[i:j], i, j})
		i = j
	}
	return sc
}

// detect returns the kinds found in the normalized text, each once.
func detect(f forms) []Kind {
	sc := newScan(f)
	var out []Kind
	add := func(k Kind, hit bool) {
		if hit {
			out = append(out, k)
		}
	}
	add(KindProductKey, sc.hasProductKey())
	add(KindAPIKey, sc.hasAPIKey())
	add(KindPrivateKey, strings.Contains(sc.lowF, "private key") && rePrivateKey.MatchString(sc.folded))
	add(KindPassword, sc.hasPassword())
	add(KindOneTimeCode, sc.hasOneTimeCode())
	add(KindCard, sc.hasCard())
	add(KindBankNumber, sc.hasBankNumber())
	add(KindSIN, sc.hasSIN())
	add(KindDriverLicence, sc.hasDriverLicence())
	add(KindPassport, sc.hasPassport())
	add(KindHealthCard, sc.hasHealthCard())
	return out
}

func containsAny(s string, words ...string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

var (
	rePrivateKey = regexp.MustCompile(`(?i)-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----`)

	// Vendor prefixes. Lengths are the floor of each vendor's format, so a
	// short prefix in prose ("sk-learn") is not a hit.
	reVendorKey = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{20,}|(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,}|xox[abprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|ASIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{35}|(?:sk|pk|rk)_(?:live|test)_[A-Za-z0-9]{16,}|SG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,}|glpat-[A-Za-z0-9_-]{20,})`)
	reJWT       = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)
	reBearer    = regexp.MustCompile(`(?i)\bbearer\s+([A-Za-z0-9._~+/=-]{20,})`)
	reAWSSecret = regexp.MustCompile(`(?i)aws_?secret_?(?:access_?)?key["']?\s*[:=]\s*["']?[A-Za-z0-9/+=]{40}`)
	// "key or token or secret" followed by a value: only a high-entropy value
	// is a hit, so "the token is expired" is not.
	reKeyAssign = regexp.MustCompile(`(?i)\b(?:api[_ -]?key|access[_ -]?token|auth[_ -]?token|refresh[_ -]?token|secret[_ -]?key|client[_ -]?secret|token|secret)["']?\s*(?:is|=|:|est)\s*["']?([A-Za-z0-9_\-+/=.]{16,})`)

	reProductAssign = regexp.MustCompile(`(?i)\b(?:licen[cs]e|product|serial|activation|cd)[ -]?key\W{0,6}([A-Z0-9][A-Z0-9-]{11,})`)

	rePassword = regexp.MustCompile(`(?i)\b(?:password|passwd|passphrase|pwd|mot de passe|mdp)\s*(?:is|est|=|:)\s*["']?([^\s"']{6,})`)

	reOTPContext = regexp.MustCompile(`(?i)(?:one[- ]time|\botp\b|\b2fa\b|two[- ]factor|verification code|security code|authenticat\w* code|login code|sign[- ]in code|recovery code|backup code|reset code|code de v[ée]rification|code de s[ée]curit[ée]|code unique)`)
	reOTPValue   = regexp.MustCompile(`\b\d{6,8}\b`)
	reRecovery   = regexp.MustCompile(`(?i)\b[a-z0-9]{4,6}-[a-z0-9]{4,6}\b`)

	reBankContext = regexp.MustCompile(`(?i)(?:account (?:number|no\b|num\b|#)|\bacct\b|transit|institution (?:number|no)|routing|void(?:ed)? ch(?:e)?que|direct deposit|banking|\bcompte\b|num[ée]ro de compte|\biban\b|\bswift\b|\bbic\b|\beft\b)`)
	reCardContext = regexp.MustCompile(`(?i)(?:\bcard\b|visa|master ?card|amex|american express|discover|\bcredit\b|\bdebit\b|carte|\bcvv\b|\bexp(?:iry|iration)?\b|\bpan\b)`)

	reDLContext = regexp.MustCompile(`(?i)(?:driver'?s?[ -]?licen[cs]e|driving licen[cs]e|permis de conduire|\bDL ?(?:no|number|#)|licen[cs]e (?:no|number|#))`)
	reDLToken   = regexp.MustCompile(`(?i)\b[A-Z0-9][A-Z0-9-]{5,19}\b`)

	rePassportContext = regexp.MustCompile(`(?i)passport|passeport`)
	rePassportShape   = regexp.MustCompile(`(?i)\b(?:[A-Z]{1,2}[ -]?\d{6,8}|\d{8,9})\b`)
)

func (sc *scan) hasProductKey() bool {
	// Windows-style groups: 4 to 6 groups of 5 letters or digits, with both a
	// letter and a digit somewhere.
	for _, tok := range strings.FieldsFunc(sc.folded, func(r rune) bool {
		return !(r == '-' || (r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z'))
	}) {
		if len(tok) < 23 || len(tok) > 35 {
			continue
		}
		g := strings.Split(tok, "-")
		if len(g) < 4 || len(g) > 6 {
			continue
		}
		ok := true
		for _, p := range g {
			if len(p) != 5 {
				ok = false
				break
			}
		}
		if ok && hasDigit(tok) && hasLetter(tok) {
			return true
		}
	}
	if strings.Contains(sc.lowF, "key") {
		for _, m := range reProductAssign.FindAllStringSubmatch(sc.folded, -1) {
			if hasDigit(m[1]) {
				return true
			}
		}
	}
	return false
}

func (sc *scan) hasAPIKey() bool {
	t := sc.folded
	if containsAny(t, "sk-", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "xox", "AKIA", "ASIA", "AIza", "sk_", "pk_", "rk_", "SG.", "glpat-") && reVendorKey.MatchString(t) {
		return true
	}
	if strings.Contains(t, "eyJ") && reJWT.MatchString(t) {
		return true
	}
	if strings.Contains(sc.lowF, "aws") && reAWSSecret.MatchString(t) {
		return true
	}
	if strings.Contains(sc.lowF, "bearer") {
		for _, m := range reBearer.FindAllStringSubmatch(t, -1) {
			if entropy(m[1]) >= 3.0 {
				return true
			}
		}
	}
	if containsAny(sc.lowF, "key", "token", "secret") {
		for _, m := range reKeyAssign.FindAllStringSubmatch(t, -1) {
			if hasDigit(m[1]) && entropy(m[1]) >= 3.5 {
				return true
			}
		}
	}
	return false
}

func (sc *scan) hasPassword() bool {
	if !containsAny(sc.lowF, "passw", "pwd", "passphrase", "mot de passe", "mdp") {
		return false
	}
	for _, m := range rePassword.FindAllStringSubmatch(sc.folded, -1) {
		v := m[1]
		if hasDigit(v) || hasSymbol(v) || entropy(v) >= 3.0 {
			return true
		}
	}
	return false
}

func (sc *scan) hasOneTimeCode() bool {
	if !containsAny(sc.lowC, "code", "otp", "2fa", "factor", "one-time", "one time", "one.time", "one_time") {
		return false
	}
	t := sc.compact
	for _, loc := range reOTPContext.FindAllStringIndex(t, -1) {
		w := window(t, loc[0], loc[1], 60)
		if reOTPValue.MatchString(w) {
			return true
		}
		for _, m := range reRecovery.FindAllString(w, -1) {
			if hasDigit(m) {
				return true
			}
		}
	}
	return false
}

// window is the text from n bytes before start to n bytes after end.
func window(t string, start, end, n int) string {
	lo, hi := start-n, end+n
	if lo < 0 {
		lo = 0
	}
	if hi > len(t) {
		hi = len(t)
	}
	return t[lo:hi]
}

// runNearContext reports whether a digit run whose length is in [lo, hi] (and
// that passes ok, when given) lies within n bytes of a context match. The
// context regexp only runs when some run has that length.
func (sc *scan) runNearContext(ctx *regexp.Regexp, n, lo, hi int, ok func(r run) bool) bool {
	var cand []run
	for _, r := range sc.runs {
		if len(r.s) >= lo && len(r.s) <= hi && (ok == nil || ok(r)) {
			cand = append(cand, r)
		}
	}
	if len(cand) == 0 {
		return false
	}
	locs := ctx.FindAllStringIndex(sc.compact, -1)
	for _, r := range cand {
		for _, c := range locs {
			if r.start <= c[1]+n && r.end >= c[0]-n {
				return true
			}
		}
	}
	return false
}

// Card issuer rules: prefix and the lengths that issuer uses. A 13-digit
// number starting with 4 is also an EAN-13 food barcode, so it needs a card
// word nearby.
func cardIssuer(n string) (lengths []int, ok bool) {
	p := func(s ...string) bool {
		for _, x := range s {
			if strings.HasPrefix(n, x) {
				return true
			}
		}
		return false
	}
	switch {
	case p("4"):
		return []int{13, 16, 19}, true
	case p("51", "52", "53", "54", "55"):
		return []int{16}, true
	case len(n) >= 4 && n[:4] >= "2221" && n[:4] <= "2720":
		return []int{16}, true
	case p("34", "37"):
		return []int{15}, true
	case p("6011", "65", "644", "645", "646", "647", "648", "649"):
		return []int{16, 17, 18, 19}, true
	case p("300", "301", "302", "303", "304", "305", "36", "38"):
		return []int{14, 15, 16, 17, 18, 19}, true
	case len(n) >= 4 && n[:4] >= "3528" && n[:4] <= "3589":
		return []int{16, 17, 18, 19}, true
	case p("62"):
		return []int{16, 17, 18, 19}, true
	}
	return nil, false
}

func (sc *scan) hasCard() bool {
	for _, r := range sc.runs {
		if len(r.s) < 12 || len(r.s) > 19 || !luhn(r.s) {
			continue
		}
		lens, ok := cardIssuer(r.s)
		if !ok {
			continue
		}
		for _, l := range lens {
			if l != len(r.s) {
				continue
			}
			if l == 13 && !reCardContext.MatchString(window(sc.compact, r.start, r.end, 60)) {
				break
			}
			return true
		}
	}
	return false
}

func (sc *scan) hasBankNumber() bool {
	if containsAny(sc.lowC, "account", "acct", "transit", "institution", "routing", "cheque", "check", "deposit", "banking", "compte", "iban", "swift", "bic", "eft") &&
		sc.runNearContext(reBankContext, 60, 5, 17, nil) {
		return true
	}
	return hasIBAN(sc.folded)
}

// hasIBAN finds a country code and two check digits (two capitals then two
// digits), gathers the letters and digits after them across single spaces,
// and tries every length from 34 down to 15 against the mod-97 check, so a
// country code followed by digits in prose ("FR12 monthly") is not a hit and
// a trailing word does not hide a real one.
func hasIBAN(t string) bool {
	for i := 0; i+4 <= len(t); i++ {
		if !(t[i] >= 'A' && t[i] <= 'Z' && t[i+1] >= 'A' && t[i+1] <= 'Z' && isDigit(t[i+2]) && isDigit(t[i+3])) {
			continue
		}
		if i > 0 && isAlnum(t[i-1]) {
			continue
		}
		var b []byte
		for j := i; j < len(t) && len(b) < 34+8; j++ {
			c := t[j]
			if c == ' ' {
				continue
			}
			if !(isDigit(c) || (c >= 'A' && c <= 'Z')) {
				break
			}
			b = append(b, c)
		}
		for l := min(len(b), 34); l >= 15; l-- {
			if ibanValid(b[:l]) {
				return true
			}
		}
	}
	return false
}

func isAlnum(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func ibanValid(s []byte) bool {
	r := append(append([]byte{}, s[4:]...), s[:4]...)
	rem := 0
	for _, c := range r {
		if isDigit(c) {
			rem = (rem*10 + int(c-'0')) % 97
		} else {
			rem = (rem*100 + int(c-'A') + 10) % 97
		}
	}
	return rem == 1
}

// A bare 9-digit run that passes Luhn is a hit with no context word: the plan
// takes the stricter side of S16, and the false-positive rate is measured in
// the tests. A leading 0 or 8 is not issued as a SIN.
func (sc *scan) hasSIN() bool {
	for _, r := range sc.runs {
		if len(r.s) == 9 && r.s[0] != '0' && r.s[0] != '8' && luhn(r.s) {
			return true
		}
	}
	return false
}

func (sc *scan) hasDriverLicence() bool {
	// Ontario is a capital and 14 digits, Quebec a capital and 12: strong
	// enough to hit alone. In the compact text their separators are gone.
	for _, r := range sc.runs {
		if (len(r.s) == 14 || len(r.s) == 12) && r.start > 0 {
			c := sc.compact[r.start-1]
			if c >= 'A' && c <= 'Z' && (r.start == 1 || !isAlnum(sc.compact[r.start-2])) {
				return true
			}
		}
	}
	if !containsAny(sc.lowC, "licen", "permis", "dl ") && !strings.Contains(sc.lowC, "dl#") {
		return false
	}
	t := sc.compact
	for _, loc := range reDLContext.FindAllStringIndex(t, -1) {
		for _, m := range reDLToken.FindAllString(window(t, loc[0], loc[1], 40), -1) {
			if countDigits(m) >= 6 {
				return true
			}
		}
	}
	return false
}

func (sc *scan) hasPassport() bool {
	if !containsAny(sc.lowC, "passport", "passeport") {
		return false
	}
	t := sc.compact
	for _, loc := range rePassportContext.FindAllStringIndex(t, -1) {
		for _, m := range rePassportShape.FindAllString(window(t, loc[0], loc[1], 40), -1) {
			if countDigits(m) >= 6 {
				return true
			}
		}
	}
	return false
}

func luhn(s string) bool {
	sum, alt := 0, false
	for i := len(s) - 1; i >= 0; i-- {
		d := int(s[i] - '0')
		if alt {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		alt = !alt
	}
	return len(s) > 0 && sum%10 == 0
}

func entropy(s string) float64 {
	if s == "" {
		return 0
	}
	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}
	var h float64
	for _, c := range counts {
		if c == 0 {
			continue
		}
		p := float64(c) / float64(len(s))
		h -= p * math.Log2(p)
	}
	return h
}

func hasDigit(s string) bool { return countDigits(s) > 0 }
func countDigits(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if isDigit(s[i]) {
			n++
		}
	}
	return n
}
func hasLetter(s string) bool {
	for i := 0; i < len(s); i++ {
		if (s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') {
			return true
		}
	}
	return false
}
func hasSymbol(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isAlnum(s[i]) {
			return true
		}
	}
	return false
}
