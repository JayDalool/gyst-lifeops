package handlers

import "testing"

// The diary Macros tile must use the diary line's small-value rule: a day
// total that rounds to 0 but is not 0 reads "<0.1", a true 0 reads "0".
func TestBuildMacroSmallGramsShowsLessThanPointOne(t *testing.T) {
	small, zero, one := 0.04, 0.0, 12.34
	for _, c := range []struct {
		name string
		in   *float64
		unit string
		want string
	}{
		{"0.04 g protein", &small, "g", "<0.1"},
		{"true zero", &zero, "g", "0"},
		{"normal", &one, "g", "12"},
		{"kcal untouched", &small, "kcal", "0"},
	} {
		if got := buildMacro("Protein", c.in, 100, c.unit).Consumed.Value; got != c.want {
			t.Errorf("%s: Consumed.Value = %q, want %q", c.name, got, c.want)
		}
	}
}
