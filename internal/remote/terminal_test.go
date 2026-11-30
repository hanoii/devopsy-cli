package remote

import (
	"io"
	"os"
	"testing"
)

// A server's stream reaches the operator's terminal through report.Session, its devopsy's lines
// marked by the server's host alone (no user, no port), and a pipe gets its bytes as they came
// (an export's data): only a terminal, or color forced, gets the writer.
func TestTerminalWritesAServersBytes(t *testing.T) {
	t.Parallel()
	r, f, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer f.Close()
	if w, c := terminal(f, false, &Target{Host: "devopsy@vm1:2222"}); w != io.Writer(f) || c != nil {
		t.Errorf("a pipe got a writer: %T", w)
	}
	w, c := terminal(f, true, &Target{Host: "devopsy@vm1:2222"})
	if c == nil {
		t.Fatal("color forced got no writer")
	}
	go func() {
		_, _ = w.Write([]byte("devopsy: x\x1b]52;c;eA==\x07\n"))
		f.Close()
	}()
	got, _ := io.ReadAll(r)
	if want := "\x1b[2mvm1:\x1b[0m \x1b[0;36mdevopsy: x\\x1b]52;c;eA==\\x07\x1b[0m\n"; string(got) != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
