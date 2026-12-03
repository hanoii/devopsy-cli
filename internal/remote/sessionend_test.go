package remote

import (
	"bytes"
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

// sessionEndSSH is a fake ssh that runs the session's script as the server would, as one
// process (TestSSHNoInterrupt's), set as DEVOPSY_SSH_COMMAND.
func sessionEndSSH(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"exec $s\"\n")
	if err := os.Chmod(filepath.Join(bin, "fakessh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVOPSY_SSH_COMMAND", filepath.Join(bin, "fakessh"))
}

// Bug (review round 4): OutputWait is cmd.WaitDelay for every NoInterrupt session, not only
// after its cancel, so a session that ends on its own while devopsy's writer is behind (a
// terminal over a slow link or paused with Ctrl-S, devopsy's output piped to a slow reader)
// loses what its pipe still holds OutputWait after ssh's exit, and its exit 0 becomes
// exec.ErrWaitDelay, returned as 1: a watched activation that went live, a sync's holder that
// finished, said failed, their last lines gone.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND (t.Setenv).
func TestSSHNoInterruptKeepsTheOutputOfAnEndOfItsOwn(t *testing.T) {
	sessionEndSSH(t)
	const size = 256 << 10
	var out bytes.Buffer
	// devopsy's own writer, behind: each write takes 150 ms, so the pipe still holds two or
	// more of them once ssh has written its last byte and exited.
	slow := writerFunc(func(p []byte) (int, error) {
		time.Sleep(150 * time.Millisecond)
		return out.Write(p)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	code, err := Call{Target: &Target{Host: "h"}, Script: "head -c " + strconv.Itoa(size) + " /dev/zero", Stdin: strings.NewReader(""),
		Stdout: slow, Stderr: io.Discard, NoInterrupt: true}.Run(ctx)
	if code != 0 || err != nil || out.Len() != size {
		t.Errorf("a session that ended on its own, its output behind: %d %v, %d of its %d bytes", code, err, out.Len(), size)
	}
}

// Bug (review round 4): Interrupts.near measures InterruptGrace from Run's return, which comes
// up to OutputWait (as long as InterruptGrace) after ssh's exit when something else holds the
// session's output. A Steered session through an operator's own ControlPath (the docs' case
// for the 130) is a mux client: the group's Ctrl-C ends it 255 a few milliseconds after
// devopsy took the interrupt, its master holds its output until the server's command ends, so
// Run returns OutputWait later, the interrupt is then past InterruptGrace, and the 255 reads as
// a connection lost: a sync's holder or a watched activation interrupted says the connection
// was lost.
//
// The session here takes its interrupt just before its 255, and leaves a process holding its
// output, as a master does.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND (t.Setenv).
func TestSSHSteeredInterruptJustBeforeA255HeldOutput(t *testing.T) {
	sessionEndSSH(t)
	holder := filepath.Join(t.TempDir(), "holder")
	defer func() {
		if pid, err := strconv.Atoi(strings.TrimSpace(readFile(holder))); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}()
	interrupts := NewInterrupts()
	interrupts.Took()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	code, err := Call{Target: &Target{Host: "h"}, Script: "sleep 3600 & echo $! >" + Quote(holder) + "; exit 255", Stdin: strings.NewReader(""),
		Stdout: io.Discard, Stderr: io.Discard, Steered: true, Interrupted: interrupts}.Run(ctx)
	if code != InterruptedExit || err != nil {
		t.Errorf("a session that ended 255 right after its caller's interrupt, its output held: %d %v, want %d", code, err, InterruptedExit)
	}
}
