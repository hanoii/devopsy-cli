package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Not a bug, a promise no test held (review round 3, mythos3i): past its gate (the script
// holds its locks and took the operator's go), an interrupt of a gated session says
// "interrupted" alone and ends 130, never that nothing was removed: the removal is under way
// on the server (gatedSession, remote.Call's GateOpened). Only the wait before the gate was
// tested, through the sync's write; were GateOpened never set, a --destroy cut in its destroy
// step would say "nothing removed" of an environment being taken down.
func TestDestroyInterruptedPastItsGateNeverSaysNothingRemoved(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	config := filepath.Join(s.dot, "config.yaml")
	write(t, config, strings.Replace(readString(config), "  release: deploy\n", "  release: deploy\n  destroy: teardown\n", 1), 0o644)
	// The destroy step says where it is (its pid), then waits while hold is there.
	tmp := t.TempDir()
	in, hold := filepath.Join(tmp, "in"), filepath.Join(tmp, "hold")
	write(t, hold, "", 0o644)
	write(t, filepath.Join(s.dot, "commands", "teardown"), "#!/bin/sh\necho $$ > \"$FAKE_IN_TEARDOWN.tmp\" && mv \"$FAKE_IN_TEARDOWN.tmp\" \"$FAKE_IN_TEARDOWN\"\nwhile [ -e \"$FAKE_HOLD_TEARDOWN\" ]; do sleep 0.1; done\n", 0o755)
	s.releaseProd(nil)
	cmd := exec.Command(binary, "@prod", "--destroy", "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_IN_TEARDOWN="+in, "FAKE_HOLD_TEARDOWN="+hold)
	cmd.Stdin = strings.NewReader("")
	var errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &errs, &errs
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Whatever the cut session left running ends with its step, before the test's directories go.
	defer func() {
		pid, _ := strconv.Atoi(strings.TrimSpace(readString(in)))
		os.Remove(hold)
		for start := time.Now(); pid > 0 && syscall.Kill(pid, 0) == nil && time.Since(start) < startWait; time.Sleep(50 * time.Millisecond) {
		}
		time.Sleep(200 * time.Millisecond)
	}()
	for start := time.Now(); !fileExists(in); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("the destroy never reached its step")
		}
	}
	_ = cmd.Process.Signal(syscall.SIGINT)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("devopsy did not end on Ctrl-C past its gate")
	}
	out := errs.String()
	if code := cmd.ProcessState.ExitCode(); code != 130 || !strings.Contains(out, "devopsy: error: interrupted\n") {
		t.Errorf("Ctrl-C in a destroy's step (exit %d, -1 is killed by the signal), want 130 and \"interrupted\" alone:\n%s", code, out)
	}
	if strings.Contains(out, "nothing removed") {
		t.Errorf("Ctrl-C in a destroy's step says nothing was removed, with the destroy under way:\n%s", out)
	}
}
