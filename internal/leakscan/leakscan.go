// Package leakscan finds planted secret values in the places a secret must
// never reach: pages, logs, audit rows, databases, backups, tickets and test
// logs (GYST-201 S1, criterion c2).
//
// It works only with FICTIONAL values that tests plant, plus a shape detector
// for files. It never reads a real value, data/ or the environment, and a
// finding names the class, the encoding, the sink and a position, never the
// value or any piece of it.
//
// What it cannot see (stated, not hidden): real values, a path no test drives,
// process memory, the container environment, screenshots, text typed by hand,
// a cut shorter than WindowLen characters, a reversed or re-cased copy, an
// encrypted copy.
package leakscan

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"html"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// WindowLen is the length of the pieces searched for. Windows step by 1: a
// step of 6 missed 23 of 29 cuts of 12 characters (plan review C9).
const WindowLen = 12

// Class is one kind of secret and its planted fictional value.
type Class struct {
	Name  string
	Value string
	// Binary marks random bytes (a key file). Text escapes of random bytes
	// (JSON, HTML, URL) turn into runs of replacement characters that match
	// unrelated binary data, so only raw, hex and base64 forms are searched.
	Binary bool
}

// Finding says where and in what form a planted value was seen.
type Finding struct {
	Class    string
	Encoding string
	Sink     string
	Offset   int
}

func (f Finding) String() string {
	return "leak: class=" + f.Class + " encoding=" + f.Encoding + " sink=" + f.Sink + " at=" + itoa(f.Offset)
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// Planted is the fixed list of classes and fictional values the tests plant.
// Every value is obviously fake and at least 24 characters, so a window of 12
// never matches ordinary text. A new class of secret needs a line here, a sink
// that really uses it, and a mutant (leakscan_test.go builds them).
func Planted() []Class {
	return []Class{
		{Name: "ai_key", Value: "fictional-ai-key-QWERTYUIOP-0001"},
		{Name: "oauth_refresh", Value: "fictional-refresh-ASDFGHJKL-0002"},
		{Name: "hevy_key", Value: "fictional-hevy-key-ZXCVBNM-0003"},
		{Name: "github_token", Value: "fictional-github-tok-POIUYTRE-0004"},
		{Name: "jira_token", Value: "fictional-jira-token-LKJHGFDS-0005"},
		{Name: "slack_token", Value: "fictional-slack-tok-MNBVCXZA-0006"},
		{Name: "password", Value: "fictional-password-Qazwsxedc-0007"},
		{Name: "session_cookie", Value: "fictional-session-Plmoknijb-0008"},
		{Name: "vapid_private", Value: "fictional-vapid-priv-Uhbygvtfc-0009"},
		{Name: "key_file_bytes", Value: "fictional-keyfile-Rdxeszwaq-0010"},
		// GYST-290: appended last so the positions of the entries above, which
		// tests index by position, don't move.
		{Name: "oauth_client_secret", Value: "fictional-client-secret-Tgbnhyujm-0011"},
		// GYST-291 rule (d): a planted fictional account address. It is never
		// stored, logged, audited or put in an error text; tests plant it as the
		// fake provider's identity and scan every sink. Appended last again.
		{Name: "account_address", Value: "fictional.planted.address.0012@leakscan-only.test"},
	}
}

type form struct{ name, text string }

// encodings returns the forms a value can take on its way to a sink.
func encodings(v string, binary bool) []form {
	raw := []byte(v)
	forms := []form{
		{"raw", v},
		{"hex", hex.EncodeToString(raw)},
		{"hex-upper", strings.ToUpper(hex.EncodeToString(raw))},
	}
	if !binary {
		forms = append(forms, []form{{"query-escaped", url.QueryEscape(v)},
			{"path-escaped", url.PathEscape(v)},
			{"html-escaped", html.EscapeString(v)}}...)
		if j, err := json.Marshal(v); err == nil && len(j) > 2 {
			forms = append(forms, form{"json-escaped", string(j[1 : len(j)-1])})
		}
	}
	// Base64 at the three alignments: the value can start at byte 0, 1 or 2 of
	// a longer encoded string ("user:" + value in Basic auth is one of them).
	for pad := 0; pad < 3; pad++ {
		b := append(bytes.Repeat([]byte{'x'}, pad), raw...)
		for _, e := range []struct {
			n string
			e *base64.Encoding
		}{{"base64", base64.StdEncoding}, {"base64url", base64.URLEncoding}, {"base64-raw", base64.RawStdEncoding}, {"base64url-raw", base64.RawURLEncoding}} {
			forms = append(forms, form{e.n + "-" + itoa(pad), e.e.EncodeToString(b)})
		}
	}
	return forms
}

// windows cuts s into every run of WindowLen characters, step 1. A form
// shorter than the window is searched whole.
func windows(s string) []string {
	if len(s) <= WindowLen {
		return []string{s}
	}
	out := make([]string, 0, len(s)-WindowLen+1)
	for i := 0; i+WindowLen <= len(s); i++ {
		out = append(out, s[i:i+WindowLen])
	}
	return out
}

// Scanner holds the classes to look for.
type Scanner struct {
	classes []Class
	// wins[class][encoding] = windows; the base64 "xx" padding means the first
	// windows of an aligned form hold the padding byte, so the windows used are
	// taken from the middle of the encoded form only.
	wins map[string]map[string][]string
}

// New builds a scanner for the classes. A value shorter than 2*WindowLen is
// refused: a window of a short value would match ordinary text.
func New(classes []Class) *Scanner {
	s := &Scanner{classes: classes, wins: map[string]map[string][]string{}}
	for _, c := range classes {
		if len(c.Value) < 2*WindowLen {
			panic("leakscan: planted value too short: " + c.Name)
		}
		m := map[string][]string{}
		for _, f := range encodings(c.Value, c.Binary) {
			w := windows(f.text)
			// Drop the windows that touch the alignment padding of the base64
			// forms (they hold bytes of the padding, not of the value).
			if strings.Contains(f.name, "base64") && len(w) > 8 {
				w = w[4 : len(w)-4]
			}
			m[f.name] = w
		}
		s.wins[c.Name] = m
	}
	return s
}

// Scan searches data (raw, and with whitespace removed so a line-wrapped copy
// is seen) for every window of every encoding of every class. One finding per
// class and encoding, at the first hit.
func (s *Scanner) Scan(sink string, data []byte) []Finding {
	text := string(data)
	flat := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, text)
	var out []Finding
	for _, c := range s.classes {
		names := make([]string, 0, len(s.wins[c.Name]))
		for n := range s.wins[c.Name] {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			hit := -1
			for _, w := range s.wins[c.Name][n] {
				if i := strings.Index(text, w); i >= 0 {
					hit = i
					break
				}
				if i := strings.Index(flat, w); i >= 0 {
					hit = i
					break
				}
			}
			if hit >= 0 {
				out = append(out, Finding{Class: c.Name, Encoding: n, Sink: sink, Offset: hit})
			}
		}
	}
	return out
}

// Classes returns the names, for tests that build one mutant per class.
func (s *Scanner) Classes() []Class { return s.classes }

// Encodings returns the forms of a value, for mutants.
func Encodings(v string) []string {
	var out []string
	for _, f := range encodings(v, false) {
		out = append(out, f.text)
	}
	return out
}

// ---- key shapes (files: tickets, plans, test logs) --------------------------

var shapes = []struct {
	name string
	re   *regexp.Regexp
}{
	{"provider_prefix", regexp.MustCompile(`(?:sk-(?:ant-|proj-)?[A-Za-z0-9_-]{20,}|ghp_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[abprs]-[A-Za-z0-9-]{10,})`)},
	{"jwt", regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}`)},
	{"private_key_block", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)},
	{"long_hex", regexp.MustCompile(`\b[0-9a-fA-F]{40,}\b`)},
	{"bcrypt", regexp.MustCompile(`\$2[aby]\$\d\d\$[./A-Za-z0-9]{50,}`)},
}

// ShapeFindings reports key-shaped text without returning any of it.
func ShapeFindings(sink string, data []byte) []Finding {
	var out []Finding
	for _, s := range shapes {
		if loc := s.re.FindIndex(data); loc != nil {
			out = append(out, Finding{Class: "key_shape", Encoding: s.name, Sink: sink, Offset: loc[0]})
		}
	}
	return out
}
