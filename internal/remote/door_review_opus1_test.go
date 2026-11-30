package remote

import (
	"testing"

	"go.yaml.in/yaml/v3"
)

// Review round 1 (opus1), a bug: a vet's prefix is not checked as a door: labels: prefix is.
// A vet with an empty prefix, or none (a list item with only its command, an admin's slip),
// covers every label (door.Policy.Vetted), so the door's default for labels under no prefix
// (door.UncheckedLabel, W0013) never refuses a service's label again: a label another tool on
// the server acts on passes whenever the vet ignores it, as Traefik's lib/vet ignores every
// key not under traefik. (shown on a throwaway server: a service label proxy.something passed
// the file's check under such a vet). checkDoorLabels refuses an empty labels: prefix for that
// same reason, "which would let every label through".
func TestReviewOpus1DoorVetPrefixChecked(t *testing.T) {
	t.Parallel()
	decode := func(conf string) (*Door, error) {
		var n yaml.Node
		if err := yaml.Unmarshal([]byte(conf), &n); err != nil {
			t.Fatal(err)
		}
		return decodeDoor(*n.Content[0])
	}
	for _, conf := range []string{
		"vets:\n  - {prefix: '', command: /bin/true}\n",
		"vets:\n  - {command: /bin/true}\n",
	} {
		if _, err := decode(conf); err == nil {
			t.Errorf("%q: taken, a vet covering every label", conf)
		}
	}
}
