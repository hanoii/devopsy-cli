package main

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// A vet's run ends with the vet, within its bound: a process it left behind in a session of its
// own, outside the group the door ends, still holding the vet's stdout and stderr, keeps the
// door neither past the vet's exit nor past the bound, and the vet's own exit is its verdict.
//
// Review round 3, a bug while this fails: runSaid waits for c.Wait, which waits for the pipes'
// end, with no WaitDelay, so the door waits for the stray, however long it lives, holding the
// start locks and the project's generation meanwhile (another project's moved domain then
// waits on it), and says W0012 for a vet that allowed.
func TestDoorVetEndsThoughAStrayHoldsItsOutput(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("no setsid here")
	}
	dir := t.TempDir()
	vet, stray := filepath.Join(dir, "vet"), filepath.Join(dir, "stray")
	write(t, vet, "#!/bin/sh\ncat >/dev/null\nsetsid sleep 30 &\necho $! >"+stray+".new\nmv "+stray+".new "+stray+"\nexit 0\n", 0o755)
	var said bytes.Buffer
	side := vetSide(t, &said)
	side.vetWait = 2 * time.Second
	code := make(chan int, 1)
	go func() { code <- side.vet(remote.DoorVet{Prefix: "vetted.", Command: vet}, nil) }()
	end := func() {
		if pid, _ := strconv.Atoi(strings.TrimSpace(readString(stray))); pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	select {
	case got := <-code:
		end()
		if got != 0 {
			t.Errorf("a vet that allowed, a stray of its own left behind: exit %d, said:\n%s", got, said.String())
		}
	case <-time.After(10 * time.Second):
		end()
		t.Errorf("the door still waits 10 seconds after its vet exited, past its bound of 2, for a stray holding the vet's output; exit %d once the stray was killed", <-code)
	}
}
