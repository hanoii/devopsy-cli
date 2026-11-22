package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A devopsy running a data hook ends within writersWait of its SIGTERM, whatever the hook
// does with the signal: endWriters gives a sync's import that long before it kills it
// outright, and a devopsy killed there ends nothing of its hook's and restores nothing.
//
// BUG (review of 403bc70): a hook that ignores SIGTERM has hookGrace as cmd.WaitDelay, which
// kills its leader alone, and what is left of its group then gets a second SIGTERM and a
// second hookGrace from `ending` (runDataHook), 20 s in all, past writersWait (15 s): before
// 403bc70 the leftovers got their SIGTERM and runDataHook returned, 10 s in all.
func TestHookEndsWithinWritersWait(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc: a group's zombies count, which is not what this checks")
	}
	s := newImportSetup(t)
	ready := filepath.Join(s.tmp, "ready")
	write(t, filepath.Join(s.dot, "capabilities", "data", "export"), "#!/bin/sh\ntrap '' TERM\necho $$ >"+ready+".tmp\nmv "+ready+".tmp "+ready+"\nsleep 120\n", 0o755)
	cmd := exec.Command(binary, "--export", "db")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.syncSetup.env...), "FAKE_DB=stream")
	var errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = io.Discard, &errs
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		if pgid, err := strconv.Atoi(strings.TrimSpace(readString(ready))); err == nil {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
	})
	waitFile(t, ready, "the hook", startWait, errs.String)
	begin := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(writersWait + hookGrace + 10*time.Second):
		t.Fatalf("devopsy never ended:\n%s", errs.String())
	}
	if took := time.Since(begin); took > writersWait {
		t.Errorf("devopsy ended %s after its SIGTERM, past writersWait (%s), when endWriters has killed it:\n%s", took.Round(time.Millisecond), writersWait, errs.String())
	}
}
