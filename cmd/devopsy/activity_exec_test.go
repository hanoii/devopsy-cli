package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Every devopsy marks what it starts or execs nested (remote.NestedEnv), a project command and
// a capability among them, whatever the project's .env sets: the caller's environment wins, and
// the marker is set before any project file loads.
func TestNestedMarkerReachesWhatDevopsyRuns(t *testing.T) {
	t.Parallel()
	dot := filepath.Join(t.TempDir(), ".devopsy")
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  a:\n    image: busybox\n", 0o644)
	write(t, filepath.Join(dot, ".env"), remote.NestedEnv+"=\n", 0o644)
	show := "#!/bin/sh\necho \"nested=${" + remote.NestedEnv + "-unset}\"\n"
	write(t, filepath.Join(dot, "commands", "show"), show, 0o755)
	write(t, filepath.Join(dot, "capabilities", "x", "show"), show, 0o755)
	for _, args := range [][]string{{"show"}, {"--capability", "x", "show"}} {
		if out, code := runDevopsy(t, filepath.Dir(dot), nil, args...); code != 0 || !strings.Contains(out, "nested=1\n") {
			t.Errorf("%v (%d):\n%s", args, code, out)
		}
	}
}
