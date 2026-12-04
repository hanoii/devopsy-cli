package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// The file a sync keeps once its session is gone (keep) holds each of devopsy's lines on a row of
// its own, a line passed on from a held answer too (report.Held.PassOn: a compose listing's, a
// root run's): what the answer's tool said after it starts the next row, as it does on the
// session.
//
// Review round 4, a bug (round 3's fix 1a91383 incomplete): a Prover's Own takes its text with the
// newline that ends it, as the Logger gives it, and report.PassingOn's Proven gives it the line
// alone. The session's frame ends its row whatever the text, so nothing shows there; the kept
// file gets the line unended, and the tool's next bytes (compose's warning after devopsy's own in
// a listing's held answer) land on its row: "devopsy: warning: ...time=... level=warning ...",
// one row that reads as devopsy's own words.
func TestReview4KeptFileEndsALinePassedOn(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	var session bytes.Buffer
	q := &quietWriter{w: &session, proof: proofToken}
	q.keep(base)
	var held report.Held
	held.Proven("devopsy: warning: PORT is not set")
	_, _ = held.Write([]byte("time=now level=warning msg=\"a compose warning\"\n"))
	held.PassOn(q)
	q.close()
	want := "devopsy: warning: PORT is not set\ntime=now level=warning msg=\"a compose warning\"\n"
	// The session has them apart, the line proven: the premise.
	if got := readProven(session.Bytes(), proofToken); got != "[P:devopsy: warning: PORT is not set]time=now level=warning msg=\"a compose warning\"\n" {
		t.Fatalf("the session got:\n%q", got)
	}
	if got := readString(filepath.Join(base, syncLog)); got != want {
		t.Errorf("the kept file holds:\n%q\nwant:\n%q", got, want)
	}
}

// --log's heading over a part of the server's log no anchor claims is devopsy's own row (its kind
// "=", shown under the server's second mark), and all it takes from the log is the part's time,
// off a section line told by its words (remote.LogSection): what is no time shows nowhere on
// that row.
//
// Review round 4, a bug: the heading's time is the 19 bytes after LogSection, whatever they are
// (joinLogs), so a line any program prints into the server's log past the switch (a container's
// output a step shows, which holds no token) puts 19 bytes of its choosing first on a row --log
// shows as devopsy's own: "devopsy@vm1: error: disk is full from here, the server's own log
// (...)", painted as devopsy's error.
func TestReview4LogHeadingShowsOnlyATime(t *testing.T) {
	t.Parallel()
	session := "2026-10-27 02:26:04=devopsy release: release of @prod\n"
	server := remote.LogSection + "error: disk is full, said by a container\n" +
		"a container's row\n"
	rows := joinLogs(logRead(proofToken+"\n", session, server))
	// The premise: the part is shown, under a heading of devopsy's.
	if got := joinedText(rows); !strings.Contains(got, "="+remote.LogAnchor+"\n") || !strings.Contains(got, " a container's row\n") {
		t.Fatalf("the part no anchor claims is not shown under a heading:\n%s", got)
	}
	for _, r := range rows {
		if r.kind != '=' || strings.TrimSpace(r.at) == "" {
			continue
		}
		if _, err := time.Parse(logTime, r.at); err != nil {
			t.Errorf("a row shown as devopsy's own starts with words of the server's log, %q, before %q", r.at, r.text)
		}
	}
}

// A release's rollback: steps are the project's as its release: steps are: one written as one of
// devopsy's hidden flags (--say) is refused when it is released, before anything changes, since
// the server runs a rollback's steps from the restored release's own config (--release-steps),
// whatever the checkout that asks for the rollback says by then.
//
// Review round 4, a bug (round 3's fix f5f58e8 incomplete): a release checks the first word of
// its release:, reload: and destroy: steps (checkStepScopes' sets) and never of its rollback:
// steps, and a rollback checks the checkout's, never the restored release's. The server runs
// that one with the session's token in its environment (runInPlace), --say takes it for a
// script's call (sayProof), and the project's config says, proven, whatever line it likes.
func TestReview4ARollbackStepsSayIsTheProjects(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	forged := []string{remote.ProofForgedEnv + "=1"}
	s.envConfig("solo", `{rollback: "--say warning said-by-the-project"}`)
	out, code := s.run(forged, "@solo", "--release", "--yes")
	if code == 1 && !fileExists(filepath.Join(s.root, "shop", "solo")) {
		return
	}
	t.Errorf("a release whose rollback step is --say was not refused before anything reached the server (%d):\n%s", code, out)
	// Released again, then rolled back from a checkout whose rollback: is a command of the
	// project's by now: the server runs the restored release's, and the step's line is logged as
	// one the session proved, the server's devopsy's own (failed above: what follows shows it).
	if out, code := s.run(forged, "@solo", "--release", "--yes"); code != 0 {
		t.Fatalf("a second release (%d):\n%s", code, out)
	}
	conf := filepath.Join(s.dot, "config.yaml")
	write(t, conf, strings.Replace(readString(conf), `"--say warning said-by-the-project"`, "deploy", 1), 0o644)
	if out, code := s.run(forged, "@solo", "--rollback", "--yes"); code != 0 {
		t.Fatalf("the rollback (%d):\n%s", code, out)
	}
	// The step runs past the switch: its line is in the session's log where no tail follows the
	// server's (macOS's), else in the server's, proven by the tokens kept beside it.
	const said = "devopsy: warning: said-by-the-project"
	releases, _ := filepath.Glob(filepath.Join(s.root, "shop", "solo", "releases", "*"))
	for _, r := range releases {
		for _, line := range strings.Split(readString(filepath.Join(r, remote.LogFile)), "\n") {
			if len(line) > len(logTime) && line[len(logTime):] == "="+said {
				t.Errorf("the project's --say was logged as the server's devopsy's own line in the session's log: %q", line)
			}
		}
		b, _ := os.ReadFile(filepath.Join(r, remote.ServerLogFile))
		for _, line := range serverLogLines(b, strings.Fields(readString(filepath.Join(r, remote.ProofsFile)))) {
			if line.own && !line.relayed && line.text == said {
				t.Errorf("the project's --say is in the server's log as its devopsy's own line, proven by a session's token: %q", line.text)
			}
		}
	}
}
