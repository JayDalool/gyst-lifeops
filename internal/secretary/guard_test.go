package secretary_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/secretary"
)

func hasKind(text, kind string) bool { return slices.Contains(secretary.GuardKinds(text), kind) }

// c1: each kind has at least 3 hitting and 3 near-miss fictional fixtures.
func TestGuardKinds(t *testing.T) {
	fx := fixtures()
	if len(fx) != 12 {
		t.Fatalf("want 12 kinds, have %d", len(fx))
	}
	for _, kind := range kindOrder {
		f := fx[kind]
		if len(f.Hits) < 3 || len(f.Near) < 3 {
			t.Errorf("%s: %d hits and %d near-misses, want 3 and 3 at least", kind, len(f.Hits), len(f.Near))
		}
		for _, h := range f.Hits {
			if !hasKind(h, kind) || !secretary.Guard(h) {
				t.Errorf("%s: %q should hit (kinds %v)", kind, h, secretary.GuardKinds(h))
			}
		}
		for _, n := range f.Near {
			if hasKind(n, kind) {
				t.Errorf("%s: near-miss %q hit", kind, n)
			}
		}
	}
}

// c1 (point 1): the entropy rule hits a long random run and leaves ids, hashes,
// links and addresses alone.
func TestGuardAPITokenEntropy(t *testing.T) {
	for i, seed := range []int64{101, 202, 303} {
		run := mixedRun(seed, 40)
		if e := secretary.Entropy(run); e < 4.0 {
			t.Fatalf("fixture %d has %.2f bits, the test needs 4.0 or more", i, e)
		}
		if !hasKind("note: "+run, "api_token") {
			t.Errorf("40-char run %d did not hit", i)
		}
	}
	var near []string
	for i := int64(0); i < 50; i++ {
		near = append(near, uuidFrom(1000+i), seeded(2000+i, 32, hexAlf))
	}
	for _, s := range []string{"alpha", "beta", "gamma", "delta"} {
		sum := sha256.Sum256([]byte(s))
		near = append(near, fmt.Sprintf("%x", sum))
	}
	// The escaped form a row holds: json.Marshal writes "<" as \u003c.
	// The "(" keeps the email rule off the run, so only the Message-ID rule,
	// which needs the unescaped "<", can take it out.
	literal := "<" + mixedRun(606, 45) + "(x@mail.example.invalid>"
	enc, err := json.Marshal(literal)
	if err != nil {
		t.Fatal(err)
	}
	escaped := string(enc[1 : len(enc)-1])
	if !strings.Contains(escaped, `\u003c`) || escaped == literal {
		t.Fatalf("the escaped Message-ID must differ from the literal one: %q", escaped)
	}
	// Read without unescaping, "u003c" glues to the run and no Message-ID matches.
	if !hasKind(strings.ReplaceAll(escaped, `\u003c`, "u003c"), "api_token") {
		t.Fatal("the escaped fixture must hit unless the unescaping works, or the test proves nothing")
	}
	token := mixedRun(404, 60)
	local := mixedRun(505, 50)
	id := mixedRun(606, 45)
	near = append(near,
		"https://track.example.invalid/c?t="+token+"&u=1",
		"mail "+local+"@example.invalid",
		"<"+id+"@mail.example.invalid>",
		literal,
		escaped,
		mixedRun(707, 31),
	)
	for _, n := range near {
		if hasKind(n, "api_token") {
			t.Errorf("near-miss hit as api_token: %q", n)
		}
	}
	// The links hold runs that would hit if they were not taken out first.
	if !hasKind(token, "api_token") || !hasKind(local, "api_token") || !hasKind(id, "api_token") {
		t.Error("the link fixtures must hold a run that hits bare, or the test proves nothing")
	}
}

// c7: passport and health card count only next to a keyword.
func TestGuardPassportHealthCardNeedKeyword(t *testing.T) {
	cases := map[string]struct {
		kw   string
		hits []string
		near []string
	}{
		"passport": {"passport", []string{"Passport A1234567", "passport number 12345678", "passport" + strings.Repeat(".", 40) + "X9"},
			[]string{"A1234567", "my number is 12345678", "passport" + strings.Repeat(".", 41) + "A1234567", "A1234567" + strings.Repeat(".", 41) + "passport", "passport only"}},
		"health_card": {"health card", []string{"Health card 123456789", "PHIN 123456789", "123456789 health card"},
			[]string{"123456789", "my number is 123456789", "PHIN" + strings.Repeat(".", 41) + "123456789", "health card only"}},
	}
	for kind, c := range cases {
		for _, h := range c.hits {
			if !hasKind(h, kind) {
				t.Errorf("%s: %q should hit", kind, h)
			}
		}
		for _, n := range c.near {
			if hasKind(n, kind) {
				t.Errorf("%s: %q should not hit", kind, n)
			}
		}
	}
}

// c10: the fold.
func TestGuardFoldEvasion(t *testing.T) {
	cases := map[string]string{
		"fullwidth digits":  "４１１１ １１１１ １１１１ １１１１",
		"arabic-indic":      "٤١١١ ١١١١ ١١١١ ١١١١",
		"devanagari":        "४१११ ११११ ११११ ११११",
		"mathematical":      "\U0001D7D2\U0001D7CF\U0001D7CF\U0001D7CF \U0001D7CF\U0001D7CF\U0001D7CF\U0001D7CF \U0001D7CF\U0001D7CF\U0001D7CF\U0001D7CF \U0001D7CF\U0001D7CF\U0001D7CF\U0001D7CF",
		"fullwidth word":    "ＰＩＮ： 4821",
		"zero-width in key": "sk_te​st_" + mixedRun(31, 24),
		"zero-width digits": "OTP 12​34‍56",
		"bidi in key":       "-----BEG‮IN PRIVATE KEY-----",
		"curly apostrophe":  "Driver’s licence: TEST-0000-ZZ",
	}
	for name, text := range cases {
		if !secretary.Guard(text) {
			t.Errorf("%s: %q was not caught", name, text)
		}
	}
}

func TestGuardFailClosed(t *testing.T) {
	if !secretary.Guard(strings.Repeat("a", 1<<20+1)) {
		t.Error("1 MB + 1 byte must hit")
	}
	if secretary.Guard(strings.Repeat("a ", 1<<19)) {
		t.Error("exactly 1 MB of plain words must not hit")
	}
	if !secretary.Guard("fine \xff\xfe text") {
		t.Error("invalid UTF-8 must hit")
	}
}

// c1 (v3): keywords match whole words only.
func TestGuardKeywordWordBoundary(t *testing.T) {
	sin := luhnWith("12345678")
	cases := []struct {
		text string
		kind string
		want bool
	}{
		{"PIN: 4821", "password", true},
		{"spinning class 4821", "password", false},
		{"spinning: 4821 now", "password", false},
		{"SIN " + sin, "sin", true},
		{"business " + sin, "sin", false},
		{"basin " + sin, "sin", false},
		{"NAS " + sin, "sin", true},
		{"NASA " + sin, "sin", false},
		{"OTP 123456", "otp", true},
		{"hotpot 123456", "otp", false},
		{"Lamb hotpot, 1250 kcal", "otp", false},
		{"PHIN 123456789", "health_card", true},
		{"Dolphin 123456789", "health_card", false},
		{"morphine 123456789", "health_card", false},
		{"numéro de compte 1234567", "bank", true},
		{"banker 1234567", "bank", false},
		{"\u00e9pin: 4821 ok", "password", false},
	}
	for _, c := range cases {
		if got := hasKind(c.text, c.kind); got != c.want {
			t.Errorf("%q as %s: got %v, want %v", c.text, c.kind, got, c.want)
		}
	}
}

func bigText(n int) string {
	var b strings.Builder
	words := []string{"Pick", "up", "the", "parcel", "on", "Tuesday", "at", "10:30", "and", "call", "Sam", "about", "the", "garden", "shed", "plan", "2026-12-14", "kcal", "1450"}
	for i := 0; b.Len() < n; i++ {
		b.WriteString(words[i%len(words)])
		b.WriteByte(' ')
	}
	return b.String()[:n]
}

func BenchmarkGuard256KB(b *testing.B) {
	text := bigText(256 << 10)
	b.SetBytes(int64(len(text)))
	for i := 0; i < b.N; i++ {
		if secretary.Guard(text) {
			b.Fatal("benign text hit")
		}
	}
}

// Hard limit: 256 KB inside ten seconds. The measured time is logged and goes
// in the PR body; a slower run fails the test (GYST-258 fixed the comment).
func TestGuard256KBTiming(t *testing.T) {
	text := bigText(256 << 10)
	start := time.Now()
	if secretary.Guard(text) {
		t.Fatal("benign text hit")
	}
	d := time.Since(start)
	t.Logf("Guard on 256 KB took %v", d)
	if d > 10*time.Second {
		t.Errorf("Guard on 256 KB took %v: that is not linear time", d)
	}
}

// GYST-258/GYST-263: the 10 s check above is wall time on a shared runner.
// This one checks growth, and it compares equal work so a load burst hits both
// sides alike: each sample runs 16 KB four times and then 64 KB once (the same
// bytes), and the ratio is the median of 7 interleaved pairs. Linear Guard
// gives about 1, quadratic about 4; the limit of 2 sits between them (the old
// 8 sat between 4 and 16 for best-of-three at each size). The old version timed
// all 16 KB runs, then all 64 KB runs, so a burst in one phase alone broke it.
// Still proved: Guard time does not grow faster than the text. Not measured:
// absolute speed (TestGuard256KBTiming has the 10 s cap).
func TestGuardGrowsLinearly(t *testing.T) {
	small, large := bigText(16<<10), bigText(64<<10)
	run := func(text string, times int) time.Duration {
		runtime.GC()
		start := time.Now()
		for i := 0; i < times; i++ {
			if secretary.Guard(text) {
				t.Fatal("benign text hit")
			}
		}
		return time.Since(start)
	}
	const pairs = 7
	ratios := make([]float64, 0, pairs)
	for i := 0; i < pairs; i++ {
		s := run(small, 4)
		if s < time.Microsecond {
			s = time.Microsecond
		}
		ratios = append(ratios, float64(run(large, 1))/float64(s))
	}
	sort.Float64s(ratios)
	ratio := ratios[pairs/2]
	t.Logf("Guard 4x16 KB vs 1x64 KB, median ratio %.2f of %.2f", ratio, ratios)
	if ratio > 2 {
		t.Errorf("64 KB took %.1fx as long as 4x16 KB: that is not linear time", ratio)
	}
}

// sk- (OpenAI) and ya29. (Google OAuth) have no vendor page, so they are not
// prefixes; the entropy rule has to catch them. Tokens are fictional and built
// from parts at realistic length.
func TestGuardDroppedPrefixesCaughtByEntropy(t *testing.T) {
	sk := "s" + "k-" + mixedRun(31, 48)
	skProj := "s" + "k-proj-" + mixedRun(32, 60)
	ya := "ya" + "29." + mixedRun(33, 90)
	dottedSK := "s" + "k-" + mixedRun(34, 40) + "." + mixedRun(35, 40)
	dottedYA := "ya" + "29." + mixedRun(36, 50) + "." + mixedRun(37, 50)
	cases := map[string]string{
		"sk after key:": "key: " + sk,
		"sk-proj":       "my key is " + skProj,
		"ya29":          "token " + ya,
		"dotted sk":     "key: " + dottedSK,
		"dotted ya29":   "token " + dottedYA,
	}
	for name, text := range cases {
		if !hasKind(text, "api_token") {
			t.Errorf("%s got through: not flagged as api_token", name)
		}
	}
}
