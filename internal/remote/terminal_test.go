package remote

import (
	"io"
	"os"
	"strings"
	"testing"
)

// A session's streams reach the operator's terminal through one report.Screen for both, every row
// marked with the alias as typed, else the server's host alone (no login, no port), escaped; a
// pipe gets its bytes as they came (a dump's), painted alone when color is forced. A pty's
// columns leave the mark's width, and none is sent narrower than a progress display needs.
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
		{"a pipe, color forced", &Target{Host: "devopsy@vm1:2222"}, true, false, "\x1b[0;36mdevopsy: x\x1b]52;c;eA==\x07\x1b[0m\n"},
		{"a terminal", &Target{Host: "devopsy@vm1:2222"}, false, true, "@vm1: devopsy: x" + `\x1b]52;c;eA==\x07` + "\n"},
		{"an alias", &Target{Host: "devopsy@vm1", Alias: "prod"}, false, true, "@prod: devopsy: x" + `\x1b]52;c;eA==\x07` + "\n"},
	} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		shown := show(c.t, w, w, func(*os.File) bool { return c.isTerm }, c.color)
		go func() {
			_, _ = shown.Out.Write([]byte(line))
			shown.Flush()
			w.Close()
		}()
		got, _ := io.ReadAll(r)
		r.Close()
		plain := strings.NewReplacer("\x1b[?7l", "", "\x1b[?7h", "", "\x1b[0m\x1b[?25h", "").Replace(string(got))
		if c.isTerm {
			plain = strings.Replace(plain, "\x1b[0m", "", 1)
		}
		if plain != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	for tty, want := range map[string]string{"100 30": "94 30", "45 30": "", "x": ""} {
		if got := ttyFor(tty, 6); got != want {
			t.Errorf("%q: %q, want %q", tty, got, want)
		}
	}
}
