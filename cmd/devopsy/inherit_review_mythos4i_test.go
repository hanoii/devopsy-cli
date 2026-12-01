package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Review round 4 (mythos4i). Bug: --inherit says a refusal of its parent's check twice, the
// server's error and then its own "error: could not check @<parent> (N)", where a sync's same
// check, with the same words, says the server's one error and its outcome as info
// (sessionFailed, remote.Call's ErrorSeen; TestSyncParentCheckRefusalSaysOneError): runInherit's
// check of the parent still ends in fail() whatever the server said. Seen on real machines
// with the parent's --release-inherit failing. Here the parent's check refuses in its prelude
// (a feature its script needs taken out of what the server's devopsy tells), as that test does.
func TestInheritParentCheckRefusalSaysOneError(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	old := filepath.Join(filepath.Dir(s.root), "old")
	write(t, filepath.Join(old, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then "+binary+" --release-settings | sed 's/ release-inherit / /'; exit; fi\nexec "+binary+" \"$@\"\n", 0o755)
	var env []string
	for _, kv := range s.env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			kv = "PATH=" + old + ":" + v
		}
		env = append(env, kv)
	}
	run := func(args ...string) (string, int) {
		cmd := exec.Command(binary, args...)
		cmd.Dir = s.project
		cmd.Env = env
		cmd.Stdin = strings.NewReader("")
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}
	// The control: a sync's check of the same parent says one error, its outcome as info.
	out, code := run("@dev", "--sync", "--yes")
	if n := strings.Count(out, "devopsy: error: "); code == 0 || n != 1 || !strings.Contains(out, "lacks what this needs (release-inherit)") || !strings.Contains(out, "devopsy: could not check @devopsy@one:prod (") {
		t.Fatalf("the control: a sync whose parent's check refuses (%d) says %d errors, want 1 and its outcome as info:\n%s", code, n, out)
	}
	out, code = run("@dev", "--inherit")
	if code == 0 || !strings.Contains(out, "lacks what this needs (release-inherit)") || !strings.Contains(out, "could not check @devopsy@one:prod (") {
		t.Fatalf("--inherit whose parent's check refuses (%d), not the refusal this test is for:\n%s", code, out)
	}
	if n := strings.Count(out, "devopsy: error: "); n != 1 {
		t.Errorf("--inherit whose parent's check refuses says %d errors, want 1, the check's own, as a sync does:\n%s", n, out)
	}
}
