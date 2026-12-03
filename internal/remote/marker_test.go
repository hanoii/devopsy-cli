package remote

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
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
// export's data untouched. A session's stderr is read by its proof: the
// lines its devopsy framed go on as their text, shown and logged as
// before, the marker among them still found and an error still seen,
// with no frame or token anywhere; a -t session, which holds no token,
// passes every byte as it came.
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
	// The session's own token (the head's $dv_proof), as the server's devopsy frames with it.
	frame := func(text string) string {
		return `printf '\036%s:%s\037%s\n' "$dv_proof" '` + text + `' "$dv_proof"; `
	}
	proven := "exec 1>&2; echo before; " + frame("devopsy: proven") +
		frame("devopsy: error: the step failed") + frame(SwitchMarker+" t1") + "echo after"
	out.Reset()
	log.Reset()
	var live, seen atomic.Bool
	if _, err := (Call{Target: tg, Script: proven, Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out, Log: &log, Live: &live, ErrorSeen: &seen}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if out.String() != "before\ndevopsy: proven\ndevopsy: error: the step failed\nafter\n" {
		t.Errorf("proven session's output: %q", out.String())
	}
	if l := log.String(); l != "before\ndevopsy: proven\ndevopsy: error: the step failed\n"+LogAnchor+" t1\n" {
		t.Errorf("proven session's log: %q", l)
	}
	if !live.Load() || !seen.Load() {
		t.Errorf("proven session: live %v, error seen %v", live.Load(), seen.Load())
	}
	// A -t session holds no token, announces none, and passes every byte as it came, a frame's
	// own bytes included.
	unproven := "printf 'a\\036b\\037c\\n' >&2; " + frame("devopsy: x")
	out.Reset()
	if _, err := (Call{Target: tg, Script: unproven, Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out, TTY: true}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := "a\x1eb\x1fc\n\x1e:devopsy: x\x1f\n"; out.String() != want {
		t.Errorf("a -t session: %q, want %q", out.String(), want)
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
// any other session's ssh ends on SIGTERM. It shares a connection a ControlMaster has up but
// never starts one, a Steered one never shares. One that ends 255 waits for its caller's
// interrupt, up to InterruptGrace, and returns 130 when its caller took one within
// InterruptGrace of the 255, never for one long before. Its cancel ends it at once, whatever
// still holds its output, by a signal no ssh catches (SIGQUIT, which OpenSSH's client loop handles, kills a
// connecting ssh or a mux client with a core dump), never after SSHKillDelay; a session that
// exits 0 as its cancel lands returns its own 0, no error.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND (t.Setenv), SSHKillDelay and InterruptGrace.
func TestSSHNoInterrupt(t *testing.T) {
	bin := t.TempDir()
	argsFile := filepath.Join(bin, "args")
	// One process, as an ssh is: the server's sh -c replaces the fake's, which dash, forking a
	// -c's lone command, would leave holding the session's output past ssh's kill.
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\necho \"$*\" >"+Quote(argsFile)+"\nfor a; do s=$a; done\nexec sh -c \"exec $s\"\n")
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
	lost := func(i *Interrupts) (int, error) {
		return Call{Target: tg, Script: "exit 255", Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard, NoInterrupt: true, Interrupted: i}.Run(context.Background())
	}
	// The caller's interrupt after the 255, then before it.
	interrupts := NewInterrupts()
	var took atomic.Bool
	time.AfterFunc(100*time.Millisecond, func() { took.Store(true); interrupts.Took() })
	if code, err := lost(interrupts); code != InterruptedExit || err != nil || !took.Load() {
		t.Errorf("a session its caller's interrupt ended: %d %v, returned before that interrupt: %v", code, err, !took.Load())
	}
	if code, err := lost(interrupts); code != InterruptedExit || err != nil {
		t.Errorf("a session ended right after its caller's interrupt: %d %v", code, err)
	}
	// One taken long before the 255 is not its end.
	interrupts.mu.Lock()
	interrupts.last = time.Now().Add(-2 * time.Hour)
	interrupts.mu.Unlock()
	InterruptGrace = 10 * time.Millisecond
	if code, err := lost(interrupts); code != 255 || err != nil {
		t.Errorf("a session lost long after its caller's interrupt: %d %v", code, err)
	}
	InterruptGrace = 10 * time.Millisecond
	if code, err := (Call{Target: tg, Script: "exit 255", Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard, NoInterrupt: true}).Run(context.Background()); code != 255 || err != nil {
		t.Errorf("a lost session, no interrupt: %d %v", code, err)
	}
	old := SSHKillDelay
	SSHKillDelay = time.Hour
	t.Cleanup(func() { SSHKillDelay = old })
	caught, holder := filepath.Join(bin, "caught"), filepath.Join(bin, "holder")
	defer func() {
		if pid, err := strconv.Atoi(strings.TrimSpace(readFile(holder))); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}()
	for _, script := range []string{
		"echo running; exec sleep 3600",
		// Its output held by another process past ssh's end, as a ControlMaster holds a mux
		// client's until the session's command ends.
		"sleep 3600 & echo $! >" + Quote(holder) + "; echo running; exec sleep 3600",
		// An ssh that takes every signal it can, none of which may be the cancel.
		"for s in INT TERM HUP QUIT USR1 USR2 ALRM; do trap \"echo $s >>" + Quote(caught) + "\" $s; done; echo running; while :; do sleep 0.1; done",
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
			if r.code != -1 || r.err != nil {
				t.Errorf("%q cancelled: %d %v, want a kill and no error", script, r.code, r.err)
			}
		case <-time.After(time.Minute):
			t.Errorf("%q: its cancel did not end it", script)
		}
		cancel()
	}
	if got := readFile(caught); got != "" {
		t.Errorf("the cancel was a signal ssh can take: %s", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	cancel()
	if code, err := exitOf(ctx, cmd, ctx.Err()); code != 0 || err != nil {
		t.Errorf("a session that exited 0 as its cancel landed: %d %v", code, err)
	}
}

// writerFunc is a func as an io.Writer.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A Steered session's 255 a few milliseconds after its caller took an interrupt is that
// interrupt's end however long another process holds its output past ssh's end (an operator's
// own ControlPath makes it a mux client, whose master holds it until the server's command
// ends): the window is measured from ssh's end, never from Run's return.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND (t.Setenv).
func TestSSHInterruptWindowFromSSHsEnd(t *testing.T) {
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
