package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// silenceLine is the start of the line a runner says of its sessions silent, from (each as
// typed), up to its time: the test finds it by silenceSays' own words.
func silenceLine(from ...string) string {
	return report.Line(report.InfoLevel, strings.TrimSuffix(silenceSays(from, 0), report.Took(0)))
}

// waitSaid waits until out holds the line that starts with prefix, up to startWait, and
// returns it whole.
func waitSaid(t *testing.T, out func() string, prefix, what string) string {
	t.Helper()
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		text := out()
		if i := strings.Index(text, prefix); i >= 0 {
			if line, _, ok := strings.Cut(text[i:], "\n"); ok {
				return line
			}
		}
		if time.Since(start) > startWait {
			t.Fatalf("%s never said:\n%s", what, text)
		}
	}
}

// A release whose run step says nothing past its switch for SilenceBeats (one second a beat)
// says that nothing came from its environment, named as typed, and goes on to its end. The
// line is the screen's only: the session's log holds devopsy's lines said after it, never it.
func TestReleaseSilenceSaid(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	hold := filepath.Join(t.TempDir(), "hold")
	cmd, out := s.start([]string{remote.HeartbeatEveryEnv + "=1", "FAKE_DEPLOY_WAIT=" + hold}, nil, "@prod", "--release")
	line := waitSaid(t, out.String, silenceLine("prod"), "the silence of the run step")
	write(t, hold+".go", "", 0o644)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the release after its silence: %v\n%s", err, out)
	}
	id := strings.TrimPrefix(s.current("prod"), "releases/")
	log := readString(filepath.Join(s.root, "shop", "prod", "releases", id, remote.LogFile))
	if !strings.Contains(log, report.Line(report.InfoLevel, "release exited 0")) || strings.Contains(log, line) {
		t.Errorf("the session's log, said %q:\n%s", line, log)
	}
}

// A sync silent through its copy for SilenceBeats (one second a beat) says it once for both
// sessions, the child's as typed, then the parent's as resolved, in the order they opened, and
// goes on to its end.
func TestSyncSilenceSaidOnce(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.labels("FAKE_APP=mnt+own")
	hold := filepath.Join(t.TempDir(), "hold")
	cmd, out := s.start([]string{remote.HeartbeatEveryEnv + "=1", "FAKE_SLOW_RSYNC=" + hold}, nil, "@dev", "--sync", "--yes")
	both := silenceLine("dev", "devopsy@one:prod")
	waitSaid(t, out.String, both, "the silence of the copy")
	write(t, hold+".go", "", 0o644)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the sync after its silence: %v\n%s", err, out)
	}
	head, _, _ := strings.Cut(silenceLine("x"), "@x")
	if n := strings.Count(out.String(), head); n != 1 {
		t.Errorf("the sync said its silence %d times:\n%s", n, out)
	}
}

// A runner's interrupt stops its clock before the runner gets it: nothing is said of a
// silence once the interrupt's own lines take over. It reads as taken once the runner took it.
func TestInterruptsStopTheClockFirst(t *testing.T) {
	t.Parallel()
	in := make(chan os.Signal, 1)
	done := make(chan struct{})
	defer close(done)
	stopping, release := make(chan struct{}), make(chan struct{})
	out, taken := relayInterrupts(in, done, func() {
		close(stopping)
		<-release
	})
	in <- os.Interrupt
	<-stopping
	select {
	case <-out:
		t.Fatal("the interrupt was passed on before the clock stopped")
	default:
	}
	if taken.Taken() {
		t.Fatal("the interrupt read as taken before the clock stopped")
	}
	close(release)
	if sig := <-out; sig != os.Interrupt {
		t.Errorf("the interrupt passed on as %v", sig)
	}
	for start := time.Now(); !taken.Taken(); time.Sleep(time.Millisecond) {
		if time.Since(start) > time.Minute {
			t.Fatal("the interrupt passed on never read as taken")
		}
	}
}
