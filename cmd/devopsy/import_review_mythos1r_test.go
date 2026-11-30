package main

import (
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// Review round 1 (mythos1r), bug: an import on a target interrupted while it updates the util
// image for its tar's check (the image over a week old, checkImportTar's ensureUtilImage) said
// "interrupted" and exited 1. b6d007d made that site's exit failErr's, 130 for an interrupt,
// and ImportScript reads any status above 128 as its devopsy killed outright (killedSays): the
// operator now also reads "its devopsy on the server was killed (130) before its first write",
// of a devopsy that ended on its own and said why. The signal is the watcher's (a session
// gone), sent to the server's devopsy alone, as the script's trap does.
func TestReviewMythos1rInterruptedImportIsNotCalledKilled(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	// The fake's build holds until <wait>.go, having said who runs it.
	hold := `  "build "*)
    if [ -n "${FAKE_BUILD_WAIT:-}" ]; then echo "$PPID" >"$FAKE_BUILD_WAIT.pid"; mv "$FAKE_BUILD_WAIT.pid" "$FAKE_BUILD_WAIT"; n=0; while [ ! -e "$FAKE_BUILD_WAIT.go" ] && [ $n -lt 200 ]; do sleep 0.1; n=$((n + 1)); done; fi
`
	if !strings.Contains(syncFakeDocker, "  \"build \"*)\n") {
		t.Fatal("the fake docker has no build case to hold")
	}
	s.fake("docker", strings.Replace(syncFakeDocker, "  \"build \"*)\n", hold, 1))
	wait := filepath.Join(s.tmp, "build")
	cmd, errs := s.start([]string{"FAKE_UTIL_CREATED=2020-01-01T00:00:00Z", "FAKE_BUILD_WAIT=" + wait},
		tarOf(t, map[string]string{"storage/file.txt": "imported\n"}), "@prod", "--import", "app", "--yes")
	waitFile(t, wait, "the util image's update", startWait, errs.String)
	pid, err := strconv.Atoi(strings.TrimSpace(readString(wait)))
	if err != nil {
		t.Fatalf("the build's parent: %v", err)
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatalf("the server's devopsy (%d): %v", pid, err)
	}
	_ = s.wait(cmd, errs, "an import interrupted in its util image's update")
	out := errs.String()
	if !strings.Contains(out, "devopsy: error: interrupted") {
		t.Fatalf("the import was not interrupted where this test means it (%d):\n%s", cmd.ProcessState.ExitCode(), out)
	}
	if strings.Contains(out, "was killed") {
		t.Errorf("an import that ended on its own, saying it was interrupted, is said to have been killed (%d):\n%s", cmd.ProcessState.ExitCode(), out)
	}
	if s.mark() != nil || fileExists(s.imported) {
		t.Errorf("the interrupted import left a mark %+v or imported", s.mark())
	}
}
