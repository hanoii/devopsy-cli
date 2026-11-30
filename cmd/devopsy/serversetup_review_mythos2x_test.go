package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// Review round 2 (mythos2x): a first --server-setup that a refusal fails (a tool every
// release needs is missing: its error, exit 1) still ends on "this server is set up by
// devopsy now", after its error. applySetup's end says the line unless failures counted
// one, and a refusal fails the apply through refused, not failures.
func TestReviewServerSetupRefusedNeverSaysSetUp(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	out, code := s.run([]string{"PATH=" + pathWithout(t, bin, "tar")}, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || !strings.Contains(out, "devopsy: error: tools: no tar in PATH, which every release needs\n") {
		t.Fatalf("the setup was not refused as set up here (%d):\n%s", code, out)
	}
	if strings.Contains(out, "this server is set up by devopsy now") {
		t.Errorf("a setup a refusal failed (%d) says the server is set up:\n%s", code, out)
	}
}
