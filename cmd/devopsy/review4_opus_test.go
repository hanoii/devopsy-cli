package main

import (
	"path/filepath"
	"regexp"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// A release step is the project's: one written as one of devopsy's hidden flags (--say) says the
// project's words, logged as the server's output (' '), never as the server's devopsy's own line,
// whatever global words of devopsy's come before it. The server's devopsy takes -v, -vv and
// --ssh-option <key=value> first, in any order, before it reads the word that says what to run.
//
// Review round 4, a bug (round 3's fix f5f58e8 incomplete): checkStepScopes reads past -v and -vv
// alone (stepCommand), then finds --ssh-option, a flag cli.Flags lists, and lets the step through;
// the script runs it with the session's token in its environment (devopsyCall), the server's
// devopsy drops --ssh-option and its value, runs --say, which takes that token as its own
// (sayProof): the project's config says, proven, whatever line it likes. Decided: the cause, a
// step's devopsy getting the token as a project's command does (handProof, --run-step).
func TestAStepsSayAfterAnSSHOptionIsTheProjects(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), readString(filepath.Join(s.dot, "config.yaml"))+
		"  optsayer: {release: {prepare: [\"--ssh-option ForwardAgent=yes --say warning said-by-the-project\"], run: deploy}}\n", 0o644)
	out, code := s.run([]string{remote.ProofForgedEnv + "=1"}, "@optsayer", "--release")
	if code != 0 || s.current("optsayer") == "" {
		t.Fatalf("a release whose step is --say behind --ssh-option (%d):\n%s", code, out)
	}
	log := readString(filepath.Join(s.root, "shop", "optsayer", s.current("optsayer"), remote.LogFile))
	m := regexp.MustCompile(`(?m)^[0-9-]{10} [0-9:]{8}(.)devopsy: warning: said-by-the-project$`).FindStringSubmatch(log)
	if m == nil || m[1] != " " {
		t.Errorf("the project's --say behind --ssh-option logged as the server's devopsy's own line (%q):\n%s", m, log)
	}
}
