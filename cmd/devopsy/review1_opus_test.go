package main

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/sources"
)

// startedStepSite is a step startedStep names (internal/remote): the step a live-step-failed
// end carries where starting again what its operation stopped failed (act_result
// live-step-failed <step>).
var startedStepSite = regexp.MustCompile(`\bstartedStep\([^,()]+, [^,]+, "([a-z-]+)"`)

// An end keeps the step its script names, whatever step that is: the steps startedStep gives a
// live-step-failed end (release-record, start-left, restored) reach the line, through the
// writer's form (activity.Formed) as through a project user's claim (activity.Claimed).
//
// Bug, review 1: activity.Steps lacks every step startedStep names, so the deploy user's real
// live-step-failed end loses its step, and so does a project user's; TestStepsAreWhatScriptsName
// reads no startedStep site, so it never saw them.
func TestReview1OpusEndKeepsAStartedStepsStep(t *testing.T) {
	t.Parallel()
	var steps []string
	for _, f := range sources.Go(t, false) {
		for _, m := range startedStepSite.FindAllSubmatch(f.Data, -1) {
			if s := string(m[1]); !slices.Contains(steps, s) {
				steps = append(steps, s)
			}
		}
	}
	if len(steps) == 0 {
		t.Fatal("no step named through startedStep")
	}
	for _, step := range steps {
		env, host := activityHost(t)
		record := filepath.Join(t.TempDir(), activity.RecordName(activity.KindRelease, 4242))
		write(t, record+activity.NewSuffix, "", 0o600)
		for _, args := range [][]string{
			{"start", activity.KindRelease, "--record", record, "--pid", "4242", "--env", "shop/prod"},
			{"end", "--record", record, "--result", activity.ResultLiveStepFailed, "--step", step, "--exit", "1"},
		} {
			if out, code := activityWrite(t, env, args...); code != 0 || out != "" {
				t.Fatalf("%v (%d): %q", args, code, out)
			}
		}
		ls := activityLines(t, host)
		if len(ls) != 2 || ls[1].Result != activity.ResultLiveStepFailed || ls[1].Step != step {
			t.Errorf("a live-step-failed end in %s: %d lines, the last's step %q: %q", step, len(ls), ls[len(ls)-1].Step, ls[len(ls)-1].Msg)
		}
		claim, err := activity.Claimed(activity.Line{Kind: activity.KindRelease, Phase: activity.PhaseEnd, Result: activity.ResultLiveStepFailed, Step: step, Env: "shop/prod"}, "shop")
		if err != nil || claim.Step != step {
			t.Errorf("a project user's live-step-failed end in %s: step %q, %v", step, claim.Step, err)
		}
	}
}

// The admin's --activity of the whole server offers why the last release that failed did by the
// deploy user's own lines: a project user's claim of a failed release never takes the place of
// the admin's own failure, and is never said in devopsy's own words as what happened.
//
// Bug, review 1: activityHints reads claims as it reads facts, so a project user's devopsy (or a
// program of its own) asking for a failed release's end after the admin's own failure makes
// --activity end with "release <claimed> ended failed on shop/prod" as devopsy's info, unmarked,
// and drops the hint to the admin's own failed release.
func TestReview1OpusAClaimTakesNoHintOfTheAdmins(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	now := time.Now().Add(-time.Minute)
	line := func(l activity.Line, at time.Duration) string {
		b, err := activity.Encode(l, now.Add(at), activity.MaxLine)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	own, claimed := "20261201120000", "20261201130000"
	log := line(activity.Line{Op: "1764597611.000001", Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "app/prod", Release: own, User: "devopsy", Pid: 100}, 0) +
		line(activity.Line{Op: "1764597611.000001", Kind: activity.KindRelease, Phase: activity.PhaseEnd, Result: activity.ResultFailed, Step: "run", Env: "app/prod", Release: own, User: "devopsy", Pid: 100}, time.Second) +
		line(activity.Line{As: "devopsy-shop", Project: "00000000000000aa", Claim: true, Op: "1764597611.000002", Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod", Release: claimed, User: "devopsy", Pid: 200}, 2*time.Second) +
		line(activity.Line{As: "devopsy-shop", Project: "00000000000000aa", Claim: true, Op: "1764597611.000002", Kind: activity.KindRelease, Phase: activity.PhaseEnd, Result: activity.ResultFailed, Step: "run", Env: "shop/prod", Release: claimed, User: "devopsy", Pid: 200}, 3*time.Second)
	write(t, filepath.Join(host, activity.Path), log, 0o640)
	c := exec.Command(binary, "--activity")
	c.Env, c.Dir = env, t.TempDir()
	b, _ := c.CombinedOutput()
	out := string(b)
	if c.ProcessState.ExitCode() != 0 || !strings.Contains(out, "--log "+own) || strings.Contains(out, "devopsy: release "+claimed) {
		t.Errorf("--activity (%d):\n%s", c.ProcessState.ExitCode(), out)
	}
}

// A claim is never placed among the notes of the deploy user's operation, whatever op it claims:
// a start and its end pair only within one user (keyOf, its as), and so does a note with its
// operation, a server's (serverOwner) or an environment's (noteOwner).
//
// Bug, review 1: noteOwner and serverOwner match a note to an operation by op alone, so a project
// user's claimed snapshot-pruned note carrying the op of the admin's --gc, written while it runs,
// shows as the gc's own note; the op is a claim's field (claimFields), so the claim picks the row
// it lands under. Knowing a running op of the deploy user's is what it takes.
func TestReview1OpusAClaimIsNoNoteOfTheAdmins(t *testing.T) {
	t.Parallel()
	gc := "1764597611.0000aa"
	es := []activity.Entry{
		{Parsed: true, Line: activity.Line{Op: gc, Kind: activity.KindGC, Phase: activity.PhaseStart, User: "devopsy", Pid: 100}},
		{Parsed: true, Line: activity.Line{Op: gc, Kind: activity.KindSnapshotPruned, Phase: activity.PhaseNote, Env: "shop/prod", Snapshot: "20261201120000",
			As: "devopsy-shop", Project: "00000000000000aa", Claim: true, User: "devopsy", Pid: 200}},
		{Parsed: true, Line: activity.Line{Op: gc, Kind: activity.KindGC, Phase: activity.PhaseEnd, Result: activity.ResultOK, User: "devopsy", Pid: 100}},
	}
	for _, op := range activityOps(es) {
		if op.start != nil && op.start.Line.Kind == activity.KindGC && len(op.notes) > 0 {
			t.Errorf("the admin's --gc holds a claim as its note: %s of %s", op.notes[0].Line.Kind, op.notes[0].Line.As)
		}
	}
}
