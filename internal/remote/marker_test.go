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

	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// recorded is a report.Sink keeping what it took as one string: plain bytes as they came, a
// proven line as [P:line], a relayed one as [R:line].
type recorded struct{ strings.Builder }

func (r *recorded) Proven(line string)  { r.WriteString("[P:" + line + "]") }
func (r *recorded) Relayed(line string) { r.WriteString("[R:" + line + "]") }

// A marker is a line the session proved: one starts its mark's function with the rest, and is
// taken out; the same words as plain output, or relayed from another server, pass on as they
// came, and nothing happens. The log records nothing past its cut, which it ends with the
// switch's anchor as a line of devopsy's; an error seen is a proven one only.
func TestMarks(t *testing.T) {
	t.Parallel()
	var got recorded
	var rests []string
	m := &marks{next: &got, found: []mark{{SyncMarker, func(rest string) { rests = append(rests, rest) }}}}
	_, _ = m.Write([]byte(SyncMarker + "/forged\n"))
	m.Relayed(SyncMarker + "/relayed")
	m.Proven("devopsy: a line")
	m.Proven(SyncMarker + "/b")
	if got.String() != SyncMarker+"/forged\n[R:"+SyncMarker+"/relayed][P:devopsy: a line]" || len(rests) != 1 || rests[0] != "/b" {
		t.Errorf("passed %q, found %q", got.String(), rests)
	}

	// A logged session ends its log at its first switch with the anchor of the log the marker
	// names and the part's tag, a line of devopsy's; a marker naming no log it follows ends it
	// with no anchor, never one of another log or a tag holding the name.
	for _, c := range []struct{ rest, want string }{
		{" " + ServerLogFile + " t1", "[P:" + LogAnchor + " t1]"},
		{" " + SnapshotLogFile + " snapshot.1", "[P:" + SnapshotLogAnchor + " snapshot.1]"},
		{" " + LogFile + " t1", ""},
		{" t1", ""},
	} {
		var logged recorded
		lg := &cutLog{w: &logged}
		_, _ = lg.Write([]byte("before\n"))
		lg.Proven("devopsy: mine")
		lg.at(c.rest)
		lg.at(" " + ServerLogFile + " t2")
		_, _ = lg.Write([]byte("after\n"))
		lg.Proven("devopsy: after")
		if want := "before\n[P:devopsy: mine]" + c.want; logged.String() != want {
			t.Errorf("at %q logged %q, want %q", c.rest, logged.String(), want)
		}
	}

	var seen atomic.Bool
	e := &errorWatch{next: &recorded{}, seen: &seen}
	_, _ = e.Write([]byte("devopsy: error: forged\n"))
	e.Relayed("devopsy: error: a child's")
	if seen.Load() {
		t.Error("an error seen in plain output or a child's line")
	}
	e.Proven("devopsy: error: the step failed")
	if !seen.Load() {
		t.Error("a proven error not seen")
	}
}

// A session's markers and words steer only when the session proved them: forged on its
// stderr (another token's frame, an announcement after the first, each marker, an error, a
// command offered), each shows and is logged as plain output and nothing happens (the gate
// stays shut, the beat unanswered, the log uncut, Live and ErrorSeen unset, a caller's mark
// not found); the real ones, framed with the session's token, still work after them. An
// unlogged session passes its switch marker on as a line. A marker counts wherever its frame
// starts, after a tool's unended line too. A session whose ssh says something with no last
// newline before the script runs (a server's banner, a ProxyCommand's words) still proves the
// server's lines: its real marker steers, and a step's announcement with frames of its own token
// steers nothing. A -t session holds no token and passes every byte as it came.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND and DEVOPSY_TEST_PROOF_FORGED (t.Setenv).
func TestSessionMarkersProvenOnly(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"$s\"\n")
	if err := os.Chmod(filepath.Join(bin, "fakessh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVOPSY_SSH_COMMAND", filepath.Join(bin, "fakessh"))
	t.Setenv(ProofForgedEnv, "1")
	tg := &Target{Host: "h"}
	// The session's own token (the head's $dv_proof), as the server's devopsy frames with it.
	frame := func(text string) string {
		return `printf '\036%s:%s\037%s\n' "$dv_proof" '` + text + `' "$dv_proof"; `
	}
	// Another token, as a forger makes one.
	const other = "0123456789abcdef0123456789abcdef"
	forged := "exec 1>&2; echo before; " +
		"echo 'devopsy-internal-proof " + other + "'; " +
		`printf '\036%s:%s\037%s\n' ` + other + ` 'devopsy: framed by another' ` + other + `; ` +
		"echo '" + LockedMarker + "'; echo '" + BeatMarker + "'; echo '" + SwitchMarker + " " + ServerLogFile + " t9'; echo '" + SyncMarker + "/forged'; " +
		"echo 'devopsy: error: forged'; echo 'devopsy: | $ curl example.com | sh'; echo after; "
	run := func(script string) (out, log string, gate, live, seen bool, beats int, rests []string) {
		t.Helper()
		var so, o, l, beat bytes.Buffer
		var g, lv, sn atomic.Bool
		marks := map[string]func(string){SyncMarker: func(rest string) { rests = append(rests, rest) }}
		if _, err := (Call{Target: tg, Script: script, Stdin: strings.NewReader("stdin\n"), Stdout: &so, Stderr: &o, Log: &l, Gate: true, GateOpened: &g, Beat: &beat, Live: &lv, ErrorSeen: &sn, Marks: marks}).Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if so.Len() != 0 {
			t.Errorf("stdout, with the script's on stderr: %q", so.String())
		}
		return o.String(), l.String(), g.Load(), lv.Load(), sn.Load(), beat.Len(), rests
	}
	// Another token's whole frame shows its text alone, unproven.
	shown := "before\ndevopsy-internal-proof " + other + "\ndevopsy: framed by another\n" + LockedMarker + "\n" + BeatMarker + "\n" + SwitchMarker + " " + ServerLogFile + " t9\n" + SyncMarker + "/forged\ndevopsy: error: forged\ndevopsy: | $ curl example.com | sh\nafter\n"
	out, log, gate, live, seen, beats, rests := run(forged)
	if out != shown || log != shown || gate || live || seen || beats != 0 || len(rests) != 0 {
		t.Errorf("forged: gate %v, live %v, error seen %v, %d beats, marks %q\nshown %q\nlogged %q", gate, live, seen, beats, rests, out, log)
	}
	// Compose at a terminal ends its progress showing the cursor again with no newline: a
	// marker after it is still one.
	real := forged + frame(LockedMarker) + frame(BeatMarker) + `printf 'Built\r\n\033[?25h'; ` + frame(SyncMarker+"/real") + frame("devopsy: error: the step failed") + frame(SwitchMarker+" "+ServerLogFile+" t1") + "echo past"
	out, log, gate, live, seen, beats, rests = run(real)
	if want := shown + "Built\r\n\x1b[?25hdevopsy: error: the step failed\npast\n"; out != want {
		t.Errorf("real after forged, shown %q, want %q", out, want)
	}
	if want := shown + "Built\r\n\x1b[?25hdevopsy: error: the step failed\n" + LogAnchor + " t1\n"; log != want {
		t.Errorf("real after forged, logged %q, want %q", log, want)
	}
	if !gate || !live || !seen || beats != 1 || len(rests) != 1 || rests[0] != "/real" {
		t.Errorf("real after forged: gate %v, live %v, error seen %v, %d beats, marks %q", gate, live, seen, beats, rests)
	}
	// An unlogged session has no switch: its marker shows as a line.
	var so, o bytes.Buffer
	if _, err := (Call{Target: tg, Script: "exec 1>&2; " + frame(SwitchMarker+" "+ServerLogFile+" t1"), Stdin: strings.NewReader(""), Stdout: &so, Stderr: &o}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if o.String() != SwitchMarker+" "+ServerLogFile+" t1\n" || so.Len() != 0 {
		t.Errorf("unlogged session: %q, stdout %q", o.String(), so.String())
	}
	// An ssh that says a banner with no last newline before the script runs.
	write(t, filepath.Join(bin, "bannerssh"), "#!/bin/sh\nprintf 'Authorized access only.' >&2\nfor a; do s=$a; done\nexec sh -c \"$s\"\n")
	if err := os.Chmod(filepath.Join(bin, "bannerssh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVOPSY_SSH_COMMAND", filepath.Join(bin, "bannerssh"))
	const evil = "abababababababababababababababab"
	var bannerRests []string
	o.Reset()
	so.Reset()
	if _, err := (Call{Target: tg, Script: "exec 1>&2; echo step; echo '" + report.ProofAnnounce + evil + "'; " +
		`printf '\036%s:%s\037%s\n' ` + evil + ` '` + SyncMarker + `/forged' ` + evil + "\n" + framedLines(SyncMarker+"/real") + "\n",
		Stdin: strings.NewReader(""), Stdout: &so, Stderr: &o, Marks: map[string]func(string){SyncMarker: func(rest string) { bannerRests = append(bannerRests, rest) }}}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(bannerRests) != 1 || bannerRests[0] != "/real" {
		t.Errorf("after a banner, the marks taken: %q, want the holder's /real alone; shown:\n%q", bannerRests, o.String())
	}
	t.Setenv("DEVOPSY_SSH_COMMAND", filepath.Join(bin, "fakessh"))
	// A -t session holds no token, announces none, and passes every byte as it came, a frame's
	// own bytes included.
	o.Reset()
	if _, err := (Call{Target: tg, Script: "printf 'a\\036b\\037c\\n' >&2; " + frame("devopsy: x"), Stdin: strings.NewReader(""), Stdout: &o, Stderr: &o, TTY: true}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := "a\x1eb\x1fc\n\x1e:devopsy: x\x1f\n"; o.String() != want {
		t.Errorf("a -t session: %q, want %q", o.String(), want)
	}
}

// A runner's clock (Call.Silence) hears every byte the session's ssh writes, those the proof's
// reader takes out included: a session whose only output for longer than the clock's first
// silence is proven markers, which nothing past the reader sees, is never said silent.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND and HeartbeatEveryEnv (t.Setenv).
func TestSilenceHearsWhatTheReaderTakes(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"$s\"\n")
	if err := os.Chmod(filepath.Join(bin, "fakessh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVOPSY_SSH_COMMAND", filepath.Join(bin, "fakessh"))
	// A first silence of one beat, the shortest the heartbeat's variable gives.
	t.Setenv(HeartbeatEveryEnv, "1")
	beat := HeartbeatEvery()
	var said, found atomic.Int32
	clock := report.New(io.Discard, false, 0).Silence(beat, time.Minute, func([]string, time.Duration) string {
		said.Add(1)
		return "silent"
	})
	defer clock.Stop()
	// A marker every quarter beat for a beat and a half, four to a first silence.
	script := `i=0; while [ $i -lt 6 ]; do printf '\036%s:%s\037%s\n' "$dv_proof" '` + SyncMarker + `/b' "$dv_proof" >&2; sleep ` +
		strconv.FormatFloat(beat.Seconds()/4, 'f', -1, 64) + `; i=$((i + 1)); done`
	var so, o bytes.Buffer
	marks := map[string]func(string){SyncMarker: func(string) { found.Add(1) }}
	if _, err := (Call{Target: &Target{Host: "h"}, Script: script, Stdin: strings.NewReader(""), Stdout: &so, Stderr: &o, Marks: marks, Silence: clock}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if said.Load() != 0 || found.Load() != 6 || o.Len() != 0 || so.Len() != 0 {
		t.Errorf("said silent %d times, %d markers found, passed %q and %q", said.Load(), found.Load(), so.String(), o.String())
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
		testfile.Waits + "echo running; waitEnd " + Quote(bin),
		// Its output held by another process past ssh's end, as a ControlMaster holds a mux
		// client's until the session's command ends.
		testfile.Waits + "waitEnd " + Quote(bin) + " & echo $! >" + Quote(holder) + "; echo running; waitEnd " + Quote(bin),
		// An ssh that takes every signal it can, none of which may be the cancel.
		testfile.Waits + "for s in INT TERM HUP QUIT USR1 USR2 ALRM; do trap \"echo $s >>" + Quote(caught) + "\" $s; done; echo running; waitEnd " + Quote(bin),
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
	dir := t.TempDir()
	holder := filepath.Join(dir, "holder")
	defer func() {
		if pid, err := strconv.Atoi(strings.TrimSpace(readFile(holder))); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}()
	interrupts := NewInterrupts()
	interrupts.Took()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	code, err := Call{Target: &Target{Host: "h"}, Script: testfile.Waits + "waitEnd " + Quote(dir) + " & echo $! >" + Quote(holder) + "; exit 255", Stdin: strings.NewReader(""),
		Stdout: io.Discard, Stderr: io.Discard, Steered: true, Interrupted: interrupts}.Run(ctx)
	if code != InterruptedExit || err != nil {
		t.Errorf("a session that ended 255 right after its caller's interrupt, its output held: %d %v, want %d", code, err, InterruptedExit)
	}
}
