package activity

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Bug: a line longer than maxRead makes its whole file unreadable. readFile's scanner ends on
// bufio.ErrTooLong, so the live log holding one such line (a mistaken append of the deploy
// user's, a run of NULs a crash left) fails every --activity until it is rotated away, and a
// rotated file holding one loses all its lines to Unread; maxRead's comment says the line is
// kept to its first bytes.
//
// What it keeps true: a line too long to be devopsy's costs only itself, and the lines before
// and after it are read.
func TestReadSinceReadsAroundALineTooLong(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "activity.log")
	now := time.Now()
	line := func(op string) string {
		b, err := Encode(Line{Op: op, Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK}, now, MaxLine)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	text := line("1.000000") + strings.Repeat("x", maxRead+1) + "\n" + line("2.000000")
	if err := os.WriteFile(path, []byte(text), 0o640); err != nil {
		t.Fatal(err)
	}
	r, err := ReadSince(path, time.Time{})
	if err != nil {
		t.Fatalf("a log with one line too long does not read: %v", err)
	}
	var ops []string
	for _, e := range r.Entries {
		if e.Parsed {
			ops = append(ops, e.Line.Op)
		}
	}
	if strings.Join(ops, " ") != "1.000000 2.000000" {
		t.Errorf("read %q around the long line, want both of devopsy's lines", ops)
	}
}

// Bug: the writer blocks for good on a log that is a pipe. Append opens the path to write
// with no O_NONBLOCK, and opening a FIFO nobody reads waits for a reader, so whoever can put
// one at the log's path (root, or whoever swaps /var/lib/devopsy where /var/log is another
// group's to write) hangs every command that writes a line, at its end.
//
// What it keeps true: the writer never delays what it records, whatever sits at the log's
// path, and a line such a log does not take is counted.
func TestAppendNeverWaitsOnAPipe(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	g := Log{Path: filepath.Join(dir, "activity.log"), Unwritten: filepath.Join(dir, "unwritten")}
	if err := syscall.Mkfifo(g.Path, 0o640); err != nil {
		t.Skipf("no pipe here: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.Append(Line{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("a line to a log that is a pipe nobody reads still waits after 5s")
		// A reader lets the writer go, so the test leaves no goroutine in its open.
		r, err := os.OpenFile(g.Path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		<-done
		r.Close()
		return
	}
	if n := UnwrittenCount(g.Unwritten); n != 1 {
		t.Errorf("%d lines counted for a log that took none, want 1", n)
	}
}
