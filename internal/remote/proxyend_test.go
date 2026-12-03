package remote

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
)

// Bug (review round 4): a NoInterrupt session's ssh hands its ignored INT, TERM and HUP on to
// its ProxyCommand (a ProxyJump's ssh -W, which keeps them as ssh does), so the SIGHUP ssh ends
// its proxy with at its own exit no longer does: the proxy ends once its own connection has
// closed, round trips to the hop later, holding the session's stderr until then. On OpenSSH
// 10.0 that is about two round trips (285 ms past ssh's exit with 70 ms each way, none with
// SIGHUP left alone), and past OutputWait the session's exit 0 comes back as
// exec.ErrWaitDelay, returned as 1 with "exec: WaitDelay expired before I/O complete": through
// a jump host some 125 ms away, every gated session, upload, forward, activation, sync and
// import that went through is said to have failed, its output all there.
//
// The session here exits 0 and leaves a process holding its output a little past OutputWait,
// as that proxy does.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND (t.Setenv).
func TestSSHNoInterruptEndsAsItsSSHDidWithItsOutputStillHeld(t *testing.T) {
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
