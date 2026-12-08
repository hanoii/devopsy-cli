package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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
// service: under its sync's mark its cut says neither that, nor that nothing changed (it wrote
// before the holder marked), and with the sync's files alone and no mark it never wrote.
func TestReview1MythosSweepTellsAnImportsMarkFromItsSyncs(t *testing.T) {
	t.Parallel()
	// A sync whose import hook of db imports app on the child, that import killed outright in
	// its write (the hook sets the fake's kill, which no session carries to it): the holder
	// marks the child, its own mark over the import's, and the import's record stays for the
	// next sweep, an export's here.
	s, host := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\n[ \"$1\" != db ] || devopsy --export app >\"$DOCKER_LOG.app\"\necho \"dump of $1\"\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" != db ] || FAKE_KILL_IMPORT=1 devopsy --import app --yes <\"$DOCKER_LOG.app\"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=stream")
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	dev := filepath.Join(s.root, "shop", "dev")
	records, _ := filepath.Glob(filepath.Join(dev, activity.RecordPrefix+activity.KindImport+".*[0-9]"))
	if m := readMark(dev); code == 0 || m == nil || m.IsImport() || len(records) != 1 {
		t.Fatalf("a sync whose hook's import was killed (%d) left the mark %+v and the records %v: the case is not staged\n%s", code, m, records, out)
	}
	before := len(activityLines(t, host))
	_, said, _ := s.runIO(nil, nil, "@dev", "--export", "app")
	var cut *activity.Line
	for _, l := range activityLines(t, host)[before:] {
		if l.Kind == activity.KindImport && l.Phase == activity.PhaseEnd && l.Result == activity.ResultCut {
			cut = &l
		}
	}
	if cut == nil {
		t.Fatalf("the next export swept no cut import:\n%s", said)
	}
	if cut.At == activity.AtData || cut.At == activity.AtBefore {
		t.Errorf("a hook's import killed in its write inside its sync, the holder's mark over its own: cut at %q, %q", cut.At, cut.Msg)
	}

	// The holder killed with it before the import's first write, the sync's files settled by
	// no one yet: the state alone, as the sweep's own tests stage it.
	env, log := activityHost(t)
	const op = "1764597611.3fa2c1"
	dead := goneProcess(t)
	base := t.TempDir()
	write(t, filepath.Join(base, remote.SyncStartedFile), "vm1:prod "+op+"\n", 0o600)
	if err := os.Symlink(filepath.Join("releases", "r1", remote.CodeDir), filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(base, activity.RecordName(activity.KindImport, dead)), `{"t":"2026-12-01T14:02:11.412Z","op":"`+op+`","kind":"import","phase":"start","env":"shop/dev","service":"app","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
	before = len(activityLines(t, log))
	if out, code := sweepOf(t, env, base); code != 0 || out != "" {
		t.Fatalf("(%d): %q", code, out)
	}
	ls := activityLines(t, log)
	if len(ls) != before+1 || ls[len(ls)-1].Result != activity.ResultCut {
		t.Fatalf("a hook's import killed with its sync's holder, before its first write: %d lines more, want its cut", len(ls)-before)
	}
	if l := ls[len(ls)-1]; l.At == activity.AtData {
		t.Errorf("a hook's import killed with its sync's holder, before its first write, the sync's files left: cut at %q, %q", l.At, l.Msg)
	}
}

// Bug: a removal prunes the release snapshots whose release is gone whatever became of the ids
// it was asked (runSnapshotsRemove's pruneGone), and ends by the asked ids alone: one refused
// (the snapshot a restore that did not complete names) ends refused, "nothing removed", defined
// as before anything changed, and one whose wait for the image lock gave up ends busy, exit 75,
// "nothing changed", each after a snapshot went in that same operation, its snapshot-pruned note
// between the start and that end.
//
// A removal that ends refused removed no snapshot.
func TestReview1MythosRefusedRemovalRemovesNothing(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.snapshotted("prod", "true", false)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	first := strings.TrimPrefix(s.current("prod"), "releases/")
	before := len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--release"); code != 0 {
		t.Fatalf("a second release (%d):\n%s", code, out)
	}
	s.waitReleaseTars()
	// The release snapshot of the first release, taken by the second.
	var held string
	for _, l := range activityLines(t, host)[before:] {
		if l.Kind == activity.KindReleaseSnapshot && l.Phase == activity.PhaseEnd && l.Release == first {
			held = l.Snapshot
		}
	}
	if held == "" || !fileExists(filepath.Join(base, "snapshots", held, remote.SnapshotManifest)) {
		t.Fatalf("no release snapshot of %s in place: %q", first, held)
	}
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil || !fileExists(filepath.Join(base, "snapshots", held, remote.SnapshotManifest)) {
		t.Fatalf("a take (%d), the release snapshot kept:\n%s", code, out)
	}
	// The first release goes (as --releases remove takes it), and a restore of the take did not
	// complete: its snapshot stays until one does.
	if err := os.RemoveAll(filepath.Join(base, "releases", first)); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", m[1], remote.IncompleteRestore, "it failed", ""), 0o644)
	before = len(activityLines(t, host))
	out, _ = s.run(nil, "@prod", "--snapshots", "remove", "--yes", m[1])
	var end *activity.Line
	var pruned []string
	for _, l := range activityLines(t, host)[before:] {
		switch {
		case l.Kind == activity.KindSnapshotRemove && l.Phase == activity.PhaseEnd:
			end = &l
		case l.Kind == activity.KindSnapshotPruned:
			pruned = append(pruned, l.Snapshot)
		}
	}
	if end == nil || end.Result != activity.ResultRefused {
		t.Fatalf("a removal of the snapshot a restore's mark names ended %+v, not refused:\n%s", end, out)
	}
	if !fileExists(filepath.Join(base, "snapshots", held)) || len(pruned) > 0 {
		t.Errorf("a removal ended refused (%q) removed snapshot %s, pruned %v:\n%s", end.Msg, held, pruned, out)
	}
}

// Bug, found staging the one above and older than this branch (main has it): an import on a
// target is refused under a sync's mark (importOnTarget, "only a sync completes it"), a data
// hook's own import inside the sync that completes that mark included. A project whose import
// hook imports another service itself, the hook's own import this branch logs, never syncs
// again once a sync left its mark: the fix its refusal offers is the sync whose hook it refuses.
//
// A sync of a marked child completes it, its hook's own import going on under the mark.
func TestReview1MythosAHooksImportGoesOnUnderItsSyncsMark(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\n[ \"$1\" != db ] || devopsy --export app >\"$DOCKER_LOG.app\"\necho \"dump of $1\"\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" != db ] || devopsy --import app --yes <\"$DOCKER_LOG.app\"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=stream")
	dev := filepath.Join(s.root, "shop", "dev")
	write(t, filepath.Join(dev, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "devopsy@one:prod", remote.IncompleteCopy, "the copy from devopsy@one:prod was cut: the data is partly the parent's, partly what it was", ""), 0o644)
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	imp := syncEnd(activityLines(t, host)[before:], activity.KindImport, "shop/dev")
	if imp == nil {
		t.Fatalf("a sync of a marked child whose import hook imports app itself (%d) wrote no end of that import:\n%s", code, out)
	}
	if code != 0 || imp.Result != activity.ResultOK || readMark(dev) != nil {
		t.Errorf("a sync of a marked child whose import hook imports app itself (%d): the hook's import ended %s (%q), the mark still there %v\n%s", code, imp.Result, imp.Msg, readMark(dev) != nil, out)
	}
}
