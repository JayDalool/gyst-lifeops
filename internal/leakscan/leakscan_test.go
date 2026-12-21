package leakscan

import (
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
)

// GYST-201 S1 (c2): the scanner must see every class in every form, in every
// sink shape, and must not cry wolf on random data.

// sinks are the shapes a leak arrives in: a page, a log line, a JSON audit
// detail, a query string, a line-wrapped dump, and a database page.
func sinks(leak string) map[string]string {
	wrapped := ""
	for i := 0; i < len(leak); i += 7 {
		end := i + 7
		if end > len(leak) {
			end = len(leak)
		}
		wrapped += leak[i:end] + "\n"
	}
	return map[string]string{
		"page":     "<html><body><p>" + leak + "</p></body></html>",
		"log":      `time=2026-12-19 level=INFO msg="saved" detail=` + leak,
		"audit":    `{"detail":"` + leak + `"}`,
		"query":    "/x?a=1&v=" + leak + "&b=2",
		"wrapped":  wrapped,
		"dbpage":   "\x00\x01\x02" + leak + "\xff\xfe",
		"prefixed": "Authorization: Basic " + leak,
	}
}

func TestEveryClassInEveryFormInEverySinkIsFound(t *testing.T) {
	s := New(Planted())
	for _, c := range Planted() {
		for _, form := range encodings(c.Value, c.Binary) {
			for sink, text := range sinks(form.text) {
				found := false
				for _, f := range s.Scan(sink, []byte(text)) {
					if f.Class == c.Name {
						found = true
					}
				}
				if !found {
					t.Errorf("class %s form %s in sink %s was not found", c.Name, form.name, sink)
				}
			}
		}
	}
}

// Mutant: a window cut at every offset (step 1) must be found. A step of 6
// missed 23 of 29 cuts of 12 characters (plan review C9).
func TestEveryTwelveCharacterCutIsFound(t *testing.T) {
	s := New(Planted())
	for _, c := range Planted() {
		for i := 0; i+WindowLen <= len(c.Value); i++ {
			cut := "xx " + c.Value[i:i+WindowLen] + " yy"
			ok := false
			for _, f := range s.Scan("cut", []byte(cut)) {
				if f.Class == c.Name && f.Encoding == "raw" {
					ok = true
				}
			}
			if !ok {
				t.Fatalf("class %s: the cut at %d was missed", c.Name, i)
			}
		}
	}
}

// A cut of 11 is below the stated limit; the doc says so. This keeps the
// stated limit honest: if the window changes, this test and the doc change.
func TestWindowLimitIsTwelve(t *testing.T) {
	if WindowLen != 12 {
		t.Fatalf("WindowLen %d: the package doc and plan C9 say 12", WindowLen)
	}
}

func TestNoFalseHitsOnRandomData(t *testing.T) {
	s := New(Planted())
	buf := make([]byte, 1<<20)
	for round := 0; round < 4; round++ {
		if _, err := rand.Read(buf); err != nil {
			t.Fatal(err)
		}
		for name, data := range map[string][]byte{
			"binary": buf,
			"b64":    []byte(base64.StdEncoding.EncodeToString(buf[:200000])),
		} {
			if fs := s.Scan(name, data); len(fs) != 0 {
				t.Fatalf("false hit on random %s: %s", name, fs[0])
			}
		}
	}
	// Ordinary prose that shares words with the values is clean.
	prose := "fictional text: the password was changed, a key was saved, a token was refused. Session cookie set."
	if fs := s.Scan("prose", []byte(prose)); len(fs) != 0 {
		t.Fatalf("false hit on prose: %s", fs[0])
	}
}

func TestFindingNeverCarriesTheValue(t *testing.T) {
	s := New(Planted())
	for _, c := range Planted() {
		for _, f := range s.Scan("page", []byte("a "+c.Value+" b")) {
			text := f.String()
			for _, e := range Encodings(c.Value) {
				if len(e) >= WindowLen && strings.Contains(text, e[:WindowLen]) {
					t.Fatalf("finding text holds a piece of a value: %s", text)
				}
			}
		}
	}
}

func TestShortPlantedValueIsRefused(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("a value shorter than two windows must be refused")
		}
	}()
	New([]Class{{Name: "x", Value: "short"}})
}

func TestShapeDetector(t *testing.T) {
	for name, text := range map[string]string{
		"anthropic": "key sk-ant-" + strings.Repeat("a1B2", 8),
		"github":    "ghp_" + strings.Repeat("Ab3", 10),
		"jwt":       "eyJhbGciOiJI.eyJzdWIiOiIx.abcd1234",
		"pem":       "-----BEGIN PRIVATE KEY-----",
		"hex":       strings.Repeat("ab12", 12),
		"slack":     "xoxb-1234567890-abcdef",
	} {
		if len(ShapeFindings("t", []byte(text))) == 0 {
			t.Errorf("shape %s not found", name)
		}
	}
	for _, text := range []string{"hello world", "commit 3949809", "GYST-201 plan, 12 tests, sha 39498091"} {
		if fs := ShapeFindings("t", []byte(text)); len(fs) != 0 {
			t.Errorf("false shape hit on %q: %s", text, fs[0])
		}
	}
}

// Independent of encodings(): the value embedded after 0, 1 and 2 bytes of
// other text and encoded by the standard library, as Basic auth and dumps do.
func TestBase64AtThreeAlignmentsIsFoundIndependently(t *testing.T) {
	s := New(Planted())
	for _, c := range Planted() {
		for _, prefix := range []string{"", "a", "ab", "abc:", "user:"} {
			for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
				blob := "Authorization: Basic " + enc.EncodeToString([]byte(prefix+c.Value+":tail"))
				ok := false
				for _, f := range s.Scan("hdr", []byte(blob)) {
					ok = ok || f.Class == c.Name
				}
				if !ok {
					t.Errorf("class %s prefix %q not found in base64", c.Name, prefix)
				}
			}
		}
	}
}
