package remote

import (
	"io"
	"os"
	"testing"
)

// A server's stream reaches the operator's terminal through report.Session, escaped, its
// devopsy's lines marked by the server's host alone (no user, no port), colored or not; a pipe
// gets its bytes as they came (a dump's), painted alone when color is forced.
func TestTerminalWritesAServersBytes(t *testing.T) {
	t.Parallel()
	tg := &Target{Host: "devopsy@vm1:2222"}
	line := "devopsy: x\x1b]52;c;eA==\x07\n"
	for _, c := range []struct {
		name          string
		color, isTerm bool
		want          string
	}{
		{"a pipe", false, false, line},
		{"a pipe, color forced", true, false, "\x1b[0;36mdevopsy: x\x1b]52;c;eA==\x07\x1b[0m\n"},
		{"a terminal", false, true, `vm1: devopsy: x\x1b]52;c;eA==\x07` + "\n"},
		{"a terminal in color", true, true, "\x1b[2mvm1:\x1b[0m \x1b[0;36m" + `devopsy: x\x1b]52;c;eA==\x07` + "\x1b[0m\n"},
	} {
		r, f, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		w, cw := terminal(f, c.color, c.isTerm, tg)
		if (w == io.Writer(f)) != (cw == nil) {
			t.Errorf("%s: a writer to flush %v for %T", c.name, cw, w)
		}
		go func() {
			_, _ = w.Write([]byte(line))
			if cw != nil {
				cw.Flush()
			}
			f.Close()
		}()
		got, _ := io.ReadAll(r)
		r.Close()
		if string(got) != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
