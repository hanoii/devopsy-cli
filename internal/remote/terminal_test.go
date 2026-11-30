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
// pipe gets its bytes as they came (a dump's), painted alone when color is forced.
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
		shown := show(c.t, w, w, func(*os.File) bool { return c.isTerm }, c.color, report.NewTerminal())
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
