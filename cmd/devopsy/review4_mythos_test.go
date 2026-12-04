package main

import (
	"bytes"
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
