package activity

import (
	"maps"
	"slices"
	"strings"
)

// MaxNotWritten is maxNotWritten, for the external test that ties it to internal/door's verbs,
// which imports this package.
const MaxNotWritten = maxNotWritten

// DoorWrittenClasses are the request classes a door-request line may name (doorClassWords, and
// doorGates' requests, the util containers' forms among them), the ones that only read left out.
func DoorWrittenClasses() []string {
	set := map[string]bool{}
	for c := range doorClassWords {
		set[c] = true
	}
	for a := range doorGates {
		if c, ok := strings.CutPrefix(a, "request "); ok {
			set[c] = true
		}
	}
	return slices.DeleteFunc(slices.Sorted(maps.Keys(set)), DoorClassReads)
}
