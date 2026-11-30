package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/cli"
)

// Review round 1 (opus1): command lines that are usage errors by the branch's own rule (a
// word a flag does not take, an address missing) and still exit 1 or 0, each said outside
// cli.UsageError. Each case names its bug; all fail before a fix.
func TestReviewOpus1UsageErrorsMissed(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	// A project command that needs a target, run without one: an address missing, as
	// --sync's "needs a target" is (exit 2), but CommandRun.Check's refusal exits 1.
	write(t, filepath.Join(s.dot, "commands", "remote-only"), "#!/bin/sh\n## Needs: target\necho hi\n", 0o755)
	for _, c := range []struct {
		bug  string
		args []string
	}{
		// --debug's topics that take no words ignore them, exit 0.
		{"--debug labels ignores its extra word", []string{"--debug", "labels", "x"}},
		{"--debug capabilities ignores its extra word", []string{"--debug", "capabilities", "x"}},
		// --release-no-sync's usage has no --from: refused by a Failure of its own, exit 1.
		{"--release-no-sync --from exits 1", []string{"@dev", "--release-no-sync", "--from", "@prod"}},
		// Without a target --import's usage has neither --resolved nor --accept-image (the
		// help's first form): each is refused by a fail of its own, exit 1, as --reload x
		// without a target is not.
		{"--import --resolved without a target exits 1", []string{"--import", "db", "--resolved"}},
		{"--import --accept-image without a target exits 1", []string{"--import", "db", "--accept-image", "app"}},
		// --upgrade takes one word, a version: a flag there is the usage error the addressed
		// form says (WordsError), but the local form takes it for a tag after the build check.
		{"--upgrade --x exits 1 after the build check", []string{"--upgrade", "--x"}},
		// --debug environments with an address refused by a Failure of its own, exit 1.
		{"@prod --debug environments exits 1", []string{"@prod", "--debug", "environments"}},
		{"a Needs: target command without one exits 1", []string{"remote-only"}},
		// --init takes a project's name: a flag there exits 0 in a project ("nothing to do")
		// and 1 outside one ("project \"--x\": lowercase letters..."), where --ssh-keys --for
		// and --project-users add refuse a name of the wrong shape as a usage error.
		{"--init --x is no usage error", []string{"--init", "--x"}},
	} {
		os.Remove(s.sshLog)
		out, code := s.run(nil, c.args...)
		if code != cli.UsageCode || !strings.HasPrefix(out, "devopsy: error: ") || fileExists(s.sshLog) {
			t.Errorf("%s: %v (%d):\n%s", c.bug, c.args, code, out)
		}
	}
}
