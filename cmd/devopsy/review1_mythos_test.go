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

// Review round 1 (Mythos), bug: the sweep words a cut from the activating mark alone, never
// from current, which --status reads with it (StatusScript says a cut only where the mark's
// release is current). An activation killed between its mark's write and its switch (goLive
// writes the mark, then make_current; a make_current that fails ends there too, act_ph=live
// leaving the end to the sweep) is swept as "cut off past its switch: its run step may not
// have run", while current is still the release before, nothing live changed and --status
// says no cut. The same for a failure's way back: the restart's mark is written before
// make_current "$prev", and a kill between them is swept as cut in the restart of a release
// that never became current again.
func TestReview1MythosSweepMarkOfAReleaseNotCurrent(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	dead := gone.Process.Pid
	for _, c := range []struct {
		name, activating, current string
		not                       string
	}{
		// The mark names r2, the switch never came: current is r1.
		{"a release's mark, before its switch", "r2\trelease\tr1\t\n", "r1", activity.AtSwitch},
		// The restart's mark names r1, the switch back never came: current is still r2.
		{"a restart's mark, before the switch back", "r1\trestart\tr2\t\n", "r2", activity.AtRestart},
	} {
		base := t.TempDir()
		write(t, filepath.Join(base, remote.ActivatingFile), c.activating, 0o600)
		if err := os.Symlink(filepath.Join("releases", c.current, remote.CodeDir), filepath.Join(base, "current")); err != nil {
			t.Fatal(err)
		}
		record := filepath.Join(base, activity.RecordName(activity.KindRelease, dead))
		write(t, record, `{"t":"2026-12-01T14:02:11.412Z","kind":"release","phase":"start","release":"r2","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
		before := len(activityLines(t, host))
		if out, code := activityWrite(t, env, "sweep", base); code != 0 || out != "" {
			t.Fatalf("%s (%d): %q", c.name, code, out)
		}
		ls := activityLines(t, host)
		if len(ls) != before+1 {
			t.Fatalf("%s: %d lines, want one more", c.name, len(ls)-before)
		}
		if l := ls[len(ls)-1]; l.Result != activity.ResultCut || l.At == c.not {
			t.Errorf("%s: the cut's end says at=%q (%q) with current %s, where --status says no cut: the mark's release is not current", c.name, l.At, l.Msg, c.current)
		}
	}
}

// Review round 1 (Mythos), bug: a --no-code restore whose run step fails ends as down
// (RestoreDataScript's act_result down run), and down's words are a first release's, "nothing
// is current" (operationWords, docs/activity.md's table too), while a --no-code restore
// switches nothing: the release it restored under is still current, its services taken down
// and the restore marked. The log's line states a state the environment is not in.
func TestReview1MythosRestoreDataDownSaysNothingCurrent(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("no snapshot taken (%d):\n%s", code, out)
	}
	before := len(activityLines(t, host))
	out, code = s.run([]string{"FAKE_FAIL_DEPLOY=1"}, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
	if code == 0 {
		t.Fatalf("a --no-code restore whose run step fails went through:\n%s", out)
	}
	var end *activity.Line
	for _, l := range activityLines(t, host)[before:] {
		if l.Kind == activity.KindRestoreData && l.Phase == activity.PhaseEnd {
			end = &l
		}
	}
	if end == nil {
		t.Fatalf("no end of the restore:\n%s", out)
	}
	if cur := s.current("prod"); cur != "" && strings.Contains(end.Msg, "nothing is current") {
		t.Errorf("the end (%s) says %q, and current is %s", end.Result, end.Msg, cur)
	}
}

// Review round 1 (Mythos), bug: a step of the project's that fails before the switch (a
// before or a prepare step, through not_live naming it) sets no result, so its end comes from
// the script's exit by state (actByState), which reads the step's own exit code as devopsy's:
// a prepare step that exits 75 ends the release as busy, "gave up waiting for a lock, nothing
// changed", and one that exits 130 as cancelled, where a step ran and failed (failed, its step
// and its code, as for any other code: the agreed table's "not_live from a step").
func TestReview1MythosAStepsExitIsNoLockWait(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	write(t, filepath.Join(s.dot, "commands", "slow"), "#!/bin/sh\n## Description: a prepare step that fails\nexit \"${FAKE_PREPARE_EXIT:-0}\"\n", 0o755)
	for _, code := range []int{7, 75, 130} {
		before := len(activityLines(t, host))
		out, got := s.run([]string{"FAKE_PREPARE_EXIT=" + strconv.Itoa(code)}, "@slow", "--release")
		if got != code {
			t.Fatalf("a prepare step exiting %d: the release exits %d\n%s", code, got, out)
		}
		var end *activity.Line
		for _, l := range activityLines(t, host)[before:] {
			if l.Kind == activity.KindRelease && l.Phase == activity.PhaseEnd {
				end = &l
			}
		}
		if end == nil {
			t.Fatalf("a prepare step exiting %d: no end\n%s", code, out)
		}
		if end.Result != activity.ResultFailed || end.Step != "prepare" || end.Exit == nil || *end.Exit != code {
			t.Errorf("a prepare step exiting %d ends the release as %s (step %q): %q, want failed in its prepare step", code, end.Result, end.Step, end.Msg)
		}
	}
}

// Review round 1 (Mythos), bug: --activity's own help was left as it was before --follow and
// the operations: its usage line has no --follow (a usage error shows that line too, so
// "--activity --since" alone is answered with a usage that omits a word it takes), and its
// text says the log holds "a line when an operation ends" with nothing of --follow, while
// cli.Flags' entry, docs/activity.md and the skill were changed.
func TestReview1MythosActivityHelpNamesFollow(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if out, code := runDevopsy(t, dir, nil, "--activity", "--help"); code != 0 || !strings.Contains(out, "--follow") {
		t.Errorf("--activity --help (%d) never names --follow:\n%s", code, out)
	}
	if out, code := runDevopsy(t, dir, nil, "--activity", "--since"); code != 2 || !strings.Contains(out, "[--follow]") {
		t.Errorf("a usage error of --activity (%d), its usage without --follow:\n%s", code, out)
	}
}
