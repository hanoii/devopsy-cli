package main

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Review mythos4r: d0c309b says every interrupt exits 130, and one still exits 1: an import
// interrupted during its write (run.failed(interrupted(ctx, err)), which ends on 1 whatever
// its cause), saying "interrupted" as the others do. Without a target, where a Ctrl-C still
// reaches the write (on one, SIGINT is ignored from the first write on, and a SIGTERM takes the
// same path).
func TestReviewMythos4rImportInterruptedInItsWriteExits130(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	wait := filepath.Join(s.tmp, "hook")
	cmd, errs := s.start([]string{"FAKE_HOOK_WAIT=" + wait, "FAKE_DB=stream"}, []byte("rows\n"), "--import", "db", "--yes")
	waitFile(t, wait, "the import's hook", startWait, errs.String)
	_ = cmd.Process.Signal(syscall.SIGINT)
	// As the tests beside it: the signal's delivery shows in nothing but what follows.
	time.Sleep(300 * time.Millisecond)
	write(t, wait+".go", "", 0o644)
	_ = s.wait(cmd, errs, "an import interrupted during its write")
	if !strings.Contains(errs.String(), "interrupted") {
		t.Fatalf("the import was not interrupted where this test means it (%d):\n%s", cmd.ProcessState.ExitCode(), errs)
	}
	if code := cmd.ProcessState.ExitCode(); code != 130 {
		t.Errorf("an import interrupted during its write exits %d, not 130:\n%s", code, errs)
	}
}
