package door

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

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
