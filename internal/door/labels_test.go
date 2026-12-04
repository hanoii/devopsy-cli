package door

import (
	"fmt"
	"os"
	"regexp"
	"slices"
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
		"traefik.":  "a namespace ends in *; for every label under it, write traefik.*",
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
	for _, m := range metadataLabels {
		if err := CheckLabelEntry(m); err != nil {
			t.Errorf("image metadata %q: %v", m, err)
		}
	}
}

// A match and an overlap never disagree: two entries overlap exactly when some key matches
// both, for keys and namespaces in any case and with the runes Go folds unlike ASCII (U+212A
// and U+0130, which strings.ToLower turns into k and i, and U+017F, final sigma and U+1E9E,
// which strings.EqualFold folds and strings.ToLower does not). A vet's label and one the admin
// lets through that a config's check takes as apart would otherwise share a key, judged by the
// vet on a service and let through on an image.
func TestOverlapIsAKeyMatchingBoth(t *testing.T) {
	t.Parallel()
	stems := []string{
		"name", "Name", "names", "nam", "name.", "name.x", "name_0", "n",
		"traefik", "traefik.", "Traefik.http.", "traefiK", "traefiK.", "TRAEFİK.", "traefikx.",
		"caddy", "caddy_0", "caddy.", "routers", "routerſ", "σ", "ς", "Σ", "straße", "STRAẞE",
		"io.k8s.description", "io.k8s.", "IO.K8S.", "io.", "prometheus.io/", "prometheus.io/scrape",
	}
	var entries, keys []string
	for _, s := range stems {
		entries = append(entries, s, s+"*")
		// A stem is the key that matches its own entry, of either form, and what follows one
		// is what a namespace takes and a key does not.
		keys = append(keys, s, s+"x", s+".x", s+"_0", s+"/x")
	}
	for _, e := range entries {
		if err := CheckLabelEntry(e); err != nil {
			// One a config refuses (name., ending in a dot) is never matched.
			continue
		}
		for _, f := range entries {
			if CheckLabelEntry(f) != nil {
				continue
			}
			var both string
			shared := false
			for _, k := range keys {
				if MatchesLabel(k, e) && MatchesLabel(k, f) {
					both, shared = k, true
					break
				}
			}
			if got := LabelsOverlap(e, f); got != shared {
				t.Errorf("LabelsOverlap(%q, %q) = %v, and a key matching both: %v %s", e, f, got, shared, fmt.Sprintf("%q", both))
			}
		}
	}
}

// Image metadata, which no admin can refuse or vet, overlaps none of the labels a tool on a
// host acts on, nor the door's own: an entry added to it that did would pass on every server,
// on an image too, where devopsy's own labels and a vet's are refused (LabelPasses asks image
// metadata first).
func TestMetadataLeavesOutWhatActsOnAHost(t *testing.T) {
	t.Parallel()
	for _, acted := range []string{
		// The door's own rules read these, and compose reads its own.
		"devopsy.*", "com.docker.*",
		// A proxy's, and the socket proxy's that reads its own containers' labels.
		"traefik.*", "caddy*", "socket-proxy.*",
		// Podman's, the kubelet's, and the rest of Kubernetes' namespace, whose owner names no reader.
		"io.containers.*", "io.kubernetes.*", "io.k8s.x",
		// The Atomic convention's commands, which its CLI runs on the host.
		"run", "install", "uninstall", "stop", "help", "debug",
	} {
		for _, m := range metadataLabels {
			if LabelsOverlap(m, acted) {
				t.Errorf("image metadata %s overlaps %s, which a tool on a host acts on", m, acted)
			}
		}
	}
}

// A server's entries read one way only (CheckLabels): none CheckLabelEntry refuses, said with
// its list, none of a vet's overlapping another vet's, a door: labels: entry or image metadata,
// and none of either overlapping devopsy's or compose's, in any case, as the door matches them;
// door: labels: entries may overlap each other and image metadata. A vet's namespace beside a
// key of image metadata, which no key under it is, reads (maintainers.* beside maintainer).
func TestCheckLabels(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		vets, labels []string
		says         string // "" when it reads
	}{
		{labels: []string{""}, says: "labels: an empty label"},
		{vets: []string{"*"}, says: "vets: * alone"},
		{labels: []string{"a*b"}, says: "labels: a*b: a * is only for a namespace"},
		{vets: []string{"traefik."}, says: "vets: traefik.: a namespace ends in *"},
		{vets: []string{"traefik.*"}, labels: []string{"Traefik.http.*"}, says: "labels: Traefik.http.* overlaps the vet of traefik.*"},
		{vets: []string{"traefik.*"}, labels: []string{"tr*"}, says: "labels: tr* overlaps the vet of traefik.*"},
		{vets: []string{"traefik.*"}, labels: []string{"traefik.enable"}, says: "labels: traefik.enable overlaps the vet of traefik.*"},
		{vets: []string{"traefik.*"}, labels: []string{"traefik"}},
		{labels: []string{"devopsy.x"}, says: "labels: devopsy.x overlaps devopsy.*"},
		{labels: []string{"com.docker.*"}, says: "labels: com.docker.* overlaps com.docker.compose.*"},
		{labels: []string{"a.*", "a.b.*", "name", "io.buildah.*"}},
		{vets: []string{"traefik.*", "Traefik.http.*"}, says: "vets: traefik.* overlaps the vet of Traefik.http.*"},
		{vets: []string{"autoheal", "Autoheal"}, says: "vets: autoheal overlaps the vet of Autoheal"},
		{vets: []string{"devopsy.x.*"}, says: "vets: devopsy.x.* overlaps devopsy.*"},
		{vets: []string{"org.*"}, says: "vets: org.* overlaps org.opencontainers.*, image metadata"},
		{vets: []string{"Name"}, says: "vets: Name overlaps name, image metadata"},
		{vets: []string{"io.k8s.*"}, says: "vets: io.k8s.* overlaps io.k8s.description, image metadata"},
		{vets: []string{"maintainers.*", "name.*", "autoheal"}},
	} {
		err := CheckLabels(c.vets, c.labels)
		if c.says == "" {
			if err != nil {
				t.Errorf("vets %q, labels %q: %v", c.vets, c.labels, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("vets %q, labels %q: %v, want %q", c.vets, c.labels, err, c.says)
		}
	}
}

// docs/project-users.md lists image metadata entry for entry as the door reads it
// (metadataLabels): no admin can refuse or vet one, so the doc's list is all a server's admin
// has to tell which labels pass with no word of theirs, and an entry added to the door alone,
// or left in the doc once gone, would say otherwise.
func TestDocsListImageMetadata(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../docs/project-users.md")
	if err != nil {
		t.Fatal(err)
	}
	// The list is the bullets under the paragraph on image metadata, up to the next paragraph.
	_, after, found := strings.Cut(string(data), "\nImage metadata needs no listing")
	_, list, bullets := strings.Cut(after, "\n\n- ")
	list, _, _ = strings.Cut(list, "\n\n")
	if !found || !bullets {
		t.Fatal("docs/project-users.md has no list under its paragraph on image metadata")
	}
	var listed []string
	for _, m := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(list, -1) {
		listed = append(listed, m[1])
	}
	for _, m := range metadataLabels {
		if !slices.Contains(listed, m) {
			t.Errorf("docs/project-users.md does not list %s, which the door takes as image metadata", m)
		}
	}
	for _, l := range listed {
		if !slices.Contains(metadataLabels, l) {
			t.Errorf("docs/project-users.md lists %s as image metadata, which the door does not take as such", l)
		}
	}
}
