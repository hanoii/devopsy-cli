package remote

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

// A NoInterrupt session that ends on its own while devopsy's writer is behind (a terminal over
// a slow link or paused with Ctrl-S, a slow reader of devopsy's output) keeps all its output
// and its exit: a write under way is never silence.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND (t.Setenv).
func TestDrainKeepsWhatASlowWriterHasYetToTake(t *testing.T) {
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

// A NoInterrupt or Steered session whose output another process holds a little past its
// ssh's end, silent (a ProxyCommand or a ProxyJump's ssh -W, which inherit the ignored HUP and
// end round trips after ssh, a ControlMaster), ends with its ssh's exit and its output, no
// error.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND (t.Setenv).
func TestDrainEndsWhatAnotherProcessHolds(t *testing.T) {
	sessionEndSSH(t)
	for _, steered := range []bool{false, true} {
		var out bytes.Buffer
		ctx, cancel := context.WithCancel(context.Background())
		code, err := Call{Target: &Target{Host: "h"}, Script: "sleep 0.6 & echo went", Stdin: strings.NewReader(""),
			Stdout: &out, Stderr: io.Discard, NoInterrupt: true, Steered: steered}.Run(ctx)
		cancel()
		if code != 0 || err != nil || out.String() != "went\n" {
			t.Errorf("Steered %v: a session that exited 0, its output held past OutputWait: %d %v %q", steered, code, err, out.String())
		}
	}
}
