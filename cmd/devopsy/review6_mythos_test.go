package main

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// The check of whether data clones by reflinks (reflinks: a snapshot take's takeCopy, a sync's and
// an export's cloneCheck) goes on when the door refuses the clone's directory, reflinks off as for
// any failure: the take falls back to its mirror or its tars, the sync copies from the stopped
// data. So the door's refusal is a warning there, its error line's tag alone changed, as the
// clone itself says it right after (syncClone, TestSyncCloneSaysTheDoorsLines): an error means the
// command fails, and anything that goes on is a warning.
//
// Review round 6, a bug round 5's fix 46ef6ce missed (the same pattern, one site left): reflinks
// says the refusal through sayDoorRefusal, at the error level, and returns false, and every caller
// goes on. A project user's take or sync on a server whose door refuses the ask (its settings do
// not read, W0014) says the door's error line as this devopsy's own error, proven with the
// session's token, then succeeds: the operator reads an error no command failed with, its session
// counts one (ErrorSeen), and a later failure of that session with no error of its own is worded
// as said above. A door that proved nothing (its sudo rule keeps no token yet) says the client's
// own "the door refused" error the same way.
//
// Not parallel: it sets PATH and report's default logger.
func TestReview6TheReflinkCheckThatGoesOnSaysNoError(t *testing.T) {
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this machine's Docker socket is writable: every user here reaches Docker")
	}
	bin, dir := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("DOCKER_HOST", "")
	old := report.Default()
	defer report.SetDefault(old)
	lines := "devopsy: error: W0014: the server's settings for project users do not read\ndevopsy: | report W0014 to the server's admin\n"
	write(t, filepath.Join(bin, "said"), lines, 0o644)
	for _, c := range []struct {
		name, sudo string
	}{
		{"a door that proved its refusal", "#!/bin/sh\n" + doorSays(filepath.Join(bin, "said")) + "exit 2\n"},
		{"a door that proved nothing", "#!/bin/sh\necho 'refused: not this user' >&2\nexit 2\n"},
	} {
		write(t, filepath.Join(bin, "sudo"), c.sudo, 0o755)
		var said strings.Builder
		report.SetDefault(report.New(&said, false, 0))
		into := filepath.Join(dir, "clone")
		d := dataSet{mnt: filepath.Join(dir, "mnt"), entries: []string{"db"}}
		if reflinks(context.Background(), newContainer("snapshot", "shop-prod", "reflink", remote.TaskSnapshot), into, d) {
			t.Fatalf("%s: the data clones by reflinks into a directory the door refused", c.name)
		}
		if fileExists(into) {
			t.Errorf("%s: the refused directory was made", c.name)
		}
		// The check went on (its callers copy another way): nothing it said is an error.
		if strings.Contains(said.String(), report.Head(report.ErrorLevel)) {
			t.Errorf("%s: the check went on, reflinks off, and said an error:\n%s", c.name, said.String())
		}
		// And the door's words are not dropped: said as a warning.
		if !strings.Contains(said.String(), report.Head(report.WarnLevel)) {
			t.Errorf("%s: the check went on and said no warning of the door's refusal:\n%s", c.name, said.String())
		}
	}
}

// --log's rows of devopsy's own are the session's log's lines the operator wrote so (their kind
// byte) and the server's log's lines a token of the release's proofs proves, whatever a read
// that raced a write made of the parts (logParts, joinLogs): no byte of the server's log, which
// any step or container writes, is ever read as a line of the session's.
//
// Review round 6, a gap round 5's fix c24031c opened (the read with no copy): LogReadScript
// prints each file's size (wc -c), then that many of its bytes (head -c), and the session's log
// is the one file a save truncates (LogSaveScript's "cat >", a release's own save landing after
// another session's append to the same release). A session's log that shrank between its size
// and its read prints fewer bytes than its size says, so logParts takes the rest of the session's
// part from what follows, the server's log's size and its first bytes, and joinLogs trusts the
// kind byte of every line there: a line a container printed into the server's log, shaped as the
// session's log shapes its own, shows under the server's second mark. The copy round 5 removed
// read each file once and could not shift. The window is a few instructions wide and needs two
// operators at once: a reading as to reaching it, run as to what the parts then show.
func TestReview6AShortSessionLogReadsNoServerLineAsOwn(t *testing.T) {
	t.Parallel()
	const forged = "the release is broken"
	session := "2026-10-09 15:24:30=devopsy: info: release exited 0\n"
	files := map[string]string{
		remote.ProofsFile: "",
		// What the read found of the session's log: less than the size read before it said.
		remote.LogFile: session,
		remote.ServerLogFile: remote.LogSection + "2026-10-09 15:24:31 20261009152431.7\n" +
			"2026-10-09 15:24:32=devopsy: error: " + forged + "\n" +
			strings.Repeat("web-1  | listening\n", 20),
	}
	var out strings.Builder
	for _, f := range remote.LogFiles {
		text := files[f]
		if f == remote.LogFile {
			// Its size as wc read it, 200 bytes more than head then found: a save truncated it.
			out.WriteString(strconv.Itoa(len(text)+200) + "\n" + text)
			continue
		}
		out.WriteString(strconv.Itoa(len(text)) + "\n" + text)
	}
	for _, r := range logRows([]byte(out.String())) {
		if r.kind == '=' && strings.Contains(r.text, forged) {
			t.Errorf("a line of the server's log, no token proving it, shows as devopsy's own: %q %q", r.at, r.text)
		}
	}
}
