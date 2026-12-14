package cli

import (
	"path/filepath"
	"testing"
)

// A compose file is the project's, for compose: devopsy reads its services' labels and
// nothing else of it, so a value compose takes anywhere else in it (a scalar tagged !!binary
// under environment:, which compose decodes) keeps no label from being read.
//
// Bug (review round 4): the labels are read through remote.DecodeYAML, whose pass refuses a
// !!binary node anywhere in the text, for the checks that read a node's text. None reads
// this one, and the project's role and imports are then unread (ProjectRoles), so every
// release of a compose file that compose runs is refused.
func TestComposeLabelsReadBesideAValueOnlyComposeReads(t *testing.T) {
	t.Parallel()
	root := project(t, "app", map[string]string{"compose.yaml": `services:
  web:
    image: x
    environment:
      GREETING: !!binary aGVsbG8=
    labels:
      devopsy.role: web-thing
`})
	role, _, err := ProjectRoles(filepath.Join(root, ProjectDirName))
	if err != nil || role != "web-thing" {
		t.Errorf("the role of a compose file with a !!binary value outside its labels: %q, %v, want web-thing", role, err)
	}
	// Under labels the tag stays refused: devopsy would read the label's text, and compose
	// what the text encodes.
	root = project(t, "tagged", map[string]string{"compose.yaml": `services:
  web:
    image: x
    labels:
      devopsy.role: !!binary d2ViLXRoaW5n
`})
	if role, _, err := ProjectRoles(filepath.Join(root, ProjectDirName)); err == nil {
		t.Errorf("a label tagged !!binary read as %q, want a refusal: compose reads what its text encodes", role)
	}
}
