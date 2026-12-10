package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// A hint or fix whose devopsy command needs the server's address offers the command with the
// server's placeholder when no address is known (AGENTS.md Output, report.Offer), never the
// command spelled in words.
//
// Bug (review round 1, feat/hint-placeholders): remote.DestroyAgain (keptUserHints,
// destroyPendingHint, DestroyAgainFix) and releaseRootRefusal still choose "a command or
// words", the pattern the branch merged into report.Offer: with no address they say the
// command in words.
func TestServerCommandsOfferThePlaceholder(t *testing.T) {
	t.Parallel()
	for what, r := range map[string]report.Remedy{
		"a keyless project user's destroy": keptUserHints("blog", "")[0],
		"a destroy that did not complete":  destroyPendingHint("", "blog"),
	} {
		if len(r.Cmds) != 1 || r.Cmds[0] != "devopsy @{server}: --project-users remove blog --destroy" ||
			!strings.Contains(r.Text, report.ServerPlaceholder.Named) {
			t.Errorf("%s: %+v", what, r)
		}
	}
	// A release root --server-setup makes: its fix runs the setup on the server.
	r := releaseRootRefusal(filepath.Join(t.TempDir(), "releases"), "")
	if r == nil || r.Command != "devopsy @{server}: --server-setup" {
		t.Errorf("a release root to make: %+v", r)
	}
}
