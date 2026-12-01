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

// Review round 4 (opus4i). Bug: past its gate, an interrupted gated session says
// "interrupted" twice, as its message and again as a detail under it:
//
//	devopsy: error: interrupted
//	devopsy: | the destroy may have stopped halfway there
//	devopsy: | interrupted
//
// gatedSession's report.Failure carries errInterrupted as its Err, which SayErr says as the
// cause after the details. Every gatedSession caller says it so past its gate (the inherit
// write, --vars set and unset, --destroy, --releases remove, --snapshots import), seen on a
// real server for each. Fails on this branch.
func TestReviewOpus4iInterruptPastTheGateSaysInterruptedOnce(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	config := filepath.Join(s.dot, "config.yaml")
	write(t, config, strings.Replace(readString(config), "  release: deploy\n", "  release: deploy\n  destroy: teardown\n", 1), 0o644)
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
	if code := cmd.ProcessState.ExitCode(); code != 130 || strings.Count(out, "interrupted") != 1 {
		t.Errorf("Ctrl-C in a destroy's step (exit %d), want 130 and \"interrupted\" said once:\n%s", code, out)
	}
}

// Review round 4 (opus4i). Bug: a gated session lost before its gate opened (ssh's 255, a
// host that refused the connection included) says what it may have left past the gate, though
// its gate never sent anything and so its script changed nothing: --vars set to a host that
// refused the connection says "the values may be saved there or not" (seen on a real server;
// main said ssh's line alone). gatedSession knows the gate never opened (GateOpened), as its
// interrupt does. Fails on this branch.
func TestReviewOpus4iLostBeforeTheGateSaysNothingChanged(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	refused := filepath.Join(t.TempDir(), "ssh")
	write(t, refused, "#!/bin/sh\necho 'ssh: connect to host vm1 port 22: Connection refused' >&2\nexit 255\n", 0o755)
	out, code := s.run([]string{"DEVOPSY_SSH_COMMAND=" + refused, "EXTRA=x"}, "@prod", "--vars", "set", "EXTRA")
	if code != 255 || !strings.Contains(out, "nothing changed") {
		t.Errorf("--vars set to a host that refused the connection (%d), want 255 and nothing changed:\n%s", code, out)
	}
}

// Review round 4 (opus4i). Bug: gatedSession tells its caller whether an error of the
// server's reached the operator (said, for sessionFailed), and only the inherit write uses it:
// --vars set, --vars unset, --destroy, --releases remove and --snapshots import drop it and
// return the script's code alone, so a script failing in its shell (no word of devopsy's
// there) ends the command with no error of devopsy's, sh's own line alone. Seen on a real
// server for --vars set: "sh: 89: cannot create .../shared/.env.tmp: Permission denied", exit
// 1, nothing else. Skipped as root, which writes into a read-only directory. Fails on this
// branch.
func TestReviewOpus4iVarsSetFailingInItsShellSaysAnError(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	s := newSyncSetup(t)
	s.releaseProd(nil)
	shared := filepath.Join(s.root, "shop", "prod", "shared")
	if err := os.Chmod(shared, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shared, 0o755) })
	out, code := s.run([]string{"EXTRA=x"}, "@prod", "--vars", "set", "EXTRA")
	if code == 0 {
		t.Fatalf("--vars set went through with shared/ read-only:\n%s", out)
	}
	if !strings.Contains(out, "devopsy: error: ") {
		t.Errorf("--vars set failing in its shell (%d) says no error of devopsy's:\n%s", code, out)
	}
}
