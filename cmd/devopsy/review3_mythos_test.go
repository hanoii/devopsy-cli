package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// A snapshot holds none of its release's session tokens, and neither does its export: the tokens
// of a release's server log (remote.ProofsFile) are the session user's alone, beside the log
// they prove.
//
// Review round 3, a bug: a snapshot's copy of its release (writeSnapshotDir) leaves out the two
// logs and the tools file by name and copies every other regular file of the release, the
// proofs file among them, so each snapshot keeps the tokens of the sessions that wrote to its
// release's server log, the take's own included, and --snapshots export sends them off the
// server in its tar. The sweep of the tests skips a file of that name wherever it is, so no
// test sees it.
func TestReview3SnapshotHoldsNoSessionTokens(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.mirrored("prod")
	s.releaseProd(nil)
	env := filepath.Join(s.root, "shop", "prod")
	// The premise: the release's server log has its tokens beside it, which a session following
	// its output past the switch keeps; with no GNU tail (macOS's) none follows, and one is put.
	if proofs := filepath.Join(env, s.current("prod"), remote.ProofsFile); strings.TrimSpace(readString(proofs)) == "" {
		write(t, proofs, proofToken+"\n", 0o600)
	}
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	id, rel := m[1], m[2]
	if tokens := readString(filepath.Join(env, "releases", rel, remote.ProofsFile)); strings.TrimSpace(tokens) == "" {
		t.Fatalf("the release %s keeps no %s, so the test checks nothing", rel, remote.ProofsFile)
	}
	if kept := readString(filepath.Join(env, "snapshots", id, remote.ProofsFile)); kept != "" {
		t.Errorf("the snapshot %s holds its release's %s, %d bytes of session tokens", id, remote.ProofsFile, len(kept))
	}
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", id)
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	for _, name := range tarNamesOf(t, exported) {
		if filepath.Base(name) == remote.ProofsFile {
			t.Errorf("the export carries %s off the server", name)
		}
	}
}

// A clone's directory the door refused is that refusal whether or not the door proved its words:
// never a plain directory made in its place, which is for a server with no door.
//
// Review round 3, a bug: cloneDirReady takes a quiet ask's refusal only as a report.Said, the
// lines the door proved. A refusal whose words the door did not prove (doorWords: a door whose
// sudo rule keeps no token until --project-users add puts it again, or one that passed on only
// what it ran) is no Said, so it falls through to os.MkdirAll: the refusal is said nowhere and
// the clone lands in a directory of the project user's own. --mnt-ready takes the same error
// for the refusal it is (sayDoorRefusal).
//
// Not parallel: it sets PATH.
func TestReview3CloneDirReadyTakesAnUnprovenRefusal(t *testing.T) {
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this machine's Docker socket is writable: every user here reaches Docker")
	}
	bin, dir := t.TempDir(), t.TempDir()
	// The door's words with no frame, as a door says them whose sudo rule kept it no token.
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\necho 'devopsy: error: W0014: the settings for project users do not read' >&2\nexit 2\n", 0o755)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	into := filepath.Join(dir, "clone")
	err := cloneDirReady(into)
	var words *doorWords
	if err == nil || !errors.As(err, &words) || fileExists(into) {
		t.Errorf("a door that refused with words it did not prove: the error %v, the plain directory made %v", err, fileExists(into))
	}
}

// A compose command the session's devopsy runs for a project user reaches the door with the
// session's token: `docker` is then devopsy itself, the door's client, whose lines and the
// door's are devopsy's own in the session.
//
// Review round 3, a bug: main's exec hands `docker` neither the token's variable nor its
// descriptor, which is right for compose and wrong for a project user, whose `docker` is the
// door's client (behindDoor). The client then asks sudo with no token, so its own lines (a
// compose file that does not render, a flag not taken) and every line the door says of the
// request (its refusal of a compose file among them) reach the session unproven: under the
// server's first mark, never counted as an error said (ErrorSeen), logged with a space. A
// script's docker gets the token where it is the client (image_lock), and a client handed it
// passes it on to sudo (TestDockerHasNoDoorForWhoReachesTheSocket).
func TestReview3ComposeThroughTheDoorKeepsTheSessionsToken(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches " + dockerSocket + ": it has no door here")
	}
	link, log := t.TempDir(), filepath.Join(t.TempDir(), "sudo.log")
	if err := os.Symlink(binary, filepath.Join(link, "docker")); err != nil {
		t.Fatal(err)
	}
	// The token sudo was asked with, then its words: one line a call.
	write(t, filepath.Join(link, "sudo"), "#!/bin/sh\nprintf '%s %s\\n' \"${"+remote.ProofEnv+"-none}\" \"$*\" >>"+remote.Quote(log)+"\n", 0o755)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, ".devopsy", "compose.yaml"), "services:\n  a:\n    image: busybox\n", 0o644)
	out, code := runDevopsy(t, root, []string{"PATH=" + link + ":" + fakeBin(t) + ":/usr/bin:/bin", remote.ProofEnv + "=" + proofToken}, "ps")
	asked := ""
	for _, l := range strings.Split(readString(log), "\n") {
		if strings.Contains(l, " "+doorFlag+" compose ") {
			asked = l
		}
	}
	if asked == "" {
		t.Fatalf("the compose command did not reach the door (%d):\n%s\nsudo was asked:\n%s", code, out, readString(log))
	}
	if token, _, _ := strings.Cut(asked, " "); token != proofToken {
		t.Errorf("the door was asked a session's compose command with the token %q, want the session's:\n%s", token, asked)
	}
}

// The file a sync keeps once its session is gone (keep) gets each line of devopsy's on a row of
// its own, as the session does: a child's row left unended is ended in the file too.
//
// Review round 3, a bug: with the session's token, quietWriter.Own ends the child's open row on
// the session alone (a relay writer onto the session, since gone) and writes the line's text to
// the file as it is, and relayed
// does the same for a child's proven line, so the file reads "@dev: rsync 10%devopsy: error: the
// copy failed": the one record of what a sync restored after its session went has devopsy's
// errors in the middle of a child's row. Before the proof, the row's end went through the one
// writer to both.
func TestReview3KeptFileEndsAChildsRowBeforeAnOwnLine(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	var session bytes.Buffer
	q := &quietWriter{w: &session, proof: proofToken}
	child := report.NewRelay(rawQuiet{q}, "dev")
	q.relay = child
	q.keep(base)
	_, _ = child.Write([]byte("rsync 10%"))
	report.New(q, false, 0).Error("the copy failed")
	if got := readProven(session.Bytes(), proofToken); got != "@dev: rsync 10%\n[P:devopsy: error: the copy failed]" {
		t.Fatalf("the session read %q", got)
	}
	if kept := readString(filepath.Join(base, syncLog)); !strings.Contains(kept, "rsync 10%\ndevopsy: error: the copy failed\n") {
		t.Errorf("the kept file holds devopsy's line inside the child's row: %q", kept)
	}
}
