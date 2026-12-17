package assistant_test

import (
	"math/rand"
	"strings"
	"testing"

	"lifeops-tracker/internal/secretary"
)

func run(seed int64, n int, alphabet string) string {
	r := rand.New(rand.NewSource(seed))
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[r.Intn(len(alphabet))]
	}
	return string(b)
}

func mixed(seed int64, n int) string {
	for s := seed; ; s += 1000 {
		v := run(s, n, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789")
		if strings.ContainsAny(v, "0123456789") && strings.ContainsAny(v, "abcdefghijklmnopqrstuvwxyz") && strings.ContainsAny(v, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
			return v
		}
	}
}

// GYST-256 known limits, pinned on purpose and not fixed in this ticket: these
// fictional values are not recognised by the guard, so a question holding one
// reaches the provider and is saved and resent. If the guard later catches one,
// that test changes on purpose. Each control shows the guard still works.
func TestGuardKnownLimits(t *testing.T) {
	passes := map[string]string{
		"31-char mixed value":      "token " + mixed(7, 31),
		"40-char hex-only":         "ref " + run(11, 40, "0123456789abcdef"),
		"40-char value in a link":  "see https://example.invalid/open?v=" + mixed(13, 40),
		"40-char letters only":     "ref " + run(17, 40, "abcdefghijklmnopqrstuvwxyz"),
		"40-char low variety":      "ref " + strings.Repeat("ab12", 10),
		"6-digit code, no keyword": "my number is 482915",
	}
	for name, q := range passes {
		t.Run(name, func(t *testing.T) {
			if secretary.Guard(q) {
				t.Fatalf("the guard now catches %q: update this pinned limit on purpose", name)
			}
			r := newRig(t, text("ok"))
			r.on()
			if _, err := r.ask(q); err != nil {
				t.Fatal(err)
			}
			if r.net.count() != 1 || !strings.Contains(r.net.rawAll(), strings.Fields(q)[len(strings.Fields(q))-1]) {
				t.Fatalf("the value did not reach the provider as the pinned limit says")
			}
			if r.turns() != 2 {
				t.Fatal("the turn was not saved")
			}
		})
	}
	controls := map[string]string{
		"whole card number":      cardNumber,
		"32-char mixed value":    "token " + mixed(7, 32),
		"code after its keyword": "verification code 482915",
		"value outside a link":   "token " + mixed(13, 40),
	}
	for name, q := range controls {
		t.Run("control "+name, func(t *testing.T) {
			if !secretary.Guard(q) {
				t.Fatalf("the guard misses the control %q", name)
			}
		})
	}
}

// A card number split across two task titles is not found: the guard never joins
// two items (a pinned limit). Each piece alone passes, so the list reaches the model.
func TestGuardKnownLimitSplitAcrossItems(t *testing.T) {
	r := newRig(t, msg("tool_use", `[`+toolUse("tu_1", "list_tasks")+`]`), text("ok"))
	r.on()
	for _, title := range []string{"Call 4111 1111", "Call 1111 1111"} {
		if err := r.env.Svc.Repo.CreateTask(newTask(title)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.ask("what is due"); err != nil {
		t.Fatal(err)
	}
	raw := r.net.rawAll()
	if !strings.Contains(raw, "Call 4111 1111") && !strings.Contains(strings.ToLower(raw), "call 4111 1111") {
		t.Fatal("the split pieces did not reach the provider as the pinned limit says")
	}
}
