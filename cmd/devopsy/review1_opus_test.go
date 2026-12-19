package main

import (
	"path/filepath"
	"regexp"
	"slices"
	"testing"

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
