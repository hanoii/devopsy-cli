package door

import (
	"strings"
	"testing"
)

// A label entry is a key, matched whole, or a namespace, a trailing *, matching every key that
// starts with what is before it whatever follows; both in any case.
func TestMatchesLabel(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		key, entry string
		match      bool
	}{
		{"name", "name", true}, {"Name", "name", true}, {"name", "NAME", true},
		{"namespace.x", "name", false}, {"name.x", "name", false}, {"nam", "name", false},
		{"traefik.enable", "traefik.*", true}, {"Traefik.Enable", "traefik.*", true}, {"traefik.", "traefik.*", true},
		{"traefik", "traefik.*", false}, {"traefikx.y", "traefik.*", false},
		{"caddy", "caddy*", true}, {"caddy_0", "caddy*", true}, {"caddy.reverse_proxy", "caddy*", true},
		{"prometheus.io/scrape", "prometheus.io/*", true},
	} {
		if got := MatchesLabel(c.key, c.entry); got != c.match {
			t.Errorf("MatchesLabel(%q, %q) = %v", c.key, c.entry, got)
		}
	}
}

// Two entries overlap when some key matches both, so a key in a namespace overlaps it, and a
// key never overlaps the namespace of its own name and a dot.
func TestLabelsOverlap(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		a, b    string
		overlap bool
	}{
		{"traefik.*", "Traefik.http.*", true}, {"tr*", "traefik.*", true}, {"traefik.*", "traefikx.*", false},
		{"name", "name.*", false}, {"name", "nam*", true}, {"Name", "name", true}, {"name", "names", false},
		{"maintainers.*", "maintainer", false}, {"maintainer*", "maintainer", true},
	} {
		if got, back := LabelsOverlap(c.a, c.b), LabelsOverlap(c.b, c.a); got != c.overlap || back != c.overlap {
			t.Errorf("LabelsOverlap(%q, %q) = %v, reversed %v", c.a, c.b, got, back)
		}
	}
}

// An entry that matches every label or none, or reads two ways, is refused.
func TestCheckLabelEntry(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"name", "traefik.*", "caddy*", "prometheus.io/*", "x"} {
		if err := CheckLabelEntry(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for entry, says := range map[string]string{
		"":          "empty",
		"*":         "every label",
		"a*.b":      "only for a namespace",
		"a**":       "only for a namespace",
		"traefik.":  "traefik.*",
		"Traefik..": "Traefik..*",
	} {
		if err := CheckLabelEntry(entry); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%q: %v, want it to say %q", entry, err, says)
		}
	}
}

// Every entry of image metadata is one a config could write, so a vet's check against it reads
// it as it reads the admin's.
func TestMetadataEntriesRead(t *testing.T) {
	t.Parallel()
	for _, m := range Metadata() {
		if err := CheckLabelEntry(m); err != nil {
			t.Errorf("image metadata %q: %v", m, err)
		}
	}
}
