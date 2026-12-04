package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Bug (round 4, opus): a first release whose run step failed is taken down past its switch
// (failure: firstDown, then current removed, act_result down, its error said, then its
// activating mark removed). Killed outright after current is gone and before its mark goes,
// it is swept as cut "before its switch: nothing live changed": the mark names its release,
// which went live, but with nothing current the sweep finds no cut past a switch (CutLines
// says one only for a mark whose release is current) and falls through to before.
func TestReview4FirstReleaseDownSweptPastItsSwitch(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	dead := goneProcess(t)
	base := t.TempDir()
	// Its activating mark (no release before it), no current: the run step failed, what it
	// started taken down, current removed.
	write(t, filepath.Join(base, remote.ActivatingFile), "r1\trelease\t\t\n", 0o600)
	record := filepath.Join(base, activity.RecordName(activity.KindRelease, dead))
	write(t, record, `{"t":"2026-12-01T14:02:11.412Z","kind":"release","phase":"start","release":"r1","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
	if out, code := sweepOf(t, env, base); code != 0 || out != "" {
		t.Fatalf("(%d): %q", code, out)
	}
	ls := activityLines(t, host)
	if len(ls) != 1 || ls[0].Result != activity.ResultCut {
		t.Fatalf("%+v", ls)
	}
	if _, err := os.Lstat(filepath.Join(base, "current")); err == nil {
		t.Fatal("current is there")
	}
	if ls[0].At == activity.AtBefore {
		t.Errorf("a first release taken down past its switch, then killed, is swept as cut before its switch (at %q): %q", ls[0].At, ls[0].Msg)
	}
}
