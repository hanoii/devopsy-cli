package shutdown

import "testing"

// A priority is a signed whole number of 32 bits; anything else is no priority.
func TestParsePriority(t *testing.T) {
	t.Parallel()
	for v, want := range map[string]int{"0": 0, "100": 100, "-10": -10, "+5": 5} {
		if got, err := ParsePriority(v); err != nil || got != want {
			t.Errorf("ParsePriority(%q) = %d, %v; want %d", v, got, err, want)
		}
	}
	for _, v := range []string{"", "1.5", "high", "${P}", "4294967296", " 1"} {
		if _, err := ParsePriority(v); err == nil {
			t.Errorf("ParsePriority(%q) took it", v)
		}
	}
}
