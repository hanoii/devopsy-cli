package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// proofToken is a session's token as a script's head makes one.
const proofToken = "f0123456789abcde0123456789abcde0"

// transcript is a report.Sink keeping what it took as one string: plain bytes as they came, a
// proven line as [P:line], a relayed one as [R:line].
type transcript struct {
	mu sync.Mutex
	b  strings.Builder
}

func (r *transcript) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.b.Write(p)
	return len(p), nil
}

func (r *transcript) Proven(line string) {
	r.mu.Lock()
	r.b.WriteString("[P:" + line + "]")
	r.mu.Unlock()
}
func (r *transcript) Relayed(line string) {
	r.mu.Lock()
	r.b.WriteString("[R:" + line + "]")
	r.mu.Unlock()
}

func (r *transcript) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.b.String()
}

// readProven is what a reader holding token reads of out: proven lines apart from the rest.
func readProven(out []byte, token string) string {
	rec := &transcript{}
	r := report.NewProofReader(rec).Token(token)
	_, _ = r.Write(out)
	r.Flush()
	return rec.String()
}

// errOut with the session's token proves devopsy's own lines on the session, never painted, while
// a tool's bytes written to it pass as they are; the file a sync keeps once its session is gone
// (keep) gets the lines plain, with no frame and no token. Through a relay (a sync's push, its
// child's rows) the same, a child's row left unended ended first.
func TestErrOutProvesItsOwnLines(t *testing.T) {
	t.Parallel()
	for _, relayed := range []bool{false, true} {
		base := t.TempDir()
		var session bytes.Buffer
		q := &quietWriter{w: &session, proof: proofToken}
		var child *report.Relay
		if relayed {
			child = report.NewRelay(rawQuiet{q}, "dev")
			q.relay = child
		}
		q.keep(base)
		log := report.New(q, true, 0)
		if relayed {
			_, _ = child.Write([]byte("rsync 10%"))
		}
		log.Info("copying @prod into @dev")
		_, _ = q.Write([]byte(" Container app-1  Started\n"))
		log.Error("the copy failed")
		want := "[P:devopsy: copying @prod into @dev] Container app-1  Started\n[P:devopsy: error: the copy failed]"
		if relayed {
			want = "@dev: rsync 10%\n" + want
		}
		if got := readProven(session.Bytes(), proofToken); got != want {
			t.Errorf("relayed %v: the session read %q, want %q", relayed, got, want)
		}
		kept, err := os.ReadFile(filepath.Join(base, syncLog))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(kept), proofToken) || strings.ContainsAny(string(kept), "\x1e\x1f") ||
			!strings.Contains(string(kept), "devopsy: copying @prod into @dev\n Container app-1  Started\ndevopsy: error: the copy failed\n") {
			t.Errorf("relayed %v: the kept file holds %q", relayed, kept)
		}
	}
	// Without a token, as before: painted, plain.
	var session bytes.Buffer
	report.New(&quietWriter{w: &session}, false, 0).Info("plain")
	if session.String() != "devopsy: plain\n" {
		t.Errorf("no token: %q", session.String())
	}
}

// The upload's stderr is shown and logged (report.Sinks): a line the server's devopsy proved ends
// the progress line first, as any of the server's bytes do, and reaches the terminal proven, the
// log as its text.
func TestUploadProgressEndsBeforeAProvenLine(t *testing.T) {
	t.Parallel()
	var term, log bytes.Buffer
	var gate atomic.Bool
	gate.Store(true)
	p := newUploadProgress(&term, 100, &gate)
	p.add(50)
	if !strings.Contains(term.String(), "uploading") {
		t.Fatalf("no progress drawn: %q", term.String())
	}
	shown := &transcript{}
	report.Sinks(p.before(shown), &log).Proven("devopsy: error: no space left on the server")
	if !strings.HasSuffix(term.String(), "\r\x1b[K") {
		t.Errorf("the progress line not ended: %q", term.String())
	}
	if shown.String() != "[P:devopsy: error: no space left on the server]" || log.String() != "devopsy: error: no space left on the server\n" {
		t.Errorf("shown %q, logged %q", shown.String(), log.String())
	}
}
