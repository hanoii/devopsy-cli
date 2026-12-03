package remote

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestLineMarker checks what goes through from a session's streams:
// everything but the marker line, partial lines held only while they can
// still become it, the rest handed over once whichever stream it came
// on, and nothing after it with Cut.
func TestLineMarker(t *testing.T) {
	t.Parallel()
	marker := SyncMarker
	for name, c := range map[string]struct {
		writes []string
		cut    bool
		out    string
		base   string
	}{
		"one write": {
			writes: []string{"before\n" + marker + "/srv/app/dev\nafter\n"},
			out:    "before\nafter\n", base: "/srv/app/dev",
		},
		"split across writes": {
			writes: []string{"devopsy: pausing app\n" + marker[:9], marker[9:] + "/home/devopsy/app/dev\n", "deploy output\n"},
			out:    "devopsy: pausing app\ndeploy output\n", base: "/home/devopsy/app/dev",
		},
		"byte by byte": {
			writes: strings.Split("x\n"+marker+"/b\ny\n", ""),
			out:    "x\ny\n", base: "/b",
		},
		"carriage return": {
			writes: []string{marker + "/b\r\nrest"},
			out:    "rest", base: "/b",
		},
		"progress line passes through": {
			writes: []string{"copying 1/3", " 2/3", "\n" + marker + "/b\n"},
			out:    "copying 1/3 2/3\n", base: "/b",
		},
		"a line that starts like the marker": {
			writes: []string{"devopsy: ready", " for lunch\n" + marker + "/b\n"},
			out:    "devopsy: ready for lunch\n", base: "/b",
		},
		"marker only once": {
			writes: []string{marker + "/b\n" + marker + "/c\n"},
			out:    marker + "/c\n", base: "/b",
		},
		// A terminal's escape left without a newline (compose's build at
		// a pseudo-terminal ends showing the cursor again, \e[?25h)
		// starts the marker's line: the marker is found, the escape goes
		// through.
		"after a terminal's escape": {
			writes: []string{"Built 0.9s\r\n\x1b[?25h" + marker + "/b\nafter\n"},
			out:    "Built 0.9s\r\n\x1b[?25hafter\n", base: "/b",
		},
		"after a terminal's escape, split": {
			writes: []string{"Built\r\n\x1b[?2", "5h\x1b[0m" + marker[:5], marker[5:] + "/b\n"},
			out:    "Built\r\n\x1b[?25h\x1b[0m", base: "/b",
		},
		"no marker": {
			writes: []string{"just output\n", "tail"},
			out:    "just output\ntail",
		},
		"cut": {
			writes: []string{"before\npart", "ial\n" + marker + "/b\nafter\n", "more"},
			cut:    true, out: "before\npartial\n", base: "/b",
		},
	} {
		var buf bytes.Buffer
		var base string
		m := &LineMarker{Prefix: marker, Cut: c.cut, Found: func(rest string) { base += rest }}
		mw := m.Writer(&buf)
		for _, w := range c.writes {
			if n, err := mw.Write([]byte(w)); err != nil || n != len(w) {
				t.Fatalf("%s: Write(%q) = %d, %v", name, w, n, err)
			}
		}
		mw.Flush()
		if buf.String() != c.out {
			t.Errorf("%s: output %q, want %q", name, buf.String(), c.out)
		}
		if base != c.base {
			t.Errorf("%s: base %q, want %q", name, base, c.base)
		}
	}

	// Two streams: found on stderr, stdout's later marker-like line
	// passes.
	var out, errOut bytes.Buffer
	found := 0
	m := &LineMarker{Prefix: marker, Found: func(string) { found++ }}
	o, e := m.Writer(&out), m.Writer(&errOut)
	_, _ = e.Write([]byte("x\n" + marker + "/b\n"))
	_, _ = o.Write([]byte(marker + "/c\n"))
	if found != 1 || errOut.String() != "x\n" || out.String() != marker+"/c\n" {
		t.Errorf("two streams: found %d, stderr %q, stdout %q", found, errOut.String(), out.String())
	}
}

// A line one stream held while the marker came on the other goes before
// that stream's next bytes.
func TestLineMarkerHeld(t *testing.T) {
	t.Parallel()
	var out, errOut bytes.Buffer
	m := &LineMarker{Prefix: SyncMarker}
	o, e := m.Writer(&out), m.Writer(&errOut)
	_, _ = o.Write([]byte("devopsy: "))
	_, _ = e.Write([]byte(SyncMarker + "/b\n"))
	_, _ = o.Write([]byte("restoring\n"))
	if out.String() != "devopsy: restoring\n" {
		t.Errorf("held line: %q", out.String())
	}
}

// Only a logged session filters SwitchMarker (and logs LogAnchor where it
// was): any other is a plain passthrough, a shell's typing and an
// export's data untouched.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND (t.Setenv).
func TestSSHSwitchMarker(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"$s\"\n")
	if err := os.Chmod(filepath.Join(bin, "fakessh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVOPSY_SSH_COMMAND", filepath.Join(bin, "fakessh"))
	tg := &Target{Host: "h"}
	// One stream, as activations print: on two, the order is a race.
	script := "exec 1>&2; echo before; echo " + SwitchMarker + " t1; echo after"
	var out, log bytes.Buffer
	if _, err := (Call{Target: tg, Script: script, Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), SwitchMarker) {
		t.Errorf("unlogged session filtered: %q", out.String())
	}
	out.Reset()
	if _, err := (Call{Target: tg, Script: script, Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out, Log: &log}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), SwitchMarker) || !strings.Contains(out.String(), "after") {
		t.Errorf("logged session's output: %q", out.String())
	}
	if l := log.String(); !strings.Contains(l, "before\n"+LogAnchor+" t1\n") || strings.Contains(l, "after") {
		t.Errorf("logged session's log: %q", l)
	}
}

// An ssh killed by a signal devopsy did not send reads as ssh's own lost
// connection (255), through DEVOPSY_SSH_COMMAND too: what explains a lost
// connection explains it.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND (t.Setenv).
func TestSSHKilled(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nkill -9 $$\n")
	if err := os.Chmod(filepath.Join(bin, "fakessh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVOPSY_SSH_COMMAND", filepath.Join(bin, "fakessh")+" -o X=1")
	code, err := Call{Target: &Target{Host: "h"}, Script: "true", Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard}.Run(context.Background())
	if err != nil || code != 255 {
		t.Errorf("ssh killed: %d %v", code, err)
	}
}

// A session devopsy ends itself (NoInterrupt) outlives a SIGINT, SIGTERM or SIGHUP to its ssh,
// which a signal to the whole group sends it beside devopsy, through DEVOPSY_SSH_COMMAND too;
// any other session's ssh ends on SIGTERM. Its context's cancel still ends it at once, never
// after SSHKillDelay, and a session that exits 0 past its cancel returns its own 0, no error.
// It shares a connection a ControlMaster has up but never starts one, a Steered one never
// shares; one that ends 255 waits for its caller's interrupt, up to InterruptGrace.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND (t.Setenv), SSHKillDelay and InterruptGrace.
func TestSSHNoInterrupt(t *testing.T) {
	bin := t.TempDir()
	argsFile := filepath.Join(bin, "args")
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\necho \"$*\" >"+Quote(argsFile)+"\nfor a; do s=$a; done\nexec sh -c \"$s\"\n")
	if err := os.Chmod(filepath.Join(bin, "fakessh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVOPSY_SSH_COMMAND", filepath.Join(bin, "fakessh")+" -o X=1")
	tg := &Target{Host: "h"}
	signalled := "kill -INT $$; kill -TERM $$; kill -HUP $$; echo outlived"
	for _, noInterrupt := range []bool{true, false} {
		var out bytes.Buffer
		code, err := Call{Target: tg, Script: signalled, Stdin: strings.NewReader(""), Stdout: &out, Stderr: io.Discard, NoInterrupt: noInterrupt}.Run(context.Background())
		outlived := err == nil && code == 0 && strings.Contains(out.String(), "outlived")
		if outlived != noInterrupt {
			t.Errorf("NoInterrupt %v: the signals to its ssh, %d %v %q", noInterrupt, code, err, out.String())
		}
	}
	for _, c := range []struct {
		call        Call
		want, never string
	}{
		{Call{}, "", "Control"},
		{Call{NoInterrupt: true}, "-o ControlMaster=no ", "ControlPath"},
		{Call{NoInterrupt: true, Steered: true}, "-o ControlPath=none ", "ControlMaster"},
	} {
		c.call.Target, c.call.Script, c.call.Stdin, c.call.Stdout, c.call.Stderr = tg, "true", strings.NewReader(""), io.Discard, io.Discard
		if _, err := c.call.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := readFile(argsFile); !strings.Contains(got, c.want) || strings.Contains(got, c.never) {
			t.Errorf("NoInterrupt %v, Steered %v: ssh %s", c.call.NoInterrupt, c.call.Steered, got)
		}
	}
	oldGrace := InterruptGrace
	InterruptGrace = time.Hour
	t.Cleanup(func() { InterruptGrace = oldGrace })
	interrupted := make(chan struct{})
	var took atomic.Bool
	time.AfterFunc(100*time.Millisecond, func() { took.Store(true); close(interrupted) })
	if code, err := (Call{Target: tg, Script: "exit 255", Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard, NoInterrupt: true, Interrupted: interrupted}).Run(context.Background()); code != 255 || err != nil || !took.Load() {
		t.Errorf("a lost session: %d %v, returned before its caller's interrupt: %v", code, err, !took.Load())
	}
	InterruptGrace = 10 * time.Millisecond
	if code, err := (Call{Target: tg, Script: "exit 255", Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard, NoInterrupt: true}).Run(context.Background()); code != 255 || err != nil {
		t.Errorf("a lost session, no interrupt: %d %v", code, err)
	}
	old := SSHKillDelay
	SSHKillDelay = time.Hour
	t.Cleanup(func() { SSHKillDelay = old })
	for script, want := range map[string]int{
		"echo running; exec sleep 3600": -1,
		// Its cancel taken as its end, in order.
		"trap 'exit 0' QUIT; echo running; while :; do sleep 0.1; done": 0,
	} {
		ctx, cancel := context.WithCancel(context.Background())
		type result struct {
			code int
			err  error
		}
		done := make(chan result, 1)
		go func() {
			// Cancelled once it runs: its first line.
			code, err := Call{Target: tg, Script: script, Stdin: strings.NewReader(""), Stdout: writerFunc(func(p []byte) (int, error) {
				cancel()
				return len(p), nil
			}), Stderr: io.Discard, NoInterrupt: true}.Run(ctx)
			done <- result{code, err}
		}()
		select {
		case r := <-done:
			if r.code != want || r.err != nil {
				t.Errorf("%q cancelled: %d %v, want %d and no error", script, r.code, r.err, want)
			}
		case <-time.After(time.Minute):
			t.Errorf("%q: its cancel did not end it", script)
		}
		cancel()
	}
}

// writerFunc is a func as an io.Writer.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// Review round 2, a bug: a NoInterrupt session's cancel is SIGQUIT, which OpenSSH takes as
// SIGTERM only once its client loop runs. An ssh still connecting (a host that does not
// answer, the usual reason for a Ctrl-C) and a ControlMaster's mux client (mux.c handles HUP,
// INT and TERM only: a gated session, an upload or a forward with the sharing --ssh-config
// suggests) have it at its default, a kill with a core dump: on OpenSSH 10.0p2 both ended
// "killed by signal 3, core dumped", a core file left in the directory devopsy runs in where
// cores are on, a crash report where a handler takes them. The fake stands for such an ssh
// and records the signal its cancel sent.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND (t.Setenv).
func TestSSHNoInterruptCancelDumpsNoCore(t *testing.T) {
	bin := t.TempDir()
	got := filepath.Join(bin, "got")
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor s in QUIT USR1 USR2 ALRM; do trap \"echo $s >"+Quote(got)+"; exit 255\" $s; done\n"+
		"echo running\nwhile :; do sleep 0.1; done\n")
	if err := os.Chmod(filepath.Join(bin, "fakessh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVOPSY_SSH_COMMAND", filepath.Join(bin, "fakessh"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancelled once it runs: its first line.
	_, err := Call{Target: &Target{Host: "h"}, Script: "true", Stdin: strings.NewReader(""), Stdout: writerFunc(func(p []byte) (int, error) {
		cancel()
		return len(p), nil
	}), Stderr: io.Discard, NoInterrupt: true}.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sig := strings.TrimSpace(readFile(got)); sig == "QUIT" {
		t.Errorf("the cancel sent SIG%s, a core dump for an ssh with no handler for it (connecting, a mux client)", sig)
	}
}
