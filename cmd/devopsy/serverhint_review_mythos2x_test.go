package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// Review round 2 (mythos2x): a bare name with a capital (@Prod, a typo of the environment
// prod) still gets its --server-info to run on a host that is none. serverResolves takes a
// name ssh -G gives another hostname for as one ssh's config names, and ssh -G gives every
// hostname in lowercase: any name with a capital compares as another.
func TestReviewCapitalTypoGetsNoServerInfo(t *testing.T) {
	t.Parallel()
	project, bin := t.TempDir(), t.TempDir()
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "config.yaml"), "project: shop\nenvironments:\n  prod: {}\n", 0o644)
	// ssh -G as OpenSSH answers it for a name its config does not know: the name, in lowercase.
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do last=$a; done\n[ \"$1\" = -G ] || exit 1\nprintf 'hostname %s\\n' \"$(printf '%s' \"$last\" | tr A-Z a-z)\"\n", 0o755)
	out, code := runDevopsy(t, project, []string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "fakessh")}, "@Prod", "--status")
	if code == 0 || !strings.Contains(out, "names are lowercase") {
		t.Fatalf("@Prod --status was not refused as set up (%d):\n%s", code, out)
	}
	if strings.Contains(out, "--server-info") {
		t.Errorf("a capital typo of an environment's name is offered --server-info on a host that is none:\n%s", out)
	}
}
