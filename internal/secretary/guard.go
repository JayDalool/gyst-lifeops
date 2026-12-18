package secretary

import (
	"math"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The sensitive-content guard (Issue #242, secretary-brain 8.1). It finds keys,
// codes and ID numbers in a piece of text so that the item holding them can be
// withheld whole. It is pure: no log, no write, no clock. What happens on a
// hit (hide the row, stop the turn) is in gate.go.
//
// A hit is a reason to withhold, never to redact: a masked number would still
// leave the words around it.

// maxGuardBytes is the most text the guard reads. More than this counts as a
// hit (fail closed), so a hostile giant text cannot be a way past the check.
const maxGuardBytes = 1 << 20

// Kinds. The first ten are the 8.1 detectors; passport and health_card are
// added by 19A S16 (decided, c7) and need a keyword near the number.
const (
	kindLicenceKey     = "licence_key"
	kindAPIToken       = "api_token"
	kindPrivateKey     = "private_key"
	kindPassword       = "password"
	kindOTP            = "otp"
	kindRecoveryCode   = "recovery_code"
	kindCardNumber     = "card_number"
	kindBank           = "bank"
	kindSIN            = "sin"
	kindDriversLicence = "drivers_licence"
	kindPassport       = "passport"
	kindHealthCard     = "health_card"
	kindUnreadable     = "unreadable"
)

// Guard reports whether text holds anything the guard withholds. Text over
// 1 MB, or that is not valid UTF-8, counts as a hit.
func Guard(text string) bool {
	return len(guardKinds(text, true)) > 0
}

// guardKinds names the kinds that hit. With first set it stops at the first.
func guardKinds(text string, first bool) []string {
	p, ok := prepare(text)
	if !ok {
		return []string{kindUnreadable}
	}
	var out []string
	for _, d := range detectors {
		if d.needsDigit && !p.hasDigit {
			continue
		}
		if d.fn(p) {
			out = append(out, d.kind)
			if first {
				break
			}
		}
	}
	return out
}

type detector struct {
	kind       string
	needsDigit bool
	fn         func(*prepared) bool
}

var detectors = []detector{
	{kindPrivateKey, false, privateKeyHit},
	{kindAPIToken, false, apiTokenHit},
	{kindLicenceKey, false, licenceKeyHit},
	{kindPassword, false, passwordHit},
	{kindRecoveryCode, false, recoveryCodeHit},
	{kindOTP, true, otpHit},
	{kindCardNumber, true, cardHit},
	{kindBank, true, bankHit},
	{kindSIN, true, sinHit},
	{kindDriversLicence, true, driversLicenceHit},
	{kindPassport, true, passportHit},
	{kindHealthCard, true, healthCardHit},
}

// prepared is the text after the fold. mapped keeps the line breaks (the
// recovery-code line rule needs them); flat is what Clean makes of it:
// hidden characters gone, every run of whitespace one space.
type prepared struct {
	mapped, flat string
	hasDigit     bool
	// flatASCII and flatLower come from flat itself, the exact string every
	// findKW regexp runs on (GYST-258); flatLower is set only when flatASCII.
	flatASCII    bool
	flatLower    string
	stripped     string
	strippedDone bool
}

// prepare folds text and reports false if it must count as a hit unread.
//
// The fold is small on purpose (DECIDED 2, no NFKC and no new dependency):
// full-width ASCII to ASCII, every Unicode decimal digit (Nd) to 0-9, curly
// apostrophes and the dash family to ASCII, then Clean (which removes
// zero-width and bidi characters and folds whitespace). It does not catch
// homoglyphs from other scripts, spaced-out or dotted digits, digits written
// in words, leetspeak, base64 or other encodings, or text split across items.
func prepare(text string) (*prepared, bool) {
	if len(text) > maxGuardBytes || !utf8.ValidString(text) {
		return nil, false
	}
	mapped := foldRunes(text)
	flat, _ := Clean(mapped, noCap)
	p := &prepared{mapped: mapped, flat: flat, hasDigit: strings.ContainsAny(flat, "0123456789")}
	p.flatASCII = isASCII(flat)
	if p.flatASCII {
		p.flatLower = strings.ToLower(flat) // ASCII only: same length, same offsets
	}
	return p, true
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func foldRunes(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 0xFF01 && r <= 0xFF5E: // full-width ASCII, digits and letters included
			r -= 0xFEE0
		case r == 0x3000:
			r = ' '
		case r == 0x2018 || r == 0x2019 || r == 0x02BC:
			r = '\''
		case (r >= 0x2010 && r <= 0x2015) || r == 0x2212 || r == 0xFE63:
			r = '-'
		case r > 0x7F && unicode.Is(unicode.Nd, r):
			r = '0' + ndValue(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// ndValue is the digit value of a decimal digit: Unicode lays them out in
// runs of ten that start at zero, so the offset from the start of the run,
// modulo ten, is the value.
func ndValue(r rune) rune {
	start := r
	for i := 0; i < 100 && unicode.Is(unicode.Nd, start-1); i++ {
		start--
	}
	return (r - start) % 10
}

// ---- keywords, tokens and nearness -----------------------------------------

type span struct{ s, e int }

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }

// kwSet is a keyword regexp with the lowercase ASCII anchors that gate it
// (GYST-258). The (?i) keyword regexps have no literal prefix, so Go scans
// every byte, which under -race pushed TestGuard256KBTiming past its limit.
// Every ASCII string the regexp can match contains at least one anchor, so
// on ASCII text with none of them the regexp cannot match and is skipped.
// A nil or empty anchor list always runs the regexp. A test walks each
// regexp with regexp/syntax to prove the lists cover it.
type kwSet struct {
	re      *regexp.Regexp
	anchors []string
}

// newKW compiles keyword alternatives (regexp fragments) with their anchors.
func newKW(alts string, anchors ...string) *kwSet {
	return &kwSet{re: regexp.MustCompile(`(?i)(?:` + alts + `)`), anchors: anchors}
}

// mayMatch is false only when the regexp provably cannot match p.flat. Text
// with any non-ASCII byte always runs it: (?i) also folds U+212A (Kelvin) to k
// and U+017F (long s) to s, which a lowercase ASCII search would miss.
func (k *kwSet) mayMatch(p *prepared) bool {
	if !p.flatASCII || len(k.anchors) == 0 {
		return true
	}
	for _, a := range k.anchors {
		if strings.Contains(p.flatLower, a) {
			return true
		}
	}
	return false
}

// findKW finds whole-word keyword matches: a match that starts or ends with a
// letter or digit must not touch another letter or digit, so PIN misses
// "spinning", SIN misses "business", OTP misses "hotpot" and PHIN misses
// "dolphin", while an accented letter next to it is a letter like any other.
func findKW(k *kwSet, p *prepared) []span {
	if !k.mayMatch(p) {
		return nil
	}
	text := p.flat
	var out []span
	for _, m := range k.re.FindAllStringIndex(text, -1) {
		s, e := m[0], m[1]
		if s == e {
			continue
		}
		first, _ := utf8.DecodeRuneInString(text[s:e])
		last, _ := utf8.DecodeLastRuneInString(text[s:e])
		if s > 0 && isWordRune(first) {
			if r, _ := utf8.DecodeLastRuneInString(text[:s]); isWordRune(r) {
				continue
			}
		}
		if e < len(text) && isWordRune(last) {
			if r, _ := utf8.DecodeRuneInString(text[e:]); isWordRune(r) {
				continue
			}
		}
		out = append(out, span{s, e})
	}
	return out
}

func spansOf(text string, re *regexp.Regexp, keep func(string) bool) []span {
	var out []span
	for _, m := range re.FindAllStringIndex(text, -1) {
		if keep == nil || keep(text[m[0]:m[1]]) {
			out = append(out, span{m[0], m[1]})
		}
	}
	return out
}

var digitRun = regexp.MustCompile(`[0-9]+`)

func digitRuns(text string, lo, hi int) []span {
	return spansOf(text, digitRun, func(s string) bool { return len(s) >= lo && len(s) <= hi })
}

func hasDigit(s string) bool { return strings.ContainsAny(s, "0123456789") }

func gapOK(text string, a, b, max int) bool {
	if b < a || b-a > 4*max {
		return false
	}
	return utf8.RuneCountInString(text[a:b]) <= max
}

// near reports whether some keyword has a token at most max characters after
// it (or, unless afterOnly, before it). Both lists are in text order, so one
// pass finds the nearest token on each side of every keyword.
func near(text string, kws, toks []span, max int, afterOnly bool) bool {
	j, p := 0, -1
	for _, k := range kws {
		for j < len(toks) && toks[j].s < k.e {
			j++
		}
		if j < len(toks) && gapOK(text, k.e, toks[j].s, max) {
			return true
		}
		if afterOnly {
			continue
		}
		for p+1 < len(toks) && toks[p+1].e <= k.s {
			p++
		}
		if p >= 0 && gapOK(text, toks[p].e, k.s, max) {
			return true
		}
	}
	return false
}

// ---- licence_key ------------------------------------------------------------

var (
	licenceGroups = regexp.MustCompile(`[A-Z0-9]{4,6}(?:-[A-Z0-9]{4,6}){3,5}`)
	licenceKW     = newKW(`licen[cs]e key|product key|serial number|activation code|registration key`, "licence key", "license key", "product key", "serial number", "activation code", "registration key")
	keyTokenRe    = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9-]*[A-Za-z0-9]`)
)

func isAlnumByte(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

func licenceKeyHit(p *prepared) bool {
	for _, m := range licenceGroups.FindAllStringIndex(p.flat, -1) {
		s, e := m[0], m[1]
		if s > 0 && isAlnumByte(p.flat[s-1]) || e < len(p.flat) && isAlnumByte(p.flat[e]) {
			continue
		}
		g := p.flat[s:e]
		if hasDigit(g) && strings.ContainsFunc(g, unicode.IsLetter) {
			return true
		}
	}
	kws := findKW(licenceKW, p)
	if len(kws) == 0 {
		return false
	}
	toks := spansOf(p.flat, keyTokenRe, func(s string) bool { return len(s) >= 8 && hasDigit(s) })
	return near(p.flat, kws, toks, 40, true)
}

// ---- api_token --------------------------------------------------------------

// tokenPrefixRe holds the 8.1 prefixes. Each is kept only with a vendor page
// that documents the format (cited in the PR body); the length after the prefix
// is a floor, so a short word that happens to start the same way is not a hit.
var tokenPrefixRe = regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(?:` + strings.Join([]string{
	`(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}`,
	`gh[pousr]_[A-Za-z0-9]{30,}`,
	`github_pat_[A-Za-z0-9_]{30,}`,
	`glpat-[A-Za-z0-9_-]{20,}`,
	`xox[bp]-[A-Za-z0-9-]{10,}`,
	`(?:AKIA|ASIA)[A-Z0-9]{16}`,
	`AIza[A-Za-z0-9_-]{35}`,
	`hf_[A-Za-z0-9]{30,}`,
	`npm_[A-Za-z0-9]{30,}`,
	`eyJ[A-Za-z0-9_-]{5,}\.eyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]+`,
}, "|") + `)`)

var (
	jsonEscapes = strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&")
	msgIDRe     = regexp.MustCompile(`<[^<>\s]*@[^<>\s]*>`)
	urlRe       = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s"'<>]*|\bwww\.[^\s"'<>]*`)
	emailRe     = regexp.MustCompile("[A-Za-z0-9._%+/=!#$&'*?^`{|}~-]+@[A-Za-z0-9.-]+")
	entropyRun  = regexp.MustCompile(`[A-Za-z0-9_+/=-]{32,}`)
)

// entropyMin and entropyLen are the 8.1 rule: a run of 32 or more characters
// from [A-Za-z0-9_+/=-], with a letter and a digit, at 4.0 bits a character or
// more, after URLs, email addresses and Message-IDs are taken out.
const (
	entropyMin = 4.0
	entropyLen = 32
)

func (p *prepared) withoutLinks() string {
	if !p.strippedDone {
		s := jsonEscapes.Replace(p.flat)
		s = msgIDRe.ReplaceAllString(s, " ")
		s = urlRe.ReplaceAllString(s, " ")
		p.stripped = emailRe.ReplaceAllString(s, " ")
		p.strippedDone = true
	}
	return p.stripped
}

func shannon(s string) float64 {
	if s == "" {
		return 0
	}
	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}
	n := float64(len(s))
	h := 0.0
	for _, c := range counts {
		if c > 0 {
			f := float64(c) / n
			h -= f * math.Log2(f)
		}
	}
	return h
}

func isHexish(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '-' && !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func apiTokenHit(p *prepared) bool {
	if tokenPrefixRe.MatchString(p.flat) {
		return true
	}
	// Hex runs (UUIDs, 32-hex row ids, SHA digests) are exempt: sixteen symbols
	// cap at 4.0 bits a character, so only a perfectly even one could reach the
	// bar, and ids and hashes are everywhere in GYST's own rows.
	for _, run := range entropyRun.FindAllString(p.withoutLinks(), -1) {
		if len(run) >= entropyLen && hasDigit(run) && strings.ContainsFunc(run, unicode.IsLetter) &&
			!isHexish(run) && shannon(run) >= entropyMin {
			return true
		}
	}
	return false
}

// ---- private_key --------------------------------------------------------------

var pemRe = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----`)

func privateKeyHit(p *prepared) bool { return pemRe.MatchString(p.flat) }

// ---- password ---------------------------------------------------------------

var (
	passwordKW = newKW(`password is|password:|pwd:|passcode is|passcode:|pin is|pin:|mot de passe ?:`, "password", "pwd:", "passcode", "pin is", "pin:", "mot de passe")
	valueAfter = regexp.MustCompile(`^ ?[^\s"]{4,}`)
)

func passwordHit(p *prepared) bool {
	for _, k := range findKW(passwordKW, p) {
		if valueAfter.MatchString(p.flat[k.e:]) {
			return true
		}
	}
	return false
}

// ---- otp --------------------------------------------------------------------

var otpKW = newKW(`verification code|security code|one[- ]time|otp|2fa|two[- ]factor|sign[- ]in code|log[- ]?in code|authentication code|code de v[ée]rification`, "code", "time", "otp", "2fa", "factor")

func otpHit(p *prepared) bool {
	kws := findKW(otpKW, p)
	if len(kws) == 0 {
		return false
	}
	return near(p.flat, kws, digitRuns(p.flat, 4, 10), 60, false)
}

// ---- recovery_code ------------------------------------------------------------

var (
	recoveryKW   = newKW(`recovery codes?|backup codes?|recovery keys?|recovery phrases?|seed phrases?`, "recovery code", "backup code", "recovery key", "recovery phrase", "seed phrase")
	recoveryLine = regexp.MustCompile(`^[A-Za-z0-9-]{8,12}$`)
	lineBreaks   = strings.NewReplacer(`\r\n`, "\n", `\n`, "\n", `\r`, "\n")
)

func recoveryCodeHit(p *prepared) bool {
	if len(findKW(recoveryKW, p)) > 0 {
		return true
	}
	// Five lines in a row that each hold one 8-12 character code. A JSON row
	// writes a line break as \n, so that spelling counts as one too.
	run := 0
	for _, line := range strings.Split(lineBreaks.Replace(p.mapped), "\n") {
		line, _ = Clean(line, noCap)
		if recoveryLine.MatchString(line) && hasDigit(line) {
			if run++; run >= 5 {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

// ---- card_number ------------------------------------------------------------

var digitGroupsRe = regexp.MustCompile(`[0-9]+(?:[ -][0-9]+)*`)

func luhnValid(d string) bool {
	sum, dbl := 0, false
	for i := len(d) - 1; i >= 0; i-- {
		n := int(d[i] - '0')
		if dbl {
			if n *= 2; n > 9 {
				n -= 9
			}
		}
		sum += n
		dbl = !dbl
	}
	return len(d) > 0 && sum%10 == 0
}

func cardPrefix(d string) bool {
	has := func(ps ...string) bool {
		for _, p := range ps {
			if strings.HasPrefix(d, p) {
				return true
			}
		}
		return false
	}
	if has("4", "51", "52", "53", "54", "55", "34", "37", "6011", "65", "35", "36", "38") {
		return true
	}
	if len(d) >= 4 {
		var n int
		for _, c := range d[:4] {
			n = n*10 + int(c-'0')
		}
		return n >= 2221 && n <= 2720
	}
	return false
}

func cardHit(p *prepared) bool {
	for _, m := range digitGroupsRe.FindAllString(p.flat, -1) {
		if len(m) < 13 {
			continue
		}
		groups := strings.FieldsFunc(m, func(r rune) bool { return r == ' ' || r == '-' })
		for i := range groups {
			d := ""
			for j := i; j < len(groups); j++ {
				d += groups[j]
				if len(d) > 19 {
					break
				}
				if len(d) >= 13 && cardPrefix(d) && luhnValid(d) {
					return true
				}
			}
		}
	}
	return false
}

// ---- bank -------------------------------------------------------------------

var (
	bankKW    = newKW(`bank|transit|institution|routing|iban|swift|direct deposit|void cheque|num[ée]ro de compte`, "bank", "transit", "institution", "routing", "iban", "swift", "deposit", "cheque", "compte")
	transitRe = regexp.MustCompile(`[0-9]{5}-[0-9]{3}`)
	ibanRe    = regexp.MustCompile(`[A-Z]{2}[0-9]{2}(?: ?[A-Z0-9]){11,30}`)
)

func isDigitByte(b byte) bool { return b >= '0' && b <= '9' }

// notInDigits reports that text[s:e] is not cut out of a longer run of digits.
func notInDigits(text string, s, e int) bool {
	return !(s > 0 && isDigitByte(text[s-1])) && !(e < len(text) && isDigitByte(text[e]))
}

func mod97(s string) int {
	if len(s) < 5 {
		return 0
	}
	r := 0
	for _, c := range s[4:] + s[:4] {
		switch {
		case c >= '0' && c <= '9':
			r = (r*10 + int(c-'0')) % 97
		case c >= 'A' && c <= 'Z':
			r = (r*100 + int(c-'A') + 10) % 97
		default:
			return 0
		}
	}
	return r
}

func ibanOK(flat string) bool {
	for _, m := range ibanRe.FindAllStringIndex(flat, -1) {
		if m[0] > 0 && isAlnumByte(flat[m[0]-1]) {
			continue
		}
		s := strings.ReplaceAll(flat[m[0]:m[1]], " ", "")
		for l := 15; l <= min(34, len(s)); l++ {
			if mod97(s[:l]) == 1 {
				return true
			}
		}
	}
	return false
}

func bankHit(p *prepared) bool {
	for _, m := range transitRe.FindAllStringIndex(p.flat, -1) {
		if notInDigits(p.flat, m[0], m[1]) {
			return true
		}
	}
	if ibanOK(p.flat) {
		return true
	}
	kws := findKW(bankKW, p)
	return len(kws) > 0 && near(p.flat, kws, digitRuns(p.flat, 7, 17), 80, false)
}

// ---- sin ----------------------------------------------------------------------

var (
	sinKW    = newKW(`sin|social insurance|nas|assurance sociale`, "sin", "social insurance", "nas", "assurance sociale")
	ssnKW    = newKW(`ssn|social security`, "ssn", "social security")
	sinSepRe = regexp.MustCompile(`[0-9]{3}[- ][0-9]{3}[- ][0-9]{3}`)
	ssnRe    = regexp.MustCompile(`[0-9]{3}-[0-9]{2}-[0-9]{4}`)
)

func sinHit(p *prepared) bool {
	for _, m := range sinSepRe.FindAllStringIndex(p.flat, -1) {
		if notInDigits(p.flat, m[0], m[1]) {
			d := strings.NewReplacer(" ", "", "-", "").Replace(p.flat[m[0]:m[1]])
			if luhnValid(d) {
				return true
			}
		}
	}
	if kws := findKW(sinKW, p); len(kws) > 0 {
		toks := spansOf(p.flat, digitRun, func(s string) bool { return len(s) == 9 && luhnValid(s) })
		if near(p.flat, kws, toks, 40, false) {
			return true
		}
	}
	if kws := findKW(ssnKW, p); len(kws) > 0 {
		var toks []span
		for _, m := range ssnRe.FindAllStringIndex(p.flat, -1) {
			if notInDigits(p.flat, m[0], m[1]) {
				toks = append(toks, span{m[0], m[1]})
			}
		}
		return near(p.flat, kws, toks, 40, false)
	}
	return false
}

// ---- drivers_licence ----------------------------------------------------------

var (
	driversKW  = newKW(`driver'?s? licen[cs]e|licen[cs]e number|dl#|permis de conduire`, "driver", "licence number", "license number", "dl#", "permis de conduire")
	idTokenRe  = regexp.MustCompile(`[A-Za-z0-9-]+`)
	digitTokRe = regexp.MustCompile(`[A-Za-z0-9-]*[0-9][A-Za-z0-9-]*`)
)

func driversLicenceHit(p *prepared) bool {
	kws := findKW(driversKW, p)
	if len(kws) == 0 {
		return false
	}
	toks := spansOf(p.flat, idTokenRe, func(s string) bool { return len(s) >= 5 && len(s) <= 20 && hasDigit(s) })
	return near(p.flat, kws, toks, 40, false)
}

// ---- passport and health card (c7) ------------------------------------------------

var (
	passportKW   = newKW(`passport`, "passport")
	healthCardKW = newKW(`health[- ]?card|phin`, "health", "phin")
)

// keywordNearDigitToken is the c7 rule: the keyword counts only with a token
// that holds a digit at most 40 characters away.
func keywordNearDigitToken(p *prepared, k *kwSet) bool {
	kws := findKW(k, p)
	return len(kws) > 0 && near(p.flat, kws, spansOf(p.flat, digitTokRe, nil), 40, false)
}

func passportHit(p *prepared) bool   { return keywordNearDigitToken(p, passportKW) }
func healthCardHit(p *prepared) bool { return keywordNearDigitToken(p, healthCardKW) }
