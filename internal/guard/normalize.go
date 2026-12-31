package guard

import (
	"html"
	"strings"
	"unicode"
	"unicode/utf8"
)

// GYST-204 P3 (S16): the sensitive-value filter. Every detector reads the text
// after normalize, so a value that is spaced, dashed, full-width, written in
// another digit script, hidden behind zero-width characters or escaped as
// HTML, percent or JSON text is still seen. The tech review adopted
// golang.org/x/text/unicode/norm (NFKC) for this, but it is a module that is
// not in go.mod, and this change is not allowed to touch go.mod or go.sum
// (GYST-204 P3 review cycle 1); adding it needs its own recorded decision. So
// NFKC is NOT applied, and what stands in for it is named here as a limit:
// full-width ASCII (U+FF01..U+FF5E, so U+FF11..U+FF19 are the digits 1 to 9),
// every decimal-digit script, Cf removal, the dash and space classes, and the
// small confusable table below. Not done: composition (a decomposed accent,
// "ve" plus U+0301, does not match the French context word with "e-acute") and
// other compatibility forms (ligatures, circled or superscript digits).

// forms is the text a detector sees. Folded keeps every character (so key
// prefixes, PEM headers and context words match); Compact is Folded with a
// single separator or line break between two digits removed, so "4111 1111
// 1111 1111" and "4111-1111\n1111-1111" become one digit run.
type forms struct {
	Folded  string
	Compact string
}

// maxDecodeLevels: escapes are undone this many times. "%2534" decoded once is
// "%34"; the second level reaches "4". A third level is a stated bypass limit
// (S16: a value hidden deeper than the decoder reaches may get through).
const maxDecodeLevels = 2

func normalize(s string) forms {
	for i := 0; i < maxDecodeLevels; i++ {
		next := unescapeJSON(percentDecode(html.UnescapeString(s)))
		if next == s {
			break
		}
		s = next
	}
	folded := fold(s)
	return forms{Folded: folded, Compact: compact(folded)}
}

// fold maps one rune at a time: Cf (zero-width, bidi, soft hyphen) is dropped,
// full-width ASCII and every Nd digit become ASCII, dashes and spaces become
// '-' and ' ', and the confusable table maps look-alike letters.
func fold(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r < 0x80:
			b.WriteRune(r)
		case unicode.Is(unicode.Cf, r):
			// dropped
		case r >= 0xFF01 && r <= 0xFF5E:
			b.WriteRune(r - 0xFEE0)
		case unicode.Is(unicode.Nd, r):
			b.WriteByte(byte('0' + digitValue(r)))
		case unicode.Is(unicode.Pd, r) || r == 0x2212 || r == 0xFE63:
			b.WriteByte('-')
		case r == 0x2018 || r == 0x2019 || r == 0x2BC:
			b.WriteByte('\'')
		case r == 0x2024 || r == 0xB7 || r == 0x2027:
			b.WriteByte('.')
		case unicode.Is(unicode.Zs, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r):
			b.WriteByte(' ')
		default:
			if m, ok := confusable[r]; ok {
				b.WriteRune(m)
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// digitValue is the 0-9 value of a non-ASCII Nd rune. Nd ranges are runs of
// ten (merged runs of fifty for the mathematical digits), so the offset from
// the range start modulo ten is the value.
func digitValue(r rune) int {
	for _, rg := range unicode.Nd.R16 {
		if rune(rg.Lo) <= r && r <= rune(rg.Hi) {
			return int(r-rune(rg.Lo)) % 10
		}
	}
	for _, rg := range unicode.Nd.R32 {
		if rune(rg.Lo) <= r && r <= rune(rg.Hi) {
			return int(r-rune(rg.Lo)) % 10
		}
	}
	return 0
}

// confusable is the limited look-alike table (Cyrillic and Greek letters that
// pass for Latin). It exists so a key prefix or a context word such as
// "password" typed with one foreign letter is still read. It is not a full
// confusables map and is named as a limit.
var confusable = map[rune]rune{
	'а': 'a', 'е': 'e', 'о': 'o', 'р': 'p', 'с': 'c', 'х': 'x', 'у': 'y', 'і': 'i', 'ѕ': 's', 'ј': 'j', 'ԁ': 'd', 'ӏ': 'l',
	'А': 'A', 'В': 'B', 'Е': 'E', 'К': 'K', 'М': 'M', 'Н': 'H', 'О': 'O', 'Р': 'P', 'С': 'C', 'Т': 'T', 'Х': 'X', 'І': 'I', 'Ѕ': 'S', 'Ј': 'J',
	'α': 'a', 'ο': 'o', 'ν': 'v', 'ρ': 'p', 'ι': 'i', 'κ': 'k', 'τ': 't', 'υ': 'u',
	'Α': 'A', 'Β': 'B', 'Ε': 'E', 'Ζ': 'Z', 'Η': 'H', 'Ι': 'I', 'Κ': 'K', 'Μ': 'M', 'Ν': 'N', 'Ο': 'O', 'Ρ': 'P', 'Τ': 'T', 'Υ': 'Y', 'Χ': 'X',
}

func isSep(c byte) bool {
	return c == ' ' || c == '-' || c == '.' || c == '_' || c == '/' || c == '\t' || c == '\n' || c == '\r'
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// compact removes a run of one or two separator bytes (two so "\r\n" counts as
// one line break) that sits between two digits. Longer gaps stay, so two
// numbers on separate lines of prose are not glued into one.
func compact(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if isDigit(c) {
			b.WriteByte(c)
			i++
			continue
		}
		if isSep(c) && b.Len() > 0 && isDigit(s[i-1]) {
			j := i + 1
			if j < len(s) && isSep(s[j]) && c != s[j] {
				j++
			}
			if j < len(s) && isDigit(s[j]) {
				i = j
				continue
			}
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

func isHex(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func hexVal(c byte) byte {
	switch {
	case isDigit(c):
		return c - '0'
	case c >= 'a':
		return c - 'a' + 10
	}
	return c - 'A' + 10
}

// percentDecode undoes %XX sequences only; a lone "%" in prose ("100%") stays.
func percentDecode(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			out = append(out, hexVal(s[i+1])<<4|hexVal(s[i+2]))
			i += 2
			continue
		}
		out = append(out, s[i])
	}
	return strings.ToValidUTF8(string(out), "\uFFFD")
}

// unescapeJSON undoes \uXXXX (with surrogate pairs) and the one-letter JSON
// escapes. A backslash before anything else stays.
func unescapeJSON(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' || i+1 >= len(s) {
			b.WriteByte(c)
			continue
		}
		switch n := s[i+1]; n {
		case 'n', 'r', 't', 'b', 'f':
			b.WriteByte(' ')
			i++
		case '/', '"', '\\':
			b.WriteByte(n)
			i++
		case 'u':
			r, ok := hex4(s, i+2)
			if !ok {
				b.WriteByte(c)
				continue
			}
			i += 5
			if r >= 0xD800 && r < 0xDC00 && i+6 < len(s) && s[i+1] == '\\' && s[i+2] == 'u' {
				if lo, ok := hex4(s, i+3); ok && lo >= 0xDC00 && lo < 0xE000 {
					r = 0x10000 + (r-0xD800)<<10 + (lo - 0xDC00)
					i += 6
				}
			}
			if !utf8.ValidRune(r) {
				r = utf8.RuneError
			}
			b.WriteRune(r)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func hex4(s string, at int) (rune, bool) {
	if at+4 > len(s) {
		return 0, false
	}
	var r rune
	for _, c := range []byte(s[at : at+4]) {
		if !isHex(c) {
			return 0, false
		}
		r = r<<4 | rune(hexVal(c))
	}
	return r, true
}
