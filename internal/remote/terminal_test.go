package remote

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// A session's streams reach the operator's terminal as streams of one report.Terminal, every row
// marked with the alias as typed, else the server's host alone (no login, no port), escaped; a
// pipe gets its bytes as they came (a dump's), painted alone when color is forced, and only as
// compose's progress: a line that starts as devopsy's is painted only when proven.
func TestShowMarksAServersRows(t *testing.T) {
	t.Parallel()
	line := "devopsy: x\x1b]52;c;eA==\x07\n"
	for _, c := range []struct {
		name          string
		t             *Target
		color, isTerm bool
		want          string
	}{
		{"a pipe", &Target{Host: "devopsy@vm1:2222"}, false, false, line},
		{"a pipe, color forced", &Target{Host: "devopsy@vm1:2222"}, true, false, line},
		{"a terminal", &Target{Host: "devopsy@vm1:2222"}, false, true, "@vm1: devopsy: x" + `\x1b]52;c;eA==\x07` + "\n"},
		{"an alias", &Target{Host: "devopsy@vm1", Alias: "prod"}, false, true, "@prod: devopsy: x" + `\x1b]52;c;eA==\x07` + "\n"},
	} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		shown := show(c.t, w, w, func(*os.File) bool { return c.isTerm }, c.color, c.color && !c.isTerm, report.NewTerminal(), "")
		go func() {
			_, _ = shown.Out.Write([]byte(line))
			shown.Flush()
			w.Close()
		}()
		got, _ := io.ReadAll(r)
		r.Close()
		plain := strings.NewReplacer("\x1b[?7l", "", "\x1b[?7h", "", "\r\x1b[0m", "", "\r\n", "\n").Replace(string(got))
		if plain != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// No session but a -t one writes to the operator's terminal unmarked: its stdout and stderr,
// given nothing (the operator's own) or a file that is a terminal (os.Stdout handed on), go
// through a stream of the terminal's (sessionWriters); a caller's own writer goes as it is.
func TestSessionWritersNeverTheRawTerminal(t *testing.T) {
	t.Parallel()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	tg := &Target{Host: "devopsy@vm1"}
	isTerm := func(f *os.File) bool { return f == w || f == os.Stdout || f == os.Stderr }
	var own strings.Builder
	for _, c := range []struct {
		name           string
		stdout, stderr io.Writer
	}{
		{"nothing given", nil, nil},
		{"the terminal's file given", w, w},
		{"os.Stdout given", os.Stdout, nil},
		{"a writer of the caller's on stdout", &own, nil},
	} {
		out, errw, _ := sessionWriters(tg, c.stdout, c.stderr, false, isTerm, false, report.NewTerminal(), "")
		for _, got := range []io.Writer{out, errw} {
			if f, ok := got.(*os.File); ok && isTerm(f) {
				t.Errorf("%s: the session writes to the terminal's file itself", c.name)
			}
		}
		if c.stdout == &own && out != io.Writer(&own) {
			t.Errorf("%s: the caller's writer replaced", c.name)
		}
	}
	// A -t session's terminal is its command's own.
	if out, _, _ := sessionWriters(tg, nil, nil, true, isTerm, false, report.NewTerminal(), ""); out != io.Writer(os.Stdout) {
		t.Errorf("a -t session's stdout: %T", out)
	}
}
