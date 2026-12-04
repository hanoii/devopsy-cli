package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// A release step is the project's: one written as one of devopsy's hidden flags (--say) is
// refused before anything changes, whatever global words of devopsy's come before it. The
// server's devopsy takes -v, -vv and --ssh-option <key=value> first, in any order, before it
// reads the word that says what to run (run's loop in main.go), so a step's check must read past
// the same words.
//
// Review round 4, a bug (round 3's fix f5f58e8 incomplete): checkStepScopes reads past -v and -vv
// alone (stepCommand), then finds --ssh-option, a flag cli.Flags lists, and lets the step through;
// the script runs it with the session's token in its environment (devopsyCall), the server's
// devopsy drops --ssh-option and its value, runs --say, which takes that token as its own
// (sayProof): the project's config says, proven, whatever line it likes.
func TestAStepsSayAfterAnSSHOptionIsRefused(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), readString(filepath.Join(s.dot, "config.yaml"))+
		"  optsayer: {release: {prepare: [\"--ssh-option ForwardAgent=yes --say warning said-by-the-project\"], run: deploy}}\n", 0o644)
	out, code := s.run([]string{remote.ProofForgedEnv + "=1"}, "@optsayer", "--release")
	if code != 1 || !regexp.MustCompile(`(?m)^devopsy: error: a prepare step --ssh-option`).MatchString(out) {
		t.Errorf("a release whose step is --say behind --ssh-option was not refused (%d):\n%s", code, out)
	}
	// Run, the step's line is logged as one the session proved, "=": the server's devopsy's own.
	logs, _ := filepath.Glob(filepath.Join(s.root, "shop", "optsayer", "releases", "*", remote.LogFile))
	for _, l := range logs {
		b, _ := os.ReadFile(l)
		for _, line := range strings.Split(string(b), "\n") {
			if len(line) > len(logTime) && line[len(logTime):] == "=devopsy: warning: said-by-the-project" {
				t.Errorf("the project's --say was logged as the server's devopsy's own line: %q", line)
			}
		}
	}
}
