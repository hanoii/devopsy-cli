package main

import (
	"os"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/cli"
)

// Review round 2 (mythos2), a bug: a usage error is said before any connection
// (TestUsageErrors), and @<target> --env with a word it does not take opens its session
// first: the word is refused by the server's devopsy only, so a server out of reach answers
// with ssh's 255 and no usage, where every other flag's answers 2 at once.
func TestEnvUsageErrorBeforeConnecting(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	for _, args := range [][]string{{"@prod", "--env", "x"}, {"@prod", "--env", "--shw"}} {
		os.Remove(s.sshLog)
		out, code := s.run(nil, args...)
		if code != cli.UsageCode || !strings.Contains(out, "devopsy: error: --env takes no "+args[2]+"\n") {
			t.Errorf("%v (%d):\n%s", args, code, out)
		}
		if fileExists(s.sshLog) {
			t.Errorf("%v opened a session before its usage error:\n%s", args, out)
		}
	}
}
