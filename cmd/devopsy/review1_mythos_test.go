package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 1 of feat/activity-data (Mythos): each test here fails on a bug the round found,
// named in its comment. One more, found by both reviewers, has its test in the Opus reviewer's
// file alone (TestReview1OpusPlainTakeCancelledWithItsSnapshotInPlace): a take with neither a
// mirror nor reflinks ended cancelled with its snapshot in place.

// Bug: --snapshot-step remove starts its operation without catching signals (runSnapshotsRemove
// has no interruptible, where every other Go operation starts once it catches or ignores them),
// the cause the Opus reviewer's test proves with a SIGTERM
// (TestReview1OpusSnapshotRemoveSignalledEndsItself). This is the path a session's end takes,
// the removal's script having no watcher: its session gone (a Ctrl-C at the operator while it
// removes, or while its script waited for the snapshot lock), its next line breaks on its
// stderr and SIGPIPE kills it, here before it removed anything: its start is left with no end,
// until a release's or a sync's sweep ends it cut, its own lock never sweeping it.
//
// A removal whose session is gone ends its operation itself.
func TestReview1MythosRemovalEndsWhenItsSessionIsGone(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("a take (%d):\n%s", code, out)
	}
	prod := filepath.Join(s.root, "shop", "prod", "current")
	// The session's stderr and stdout, their reader gone.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	cmd := exec.Command(binary, remote.SnapshotStepFlag, "remove", m[1])
	cmd.Dir = prod
	cmd.Env = append(append([]string{}, s.env...), "PWD="+prod, "COMPOSE_PROJECT_NAME=shop-prod")
	cmd.Stdout, cmd.Stderr = w, w
	before := len(activityLines(t, host))
	_ = cmd.Run()
	w.Close()
	var starts, ends []activity.Line
	for _, l := range activityLines(t, host)[before:] {
		switch {
		case l.Kind != activity.KindSnapshotRemove:
		case l.Phase == activity.PhaseStart:
			starts = append(starts, l)
		case l.Phase == activity.PhaseEnd:
			ends = append(ends, l)
		}
	}
	if len(starts) != 1 {
		t.Fatalf("the removal (%s) wrote %d starts", cmd.ProcessState, len(starts))
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(prod), activity.RecordPrefix+activity.KindSnapshotRemove+".*"))
	if len(ends) != 1 {
		t.Errorf("a removal whose session is gone (%s) wrote %d ends, its record left for a sweep: %v", cmd.ProcessState, len(ends), left)
	}
}

// Bug: the sweep takes a cut import's mark for its own by its op alone (sweptAt's import case,
// ownMark), and a data hook's own import runs in its sync's op (the sync's id). Killed inside a
// sync whose holder then marks the child (its own mark, over the import's), or with the sync's
// files no holder settled, it is ended cut in its own write, "nothing runs on it until an import
// of <service> completes": the mark is the sync's, an import of that service is refused on it,
// and only a sync completes it.
//
// A cut import is in its write, an import completing it, only by an import's mark of its
// service: under its sync's mark its cut says neither that, nor that nothing changed (it may
// have written before the holder marked), and with the sync's files alone and no mark it never
// wrote.
func TestReview1MythosSweepTellsAnImportsMarkFromItsSyncs(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	const op = "1764597611.3fa2c1"
	dead := goneProcess(t)
	for _, c := range []struct {
		what  string
		state func(base string)
		never []string
	}{
		{"its sync's mark", func(base string) {
			write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "vm1:prod", remote.IncompleteCopy, "the copy from vm1:prod did not complete", op), 0o600)
		}, []string{activity.AtData, activity.AtBefore}},
		{"its sync's files no holder settled", func(base string) {
			write(t, filepath.Join(base, remote.SyncStartedFile), "vm1:prod "+op+"\n", 0o600)
		}, []string{activity.AtData}},
	} {
		base := t.TempDir()
		c.state(base)
		if err := os.Symlink(filepath.Join("releases", "r1", remote.CodeDir), filepath.Join(base, "current")); err != nil {
			t.Fatal(err)
		}
		record := filepath.Join(base, activity.RecordName(activity.KindImport, dead))
		write(t, record, `{"t":"2026-12-01T14:02:11.412Z","op":"`+op+`","kind":"import","phase":"start","env":"shop/dev","service":"app","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
		before := len(activityLines(t, host))
		if out, code := sweepOf(t, env, base); code != 0 || out != "" {
			t.Fatalf("(%d): %q", code, out)
		}
		ls := activityLines(t, host)
		if len(ls) != before+1 || ls[len(ls)-1].Result != activity.ResultCut {
			t.Fatalf("a hook's import killed inside its sync, %s left: %d lines more, want its cut", c.what, len(ls)-before)
		}
		if l := ls[len(ls)-1]; slices.Contains(c.never, l.At) {
			t.Errorf("a hook's import killed inside its sync, %s left: cut at %q, %q", c.what, l.At, l.Msg)
		}
	}
}
