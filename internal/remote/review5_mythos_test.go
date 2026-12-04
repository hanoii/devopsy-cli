package remote

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// --log's read of a release's files fails, saying so, when a copy it reads from cannot be written
// whole (a temp directory with no room), or prints the log whole: never an empty log and exit 0,
// as if the release had logged nothing. Only a file that is not there is an empty part.
//
// Review round 5, a bug (new with the branch's copy under TMPDIR, kept by c8545df): each file is
// copied first (cat "$d/<file>" >"$lr_copy" 2>/dev/null || : >"$lr_copy"), and any failure of
// that cat, a write that found no room included, empties the copy as a missing file does, its
// words sent to /dev/null: the read prints sizes of 0 and exits 0. On a server whose disk is
// full, where a release just failed for it, --log shows "the logs in ..." and nothing else, no
// error said, where the read before the copy (cat to the session) showed the log.
func TestReview5LogReadNeverShowsAFailedCopyAsAnEmptyLog(t *testing.T) {
	t.Parallel()
	path := fakeDevopsy(t)
	root, tmp := t.TempDir(), t.TempDir()
	tg := &Target{Name: "prod", Path: "shop/prod", Project: &Project{Name: "shop"}}
	rel := filepath.Join(root, "shop/prod/releases/20261001000000")
	const line = "2026-10-01 00:00:00=devopsy: current is now 20261001000000\n"
	write(t, filepath.Join(rel, LogFile), strings.Repeat(line, 200))
	read := func(head string) ([]byte, string, error) {
		cmd := exec.Command("sh", "-c", head+LogReadScript(tg, ""))
		cmd.Env = []string{path, "FAKE_ROOT=" + root, "TMPDIR=" + tmp}
		var said bytes.Buffer
		cmd.Stderr = &said
		out, err := cmd.Output()
		return out, said.String(), err
	}
	// The premise: with room for its copy, the read prints the log.
	if out, said, err := read(""); err != nil || !bytes.Contains(out, []byte(line)) {
		t.Fatalf("the read with room for its copy (%v) said:\n%s", err, said)
	}
	// No file the read writes gets past 512 bytes, as on a full disk: the copy's cat fails (here
	// ended by the limit's signal, there by its write's error), the session's pipe takes any.
	out, said, err := read("ulimit -f 1\n")
	if err == nil && !bytes.Contains(out, []byte(line)) {
		t.Errorf("the read whose copy failed exited 0 and printed no line of the log: printed %q, said:\n%s", out, said)
	}
}
