package main

import (
	"os"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/cli"
)

// Review round 3 (mythos3u). BUG: an address typed as --from's value is outside the rule the
// round gave an address typed first (remote.AddressError, exit cli.UsageCode before anything
// runs). One that is none by its grammar (--from PROD, --from @a/b/c) exits 1, a release's
// only once its session to the child's server read its state (runRemoteRelease resolves it
// after cur), and an empty one (--from @, a script's --from @$PARENT with the variable unset)
// is taken for no --from at all: the sync copies from the configured parent, exit 0, where
// `devopsy @ --status` says "@: not an address" and exits 2.
func TestFromAddressGrammarIsUsage(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	for _, args := range [][]string{
		{"@dev", "--sync", "--from", "PROD", "--yes"},
		{"@dev", "--sync", "--from", "@a/b/c", "--yes"},
		{"@dev", "--sync", "--from", "@", "--yes"},
		{"@dev", "--reset", "--from", "@PROD", "--yes"},
		{"@dev", "--release-sync", "--from", "PROD", "--yes"},
		{"@dev", "--release-sync", "--from", "@", "--yes"},
	} {
		os.Remove(s.sshLog)
		out, code := s.run(nil, args...)
		if code != cli.UsageCode {
			t.Errorf("%v: exit %d, want %d:\n%s", args, code, cli.UsageCode, out)
		}
		if fileExists(s.sshLog) {
			t.Errorf("%v opened a session before its usage error", args)
		}
	}
}
