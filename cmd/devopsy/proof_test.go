package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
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

// The server's devopsy proves its lines in every session that carries a token: at a terminal
// they show under the second mark (devopsy@one: ), a step's output under the first, and none of
// its lines under the first only; a -t session (a project's command at a terminal) carries no
// token, and its devopsy's lines show as they came. No token and no frame shows anywhere.
func TestServerLinesArriveProven(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "commands", "said"), "#!/bin/sh\n## Run: target\ndevopsy --say info 'said at a terminal'\n", 0o755)
	s.releaseProd(nil)
	exported := filepath.Join(filepath.Dir(s.root), "app.tar")
	escapes := regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]|\r`)
	for _, c := range []struct {
		what, io string
		args     []string
		want     []string
	}{
		{"a release", "", []string{"@prod", "--release"}, []string{"devopsy@one: current is now ", "@one: deploy in shop-prod "}},
		{"a rollback", "", []string{"@prod", "--rollback", "--yes"}, []string{"devopsy@one: rolling back to ", "devopsy@one: error: the release's config gives environment prod no rollback run step"}},
		{"a reload", "", []string{"@prod", "--reload"}, []string{"devopsy@one: reloading "}},
		{"a snapshot", "", []string{"@prod", "--snapshot"}, []string{"devopsy@one: taking snapshot "}},
		{"an export", ">" + remote.Quote(exported), []string{"@prod", "--export", "app"}, []string{"devopsy@one: exported app ("}},
		{"an import", "<" + remote.Quote(exported), []string{"@prod", "--import", "app", "--yes"}, []string{"devopsy@one: imported app ("}},
		{"a -t session", "", []string{"@prod", "said"}, []string{"devopsy: said at a terminal"}},
	} {
		out, _ := atTerminalRunIO(t, s, "", c.io, c.args...)
		rows := strings.Split(escapes.ReplaceAllString(out, ""), "\n")
		for _, w := range c.want {
			if !slices.ContainsFunc(rows, func(r string) bool { return strings.HasPrefix(r, w) }) {
				t.Errorf("%s: no row starts %q:\n%s", c.what, w, out)
			}
		}
		if strings.Contains(out, report.ProofAnnounce) || strings.ContainsAny(out, "\x1e\x1f") ||
			slices.ContainsFunc(rows, func(r string) bool { return strings.HasPrefix(r, "@one: "+report.Prefix) }) ||
			c.what == "a -t session" && strings.Contains(out, "devopsy@one") {
			t.Errorf("%s: a token, a frame, or a line of the server's devopsy unproven:\n%q", c.what, out)
		}
	}
}
