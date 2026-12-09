package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// An edit of the project's variables checks the change in each environment under that
// environment's own release lock (va_apply), whose sweep ends that environment's cut destroys
// too (Decided 93). docs/activity.md says a cut destroy is ended "never [by] an edit of a
// project's or an instance's variables", which this behavior contradicts: only the level's own
// lock sweeps none.
func TestReview3LevelEditSweepsEachEnvironmentsDestroys(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	dead := goneProcess(t)
	dir := destroysOf(s, "prod")
	write(t, filepath.Join(dir, activity.RecordName(activity.KindDestroy, dead)),
		`{"t":"`+activity.Time(time.Now().Add(-time.Minute))+`","op":"1764597611.3fa2c1","kind":"destroy","phase":"start","env":"shop/prod","at":"`+activity.AtDestroying+`","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
	before := len(activityLines(t, host))
	if out, code := s.run([]string{"X=1"}, "@prod", "--vars-project", "set", "X"); code != 0 {
		t.Fatalf("--vars-project set (%d):\n%s", code, out)
	}
	e := destroyEndOf(activityLines(t, host)[before:], dead)
	if e == nil || e.Result != activity.ResultCut || e.At != activity.AtDestroying {
		t.Errorf("an edit of the project's variables, checking prod under prod's lock, ends prod's destroy cut past its gate with %+v; want it cut at %s", e, activity.AtDestroying)
	}
	if fileExists(dir) {
		t.Errorf("the destroys' directory %s stayed once the edit's sweep of prod emptied it", dir)
	}
}

// Bug: a destroy whose snapshots are under the server's snapshot root, outside the environment's
// directory, that fails removing them (once the directory went, at removed in its record) ends
// failed in its remove step, worded "--destroy again removes the rest". It does not: with no
// environment left, a --destroy again takes the branch that frees the uid alone, and the
// snapshots stay for good, with nothing that says so (a cut there, at removed, is worded as its
// uid's claim alone). Here the rest is made removable before the rerun, as an admin would.
func TestReview3DestroyAgainRemovesTheSnapshotsLeft(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	snapRoot := filepath.Join(filepath.Dir(s.root), "snaps")
	for _, e := range s.env {
		if v, ok := strings.CutPrefix(e, "DEVOPSY_HOME="); ok {
			write(t, filepath.Join(v, "config.yaml"), "releases:\n  root: "+s.root+"\nsnapshots:\n  root: "+snapRoot+"\n", 0o644)
		}
	}
	s.releaseProd(nil)
	snaps := filepath.Join(snapRoot, "shop", "prod")
	// A directory the deploy user cannot empty, hidden from the images' glob ($snaps/*), so only
	// the snapshots' own rm -rf meets it.
	stuck := filepath.Join(snaps, ".stuck")
	write(t, filepath.Join(stuck, "f"), "", 0o644)
	if err := os.Chmod(stuck, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stuck, 0o755) })
	before := len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code == 0 {
		t.Fatalf("a destroy whose snapshots could not all go went through:\n%s", out)
	}
	e := syncEnd(activityLines(t, host)[before:], activity.KindDestroy, "shop/prod")
	if e == nil || e.Result != activity.ResultFailed || !strings.Contains(e.Msg, "--destroy again removes the rest") {
		t.Fatalf("the destroy that failed removing its snapshots ends %+v", e)
	}
	if err := os.Chmod(stuck, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code != 0 {
		t.Fatalf("the destroy again (%d):\n%s", code, out)
	}
	if fileExists(snaps) {
		t.Errorf("its end said %q, but the destroy again left %s", e.Msg, snaps)
	}
}

// Bug: a destroy cut while what was left of the environment stayed moved aside is worded "the
// next --destroy here removes it". Outside a destroy (which removes the leftover itself right
// after its sweep), only a taker of the environment's release lock sweeps it, and the
// environment's directory is gone then, so that taker made it again: a release, here. Followed,
// the words remove that release, which Decided 94 keeps every cut destroy's words from offering
// (destroyCutWords' own comment: "None offers a --destroy").
func TestReview3MovedAsideCutSweptByAReleaseOffersNoDestroy(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	dead := goneProcess(t)
	if err := os.Rename(base, base+".rm."+strconv.Itoa(dead)); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(destroysOf(s, "prod"), activity.RecordName(activity.KindDestroy, dead)),
		`{"t":"`+activity.Time(time.Now().Add(-time.Minute))+`","op":"1764597611.3fa2c1","kind":"destroy","phase":"start","env":"shop/prod","at":"`+activity.AtRemoving+`","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
	before := len(activityLines(t, host))
	s.releaseProd(nil)
	e := destroyEndOf(activityLines(t, host)[before:], dead)
	if e == nil || e.Result != activity.ResultCut || e.At != activity.AtMovedAside {
		t.Fatalf("the release that made prod again ends its destroy cut moved aside with %+v", e)
	}
	if !fileExists(filepath.Join(base, "current")) {
		t.Fatalf("prod was not made again")
	}
	if strings.Contains(e.Msg, "--destroy") {
		t.Errorf("a destroy cut moved aside, swept by the release that made prod again (live now), says %q: a --destroy there removes that release", e.Msg)
	}
}
