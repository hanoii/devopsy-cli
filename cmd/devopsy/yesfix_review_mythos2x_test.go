package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 2 (mythos2x): yesFix offers the session's command (remote.Command, the
// operator's) with --yes, whatever command the devopsy that refuses was run with. A devopsy a
// project's command runs in a session (devopsy @prod cleanup, whose cleanup runs devopsy
// --destroy) refuses for want of a terminal and offers "devopsy @prod cleanup --yes": --yes
// handed to the project's command, which is not the question's command and may take it for
// anything. The command that asked is this devopsy's own.
func TestReviewYesFixOffersTheCommandThatAsked(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "config.yaml"), "project: shop\nenvironments:\n  prod: {}\n", 0o644)
	out, code := runDevopsy(t, project, []string{remote.CommandEnv + "=devopsy @prod cleanup"}, "--destroy")
	if code == 0 || !strings.Contains(out, "no terminal to confirm it on") {
		t.Fatalf("--destroy without a terminal was not refused as set up (%d):\n%s", code, out)
	}
	if strings.Contains(out, "$ devopsy @prod cleanup --yes") || !strings.Contains(out, "$ devopsy --destroy --yes") {
		t.Errorf("the fix past the question is not the command that asked with --yes:\n%s", out)
	}
}
