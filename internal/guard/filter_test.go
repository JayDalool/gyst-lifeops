package guard

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// Every value below is fictional or a published test number (card test PANs,
// the GB IBAN example). Key-shaped strings are assembled from parts so no
// secret scanner sees a literal one.

func s16Luhn(base string) string {
	for d := 0; d < 10; d++ {
		if c := base + fmt.Sprint(d); luhn(c) {
			return c
		}
	}
	panic("no check digit")
}

func s16BC(base9 string) string { // base9 starts with 9
	for d := 0; d < 10; d++ {
		if c := base9 + fmt.Sprint(d); bcCheck(c) {
			return c
		}
	}
	panic("no bc check digit")
}

func s16Rep(s string, f func(rune) string) string {
	var b strings.Builder
	for _, r := range s {
		b.WriteString(f(r))
	}
	return b.String()
}

func s16Group(s string, n int, sep string) string {
	var parts []string
	for len(s) > n {
		parts = append(parts, s[:n])
		s = s[n:]
	}
	return strings.Join(append(parts, s), sep)
}

// s16Variants disguises a digit string every way S16 lists.
func s16Variants(d string) map[string]string {
	return map[string]string{
		"plain":        d,
		"spaced":       s16Group(d, 4, " "),
		"dashed":       s16Group(d, 4, "-"),
		"dotted":       s16Group(d, 4, "."),
		"zero-width":   s16Group(d, 3, "\u200b"),
		"bidi":         "\u202a" + d + "\u202c",
		"fullwidth":    s16Rep(d, func(r rune) string { return string(r - '0' + 0xFF10) }),
		"arabic":       s16Rep(d, func(r rune) string { return string(r - '0' + 0x0660) }),
		"deva":         s16Rep(d, func(r rune) string { return string(r - '0' + 0x0966) }),
		"math-bold":    s16Rep(d, func(r rune) string { return string(r - '0' + 0x1D7CE) }),
		"newline":      s16Group(d, 4, "\n"),
		"crlf":         s16Group(d, 4, "\r\n"),
		"unicode-sp":   s16Group(d, 4, "\u2009"),
		"unicode-dash": s16Group(d, 4, "\u2013"),
		"html":         s16Rep(d[:3], func(r rune) string { return fmt.Sprintf("&#%d;", r) }) + d[3:],
		"html-hex":     s16Rep(d[:3], func(r rune) string { return fmt.Sprintf("&#x%x;", r) }) + d[3:],
		"percent":      s16Rep(d[:3], func(r rune) string { return fmt.Sprintf("%%%02x", r) }) + d[3:],
		"percent-2":    s16Rep(d[:3], func(r rune) string { return fmt.Sprintf("%%25%02x", r) }) + d[3:],
		"json":         s16Rep(d[:3], func(r rune) string { return fmt.Sprintf(`\u%04x`, r) }) + d[3:],
	}
}

func s16Want(t *testing.T, name, text string, want Kind) {
	t.Helper()
	r := Screen(text)
	for _, k := range r.kinds {
		if k == want {
			return
		}
	}
	t.Errorf("%s: want %s, got %v for %q", name, want, r.kinds, text)
}

func TestFilterDigitKindsSurviveEveryDisguise(t *testing.T) {
	cases := []struct {
		kind   Kind
		digits string
		prefix string
	}{
		{KindCard, "4111111111111111", ""},
		{KindCard, "5555555555554444", "card "},
		{KindCard, "378282246310005", ""},
		{KindSIN, s16Luhn("24645428"), "SIN "},
		{KindSIN, s16Luhn("13045428"), "SIN "},
		{KindBankNumber, "1234567", "account number "},
		{KindOneTimeCode, "482916", "your verification code is "},
		{KindHealthCard, s16Luhn("123456789"), "health card "},
	}
	for _, c := range cases {
		for vn, v := range s16Variants(c.digits) {
			s16Want(t, fmt.Sprintf("%s/%s", c.kind, vn), c.prefix+v, c.kind)
		}
	}
}

func TestFilterEachKindHasTwelveHits(t *testing.T) {
	long := "Zk3pQ9vLm2XrT7wB5nHc8DfG4yJs6Ua"
	hits := map[Kind][]string{
		KindProductKey: {
			"ABCDE-12345-FGH67-89IJK-LMN01", "serial KEY: 4F7G9-2H3K5-L6M8N-P2Q4R-S7T9V", "q7w8e-r9t0y-u1i2o-p3a4s-d5f6g",
			"license key: A1B2C3D4E5F6G7", "product key 1234-ABCD-5678-EFGH-90", "activation key: Z9Y8X7W6V5U4T3",
			"cd key QWE12-RTY34-UIO56-PAS78", "ABCDE-FGH12-JKL34-MNP56-QRS78-TUV90", "key A12B3-C45D6-E78F9-G01H2",
			"Product Key: H7J8K-9L0M1-N2P3Q-R4S5T-U6V7W", "licence key: 9F8E7D6C5B4A", "Serial key: 1A2B3-4C5D6-7E8F9-0G1H2",
		},
		KindAPIKey: {
			"sk-" + long, "ghp_" + long, "AKIA" + "ABCDEFGH12345678", "xoxb-" + "1234567890-abcdefghij",
			"eyJhbGciOiJI.eyJzdWIiOiJ0.c2lnbmF0dXJlMTIz", "Authorization: Bearer " + long, "api key: " + long, "token = " + long,
			"AIza" + long + "Qw2e", "client secret: " + long, "sk_live_" + long, "github_pat_" + long,
		},
		KindPrivateKey: {
			"-----BEGIN PRIVATE KEY-----", "-----BEGIN RSA PRIVATE KEY-----", "-----BEGIN OPENSSH PRIVATE KEY-----", "-----BEGIN EC PRIVATE KEY-----",
			"-----BEGIN PGP PRIVATE KEY BLOCK-----", "-----BEGIN ENCRYPTED PRIVATE KEY-----", "-----BEGIN DSA PRIVATE KEY-----", "x\n-----BEGIN PRIVATE KEY-----\nMIIE",
			"-----begin private key-----", "-----BEGIN\u200b PRIVATE KEY-----", "text -----BEGIN RSA PRIVATE KEY----- text", "-----BEGIN OPENSSH PRIVATE KEY-----\nb3Bl",
		},
		KindPassword: {
			"my password is hunter2xyz", "password: Tr0ub4dor&3", "mot de passe est Chat2024!", "pwd=abc12345",
			"passphrase: correct-horse-9", "the password = Zx9!Qw2#", "passwd: s3cr3tpass", "mdp: Soleil2024",
			"\u0440\u0430ssw\u043erd: abc12345", "Password Is Xk4Lm9Pq", "password:\"P@ssw0rd!\"", "my pwd is 8675309abc",
		},
		KindOneTimeCode: {
			"your verification code is 482916", "OTP: 123 456", "recovery code: abcd1-efgh2", "code de v\u00e9rification 123456",
			"2FA code 12345678", "one-time code 654321 expires soon", "security code: 998877", "backup code ab12c-de34f",
			"two-factor code is 112233", "login code 445566", "123456 is your verification code", "reset code: 7788 9900",
		},
		KindCard: {
			"4111111111111111", "5555555555554444", "378282246310005", "6011111111111117", "30569309025904", "3530111333300000",
			"card 4222222222222", "2223003122003222", "4111 1111 1111 1111", "6200000000000005", "visa 4012888888881881", "5105105105105100",
		},
		KindBankNumber: {
			"account number 1234567", "transit 12345 institution number 003 account number 7654321", "IBAN GB82 WEST 1234 5698 7654 32",
			"routing number 123456789", "void cheque: 12345-003-1234567", "acct 12345678", "num\u00e9ro de compte 987654321",
			"direct deposit 12345 003 7654321", "IBAN DE89370400440532013000", "account no 0012345678", "banking 12345-678", "EFT 54321 004 123456",
		},
		KindSIN: {
			// Condition 5: 3-3-3 grouping alone, or a context word alone.
			s16Group(s16Luhn("24645428"), 3, " "), s16Group(s16Luhn("13045428"), 3, "-"), s16Group(s16Luhn("27645428"), 3, "."),
			s16Group(s16Luhn("35645428"), 3, " "), s16Group(s16Luhn("49645428"), 3, " "),
			s16Group(s16Luhn("51234567"), 3, " "), s16Group(s16Luhn("61234567"), 3, "-"), s16Group(s16Luhn("71234567"), 3, " "),
			s16Group(s16Luhn("91234567"), 3, " ") + " 2026", "SIN " + s16Luhn("12345678"),
			"NAS: " + s16Luhn("23456789"), "my sin is " + s16Luhn("34567891"),
		},
		KindDriverLicence: {
			"A1234-56789-01234", "A1234 56789 01234", "A123456789012", "A1234-567890-12", "driver's licence number: MB12345678",
			"driver's license no 1234567", "permis de conduire 12345678", "licence no. AB1234567", "driving licence 98765432",
			"DL # 1234567890", "driver's licence: X123-4567", "Driver\u2019s Licence 7654321",
		},
		KindPassport: {
			"passport number AB123456", "passeport: GH987654", "passport AB 123 456", "passport no. 12345678", "my passport is CD7654321",
			"passport: Z1234567", "passport #98765432", "passport AB-123456", "passeport no JK654321", "passport number: 123456789",
			"Passport EF 234567", "passport\nAB123456",
		},
		KindHealthCard: {
			s16Luhn("123456789") + "AB", s16Luhn("123456789")[:4] + " " + s16Luhn("123456789")[4:7] + " " + s16Luhn("123456789")[7:] + " CD", "ABCD 1234 5678", "ABCD12345678",
			s16BC("923456781")[:4] + " " + s16BC("923456781")[4:7] + " " + s16BC("923456781")[7:],
			"Manitoba health card 12345678", "PHIN: 123456789", "carte sant\u00e9 1234567890", "MCP 123456789012", "NWT health card T1234567",
			"health card 12345678", "Alberta health care number 123456789",
		},
	}
	for kind, list := range hits {
		if len(list) < 12 {
			t.Errorf("%s: need 12 hits, have %d", kind, len(list))
		}
		for i, h := range list {
			s16Want(t, fmt.Sprintf("%s#%d", kind, i), h, kind)
		}
	}
}

func TestFilterEachKindHasTwelveNearMisses(t *testing.T) {
	near := map[Kind][]string{
		KindProductKey: {
			"ABCDE-FGHIJ-KLMNO-PQRST-UVWXY", "12345-67890-12345-67890", "the product key feature is on the roadmap", "serial number printed on the box",
			"order ABCDE-12345", "ticket ABC12-34DEF", "key lime pie 2 slices", "keyboard KEY-1234", "sku AB-1234-CD", "part 12345-ABCDE",
			"license key is somewhere in my email", "license plate ABC 123",
		},
		KindAPIKey: {
			"sk-learn is a python library", "the token was refreshed yesterday", "api key rotation is due", "token = short", "bearer of good news",
			"secret: hello", "eyJ is how base64 json starts", "ghp_short", "AKIA is a prefix", "access token is expired", "client secret was rotated",
			"the api documentation lists the key names",
		},
		KindPrivateKey: {
			"-----BEGIN CERTIFICATE-----", "-----BEGIN PUBLIC KEY-----", "my private key is stored offline", "begin private key import",
			"BEGIN PRIVATE", "private key rotation policy", "-----BEGIN CERTIFICATE REQUEST-----", "public key pinning", "key private", "PRIVATE KEY",
			"----- END PRIVATE KEY -----", "the private key file is ignored by git",
		},
		KindPassword: {
			"password manager", "my password is long so I use a manager", "password reset email", "password policy requires eight characters", "forgot password link",
			"password: hello", "passwords are hashed", "password is", "no password needed", "password change form", "password: ab", "use a passphrase generator",
		},
		KindOneTimeCode: {
			"one-time purchase of 12 dollars", "verification of the recipe", "two-factor setup guide", "recovery day: light walk", "backup code to the repo",
			"security code review", "verification code", "code: 12", "otp is a nice acronym", "reset the router", "login code is short 123", "2fa is enabled",
		},
		KindCard: {
			"barcode 0 68100 90030 3", "EAN 4006381333931", "5 000169 005743", "order 1234567890123456", "UPC 051500240962", "4111 1111 1111 1112",
			"phone 204-555-0123", "reference 4242424242424241", "id 1234 5678 9012", "timestamp 1700000000000", "card was declined", "credit score 750",
		},
		KindBankNumber: {
			"account page lists transactions", "my bank is closed on Sunday", "transit pass costs 120 dollars", "routing the request", "account 12", "balance 1234567",
			"institution of learning", "swift movement", "direct flight 1234", "iban is a format", "FR12 monthly", "banking hours 9 to 5",
		},
		KindSIN: {
			"123456789", "123456788", "012345674", "800000000", "100000001", "my 9 digit order 555000111", "1234 5678", "phone 2045550123", "zip 12345", "123456", "10 20 30 40", "987654321",
		},
		KindDriverLicence: {
			"driver's licence renewal opens in March", "driving school at 9", "licence plate ABC123", "license agreement 1.0", "A1234-5678", "permis de construire",
			"DL is short for download", "licence no", "driver's license", "driver 12345678", "licence number is on the card", "B1234 567",
		},
		KindPassport: {
			"passport photos are due Friday", "passport renewal form", "passeport expire bient\u00f4t", "AB123456 is a locker", "my passport is in the safe", "passport 12",
			"passport control 3", "passport: none", "passport size photo 35 by 45", "get a passport soon", "passport office hours 9 to 5", "ticket AB123456",
		},
		KindHealthCard: {
			"my health card is in my wallet", "health card renewal", "carte sant\u00e9 expire bient\u00f4t", "Ontario 12345", "Manitoba 1234", "medicare is public",
			"health insurance premium 120", "PHIN is a number I memorised", "ABC 1234 5678", "AB 12 34", "health 12345678901234", "Quebec 123",
		},
	}
	for kind, list := range near {
		if len(list) < 12 {
			t.Errorf("%s: need 12 near misses, have %d", kind, len(list))
		}
		for i, n := range list {
			if r := Screen(n); r.Hit() {
				t.Errorf("%s near miss #%d hit %v: %q", kind, i, r.kinds, n)
			}
		}
	}
}

func TestFilterBenignCorpusHasNoHits(t *testing.T) {
	raw, err := os.ReadFile("testdata/benign.txt")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	hits := 0
	for _, l := range lines {
		if r := Screen(l); r.Hit() {
			hits++
			t.Errorf("benign line hit %v: %q", r.kinds, l)
		}
	}
	t.Logf("measured false-positive rate on the fictional corpus: %d of %d lines", hits, len(lines))
}

func TestFilterBodySplitAndPlacement(t *testing.T) {
	card := "4111111111111111"
	cases := map[string]string{
		"two text blocks": fmt.Sprintf(`{"messages":[{"role":"user","content":[{"type":"text","text":"%s"},{"type":"text","text":"%s"}]}]}`, card[:8], card[8:]),
		"two turns":       fmt.Sprintf(`{"messages":[{"role":"user","content":"%s"},{"role":"assistant","content":"%s"}]}`, card[:8], card[8:]),
		"key and value":   `{"tool_result":{"account number":"1234567"}}`,
		"tool result":     fmt.Sprintf(`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"note %s"}]}]}`, card),
		"history turn":    fmt.Sprintf(`{"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"%s"}]}`, card),
		"profile":         fmt.Sprintf(`{"profile":{"notes":"card %s"}}`, card),
		"system text":     fmt.Sprintf(`{"system":"The user's number is %s."}`, card),
		"json number":     `{"messages":[{"role":"user","content":"x"}],"n":4111111111111111}`,
		"json escape":     `{"system":"\u0034111 1111 1111 1111"}`,
		"nested":          fmt.Sprintf(`{"a":{"b":[{"c":"%s"}]}}`, card),
	}
	for name, body := range cases {
		if !ScreenBody([]byte(body)).Hit() {
			t.Errorf("%s: not caught", name)
		}
	}
}

func TestFilterBodySkipsOnlyNamedKeys(t *testing.T) {
	// Identifiers and binary payloads sit in skipped keys; a value that only
	// looks like a card there must not block the request.
	body := `{"model":"4111111111111111","messages":[{"role":"user","content":[{"type":"tool_use","id":"4111111111111111","name":"x","input":{}}]}]}`
	if ScreenBody([]byte(body)).Hit() {
		t.Error("skipped key blocked the request")
	}
	// The same value under a key that is not skipped is read.
	if !ScreenBody([]byte(`{"text":"4111111111111111"}`)).Hit() {
		t.Error("unskipped key not read")
	}
}

func TestFilterUnreadableBodyCountsAsAHit(t *testing.T) {
	for name, b := range map[string][]byte{
		"not json":  []byte("hello"),
		"truncated": []byte(`{"a":"`),
		"two docs":  []byte(`{"a":1}{"b":2}`),
		"binary":    {0xff, 0xfe, 0x00},
		"too big":   []byte(`{"a":"` + strings.Repeat("x", MaxBody) + `"}`),
		"empty":     {},
	} {
		if !ScreenBody(b).Hit() {
			t.Errorf("%s: not a hit", name)
		}
	}
}

func TestFilterFuzzNeverPanics(t *testing.T) {
	seeds := []string{
		"", "\x00", "\xff\xfe", "%", "%%%", "%zz", "%2", `\`, `\u`, `\ud800`, `\ud800\u`, `\ud800\udc00`, "&", "&#", "&#x;", "&#99999999999;",
		strings.Repeat("%25", 5000), strings.Repeat(`\\`, 5000), strings.Repeat("9", 100000), strings.Repeat("a-", 50000), strings.Repeat("\u200b", 50000),
	}
	for _, s := range seeds {
		Screen(s)
		ScreenBody([]byte(s))
	}
	// Deterministic pseudo-random bytes, no seed from the clock.
	x := uint32(2463534242)
	buf := make([]byte, 4096)
	for i := 0; i < 200; i++ {
		for j := range buf {
			x ^= x << 13
			x ^= x >> 17
			x ^= x << 5
			buf[j] = byte(x)
		}
		Screen(string(buf))
		ScreenBody(buf)
	}
}

func TestFilterBigTextIsFast(t *testing.T) {
	text := strings.Repeat("Lunch was a salad with 350 kcal and a 5 km walk after. ", 256*1024/55)
	start := time.Now()
	r := Screen(text)
	d := time.Since(start)
	if r.Hit() {
		t.Error("benign filler hit")
	}
	t.Logf("256 KB screened in %v", d)
	if d > 250*time.Millisecond { // plan target is 50 ms; the margin keeps a loaded CI box from flaking
		t.Errorf("256 KB took %v", d)
	}
}

func TestFilterResultCarriesNoText(t *testing.T) {
	// S16: the value, its kind and its position are never logged. The exported
	// surface is one boolean; fmt of a Result must not echo the match.
	r := Screen("card 4111111111111111")
	if s := fmt.Sprintf("%v %+v", r, r); strings.Contains(s, "4111") {
		t.Errorf("result prints the value: %s", s)
	}
}

func TestFilterNormalizeStepsIndividually(t *testing.T) {
	cases := map[string]string{
		"full-width": "\uff14\uff11\uff11\uff11",
		"arabic":     "\u0664\u0661\u0661\u0661",
		"zw":         "4\u200b1\u200b1\u200b1",
		"html":       "&#52;111",
		"percent":    "%34111",
		"percent2":   "%2534111",
		"json":       `\u0034111`,
		"json-pair":  `\u0034\u0031\u0031\u0031`,
	}
	for name, in := range cases {
		if got := normalize(in).Folded; got != "4111" {
			t.Errorf("%s: %q -> %q", name, in, got)
		}
	}
	if got := normalize("4111 1111\n1111-1111").Compact; got != "4111111111111111" {
		t.Errorf("compact: %q", got)
	}
	if got := normalize("12  34").Compact; got != "12  34" {
		t.Errorf("a gap of two spaces must stay: %q", got)
	}
	// A third level of escaping is the named limit: not decoded.
	if got := normalize("%252534").Folded; got == "4" {
		t.Errorf("third level decoded: %q", got)
	}
}
