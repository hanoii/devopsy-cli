package remote

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A session devopsy ends itself (NoInterrupt) returns at once on its cancel, never after
// SSHKillDelay, whatever still holds its ssh's output: the cancel is SIGKILL, so nothing more
// comes from that ssh.
//
// BUG (review round 3): Run still waits SSHKillDelay for the output's end after the kill. A
// ControlMaster holds a mux client's output until the session's command ends on the server
// (seen on OpenSSH 10.0p2: a killed mux client's stdout stays open for as long as a command
// that does not read its stdin runs), and so does the ssh -W of a ProxyJump still connecting
// to its target, so with the sharing --ssh-config suggests, a Ctrl-C in a gated session
// waiting for its lock, or in the upload, is silent for SSHKillDelay again. TestSSHNoInterrupt's
// ssh is one process, which hides it.
//
// The ssh here leaves a process holding its output, as a mux client's master does.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND (t.Setenv) and SSHKillDelay.
func TestSSHNoInterruptCancelNeverWaitsOnItsOutput(t *testing.T) {
	bin := t.TempDir()
	holder := filepath.Join(bin, "holder")
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nsleep 3600 &\necho $! >"+Quote(holder)+"\necho running\nexec sleep 3600\n")
	if err := os.Chmod(filepath.Join(bin, "fakessh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVOPSY_SSH_COMMAND", filepath.Join(bin, "fakessh"))
	old := SSHKillDelay
	SSHKillDelay = time.Hour
	t.Cleanup(func() { SSHKillDelay = old })
	let := func() {
		if pid, err := strconv.Atoi(strings.TrimSpace(readFile(holder))); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	defer let()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		// Cancelled once it runs: its first line.
		code, _ := Call{Target: &Target{Host: "h"}, Script: "true", Stdin: strings.NewReader(""), Stdout: writerFunc(func(p []byte) (int, error) {
			cancel()
			return len(p), nil
		}), Stderr: io.Discard, NoInterrupt: true}.Run(ctx)
		done <- code
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Errorf("cancelled, its ssh killed, the session still waits for its output's end, which another process holds")
		// The holder gone, its output ends, and Run with it.
		let()
		<-done
	}
}
