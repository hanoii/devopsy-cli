package main

import (
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
)

// A server's placeholder copied unchanged before a command that needs an environment is
// refused as the placeholder it is, as before a server's command (braceError): a usage error
// naming it and what goes in its place, nothing offered that holds it, no server reached.
//
// Bug (review round 1, feat/hint-placeholders): runRemote refuses a server named alone
// before it loads the address, so @{server}: ps says "ps needs an environment", its example
// @{server}:prod and its hint the command devopsy @{server}: --server-info, the placeholder
// never named.
func TestPlaceholderServerBeforeAnEnvironmentsCommand(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	for _, addr := range []string{"@{server}:", "@devopsy@{server}:"} {
		out, code := s.run(nil, addr, "ps")
		if code != cli.UsageCode || !strings.HasPrefix(out, "devopsy: error: "+addr+": {server} is a placeholder\n") ||
			!strings.Contains(out, "devopsy: | type the server's address in place of {server}\n") || strings.Contains(out, "$ ") || fileExists(s.sshLog) {
			t.Errorf("%s ps (%d):\n%s", addr, code, out)
		}
	}
}

// A push refused because the parent's data changed while the sync waited offers the sync
// again by the child's address, which the push carries for its other fixes (childHint), when
// the session carries no command to offer (one past its cap): never the child's placeholder,
// which stands only for a value devopsy cannot know.
//
// Bug (review round 1, feat/hint-placeholders): pushChecks falls back to
// devopsy @{child} --sync, while the same function names the child by childHint() in the
// fixes of its next refusals.
func TestSyncAgainNamesTheChildItKnows(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	history := s.root + "/shop/prod/" + images.HistoryFile
	moved := "printf '%s\\tdb\\tforced\\tx\\tsha256:other\\t\\t\\t\\n' 1 >> " + history
	// A command no session carries: longer than a hint offers as one line to copy.
	long := "UserKnownHostsFile=/dev/null/" + strings.Repeat("x", 2100)
	out, code := s.run([]string{"FAKE_BEFORE_PUSH=" + moved}, "--ssh-option", long, "@dev", "--sync", "--yes")
	if code != 1 || !strings.Contains(out, "data changed while this sync waited") {
		t.Fatalf("a sync whose parent was released meanwhile (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "devopsy: | sync again:\ndevopsy: | $ devopsy @dev --sync\n") {
		t.Errorf("the sync again, the child's address known:\n%s", out)
	}
}
