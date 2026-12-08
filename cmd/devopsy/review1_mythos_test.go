package main

import (
	"os"
	"os/exec"
	"path/filepath"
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
