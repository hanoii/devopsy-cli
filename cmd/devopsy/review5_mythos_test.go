package main

import (
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// A quiet ask of the door whose failure has a plain way on (cloneDirReady, --mnt-ready) says an
// error line only when it fails: an ask that goes on (the directory made plain, nil returned) says
// the door's error line as a warning, only its level's tag changed, since an error means the
// command fails and anything that goes on is a warning (report.Logger.Settle).
//
// Review round 5, a bug (round 4's fix c0e2e97 gone wrong): the door, asked by a user sudo lets
// through and its config does not have, says "refused: <user> is not a project user here", an
// error line it proves, and exits 1 (refuseSettings, doorNotHere), which the client takes for a
// server with no door and goes on the plain way. Since c0e2e97 a quiet ask passed on all it held
// whenever the exit is not the door's refusal, so that proven error line was said as this
// devopsy's own error, proven with the session's token, by a command that then goes on and exits
// 0: the operator read an error no command failed with, and its session counted one (ErrorSeen).
//
// Not parallel: it sets PATH and report's default logger.
func TestReview5AQuietAskThatGoesOnSaysNoError(t *testing.T) {
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this machine's Docker socket is writable: every user here reaches Docker")
	}
	bin, dir := t.TempDir(), t.TempDir()
	write(t, filepath.Join(bin, "said"), "devopsy: error: refused: bob is not a project user here\n", 0o644)
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\n"+doorSays(filepath.Join(bin, "said"))+"exit 1\n", 0o755)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	old := report.Default()
	defer report.SetDefault(old)
	var said strings.Builder
	report.SetDefault(report.New(&said, false, 0))
	into := filepath.Join(dir, "clone")
	if err := cloneDirReady(into); err != nil || !fileExists(into) {
		t.Fatalf("an ask no door refused did not go on the plain way (%v):\n%s", err, said.String())
	}
	if want := "devopsy: warning: refused: bob is not a project user here\n"; said.String() != want {
		t.Errorf("the ask went on and said:\n%s\nwant:\n%s", said.String(), want)
	}
}

// A release step runs whatever the server's temp directory takes: the session's token handed to
// it is what proves the lines of the devopsy it calls, never what lets the step run. On Linux the
// token goes in a memory file (memProof), which no temp directory holds; elsewhere, with no temp
// directory to hold it, the step runs without it, said in one warning.
//
// Review round 5, a bug (new with the branch's handProof, on every release step since c4c2bbb's
// --run-step): the token went to a project's file in an unlinked file made under TMPDIR, and a
// failure to make or write it was the command's own failure, so on a server whose temp directory
// takes no file (a full disk, a TMPDIR gone) every release step, a rollback's and a restart's
// among them, and every project command failed before they ran.
func TestReview5AStepRunsWhateverTheTempDirectoryTakes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	step := []string{remote.RunStepFlag, remote.SayFlag, "info", "the step ran"}
	const ran = "devopsy: the step ran\n"
	// The premise: with a temp directory, the step runs, its --say the project's own words.
	out, code := runDevopsy(t, dir, []string{report.ProofEnv + "=" + proofToken, "TMPDIR=" + t.TempDir()}, step...)
	if code != 0 || out != ran {
		t.Fatalf("a step with a temp directory (%d): %q", code, out)
	}
	out, code = runDevopsy(t, dir, []string{report.ProofEnv + "=" + proofToken, "TMPDIR=" + filepath.Join(t.TempDir(), "gone")}, step...)
	warned := strings.Contains(readProven([]byte(out), proofToken), "devopsy: warning: the session's token was not handed to this command")
	if code != 0 || !strings.HasSuffix(out, ran) || warned != (runtime.GOOS != "linux") {
		t.Errorf("a step with no temp directory (%d, warned %v): %q", code, warned, readProven([]byte(out), proofToken))
	}
}
