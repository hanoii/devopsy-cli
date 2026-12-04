package remote

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// A line a script says through framedLines too long for one frame (a sync's marker with a
// server's host keys, a message naming long paths) still reaches the operator proven, as a line
// the server's devopsy says goes in parts (report.Frames): a marker in it still steers.
//
// Review round 1, a bug: framedLines writes each line as one frame whatever its length, and the
// reader takes a frame past report.maxFrame for plain output, so such a line shows unproven and
// a marker in it is lost (a holder's SyncMarker: the push never starts).
func TestFramedLinesPastAFrame(t *testing.T) {
	t.Parallel()
	keys := strings.Repeat("ssh-rsa AAAAB3NzaC1yc2E,", 200)
	cmd := exec.Command("sh", "-c", proofHead(false)+"base=/srv/shop/prod sync_id=1.2 sync_hostkeys="+Quote(keys)+"\n"+
		framedLines(SyncMarker+`$base	$sync_id	${sync_hostkeys:-}`)+"\n")
	var errs strings.Builder
	cmd.Stderr = &errs
	if err := cmd.Run(); err != nil {
		t.Fatalf("%v: %q", err, errs.String())
	}
	got := &proofSink{}
	r := report.NewProofReader(got)
	_, _ = r.Write([]byte(errs.String()))
	r.Flush()
	if want := SyncMarker + "/srv/shop/prod\t1.2\t" + keys; len(got.proven) != 1 || got.proven[0] != want {
		t.Errorf("a long marker not proven: proven %d lines, plain %d bytes", len(got.proven), got.plain.Len())
	}
	// The frames a script writes are the bytes report.Frames makes of the same lines: the same
	// escapes (controls, bidi controls, bytes that are no UTF-8, a tab kept), the same kinds, the
	// parts cut at the same bytes, a character's start (two and four bytes wide), after the
	// escapes, short lines together and a long one among them; lines the script knows before it
	// runs (literal, no expansion) and lines it expands alike.
	long := "a" + strings.Repeat("é", 4500) + strings.Repeat("😀", 1000)
	for _, c := range []struct {
		lines   []string
		literal bool
	}{
		{[]string{"devopsy: one", "devopsy: | $ devopsy @prod --log"}, true},
		{[]string{"devopsy: one", "devopsy: | two"}, false},
		{[]string{"devopsy: café"}, true},
		{[]string{"devopsy: short", strings.Repeat("ab ", 2000)}, true},
		{[]string{"a" + strings.Repeat("é", 2500)}, false},
		{[]string{long}, false},
		{[]string{"devopsy: short", long, "devopsy: after"}, false},
		{[]string{"devopsy: a\x1b[31mred\x1b[0m\x07bell\rcr\x7fdel\ttab", "devopsy: rs\x1e0123us\x1f end"}, false},
		{[]string{"devopsy: c1 \u0085 nbsp \u00a0 bidi \u202e x \u2066 y \u2069 fffd \ufffd \u200b"}, false},
		{[]string{"devopsy: \xff \xc3 alone \xc0\x80 \xe0\x80\x80 \xed\xa0\x80 \xf4\x90\x80\x80 \xf5\x80 \xe2\x82 \xf0\x9f\x98 end\xc3"}, false},
		{[]string{strings.Repeat("\x1b", 1000) + strings.Repeat("é", 500), "x" + strings.Repeat("\x01é", 1500)}, false},
	} {
		lines := c.lines
		script := proofHead(false)
		var refs []string
		for i, l := range lines {
			if c.literal {
				refs = append(refs, l)
				continue
			}
			script += fmt.Sprintf("l%d='%s'\n", i, l)
			refs = append(refs, fmt.Sprintf("$l%d", i))
		}
		cmd := exec.Command("sh", "-c", script+framedLines(refs...)+"\n")
		var errs strings.Builder
		cmd.Stderr = &errs
		if err := cmd.Run(); err != nil {
			t.Fatalf("%v: %q", err, errs.String())
		}
		head, framed, _ := strings.Cut(errs.String(), "\n")
		token := strings.TrimPrefix(head, report.ProofAnnounce)
		var want strings.Builder
		for _, w := range report.Frames(token, strings.Join(lines, "\n"), false) {
			want.Write(w)
		}
		if framed != want.String() {
			t.Errorf("lines %.60q (literal %v) framed by the script:\n%.300q\nnot as report.Frames frames them:\n%.300q", strings.Join(lines, "|"), c.literal, framed, want.String())
		}
	}
}

// A session whose ssh says something with no last newline before the script runs (a server's
// banner, a ProxyCommand's words) still proves the server's lines: its real marker steers, and
// a step's announcement with frames of its own token steers nothing.
//
// Review round 1, a bug: the reader takes an announcement only at a line's start (report's
// TestProofAnnouncedAfterAnUnendedRow), so after such a banner the head's is never taken, and
// the first one a step prints at a line's start names the token: here a step's SyncMarker hands
// the push its directory, and the holder's real one is shown as plain output.
//
// Not parallel: it sets DEVOPSY_SSH_COMMAND and DEVOPSY_TEST_PROOF_FORGED (t.Setenv).
func TestBannerKeepsTheProof(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nprintf 'Authorized access only.' >&2\nfor a; do s=$a; done\nexec sh -c \"$s\"\n")
	if err := os.Chmod(filepath.Join(bin, "fakessh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVOPSY_SSH_COMMAND", filepath.Join(bin, "fakessh"))
	t.Setenv(ProofForgedEnv, "1")
	const evil = "abababababababababababababababab"
	script := "exec 1>&2; echo step; echo '" + report.ProofAnnounce + evil + "'; " +
		`printf '\036%s:%s\037%s\n' ` + evil + ` '` + SyncMarker + `/forged' ` + evil + "\n" +
		framedLines(SyncMarker+"/real") + "\n"
	var rests []string
	marks := map[string]func(string){SyncMarker: func(rest string) { rests = append(rests, rest) }}
	var so, o strings.Builder
	if _, err := (Call{Target: &Target{Host: "h"}, Script: script, Stdin: strings.NewReader(""), Stdout: &so, Stderr: &o, Marks: marks}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rests) != 1 || rests[0] != "/real" {
		t.Errorf("the marks taken: %q, want the holder's /real alone; shown:\n%q", rests, o.String())
	}
}
