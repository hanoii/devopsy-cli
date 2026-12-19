package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 2 (Mythos) of fix/sync-run-step. Each test says what it keeps true; one that
// fails on the branch names the bug it proves.

// BUG (round 2): the record's make lines are made two ways. A settle and the next finish go
// make them with their dependencies (makeServices, startOpts.deps: "as an up would make them"),
// the record's step after a run step without (startLeftDown: up -d --no-deps --wait). So a
// reset whose finish could not make app, which depends on a service outside the child's set
// (db, unlabeled, its container gone with the wipe), and whose run step ups nothing, ends ok
// with app made alone, its dependency never made: the finish's own create, a moment before,
// and the settle that would have followed, both make it.
func TestReview2MythosStartLeftMakesAMakeLineWithItsDependencies(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// db carries no data and no label on either side: app's dependency alone, which an up of
	// app makes with it, as Compose does (FAKE_UP_DEPS), unless --no-deps.
	s.labels("FAKE_DB=none\nFAKE_UP_DEPS=1")
	// The finish's create fails once, nothing made: app is left to make (its make line).
	failed := filepath.Join(t.TempDir(), "create-failed")
	write(t, s.log+".shop-dev", `FAKE_DB=none
FAKE_UP_DEPS=1
case "$*" in
  *" up -d --wait "*) [ -e '`+failed+`' ] || { : >'`+failed+`'; exit 1; } ;;
esac
`, 0o644)
	from := len(activityLines(t, host))
	out, code := s.run(nil, "@dev", "--reset", "--yes")
	ls := activityLines(t, host)[from:]
	if !fileExists(failed) || len(notesOf(ls, activity.KindLeftDown, "shop/dev")) == 0 {
		t.Fatalf("the finish's create did not fail and leave app to make, the case is not staged (%d):\n%s", code, out)
	}
	end := syncEnd(ls, activity.KindReset, "shop/dev")
	down := fakeDown(s, "shop-dev")
	if end == nil || slices.Contains(down, "app") {
		t.Fatalf("the record's step did not make app (%d), its end %+v, %v down:\n%s", code, end, down, out)
	}
	if slices.Contains(down, "db") {
		t.Errorf("a reset whose finish could not make app ended %s (%d) with app made by the record's step and db, which app depends on, without a container: the finish's create and a settle make a make line with its dependencies\n%s", end.Result, code, out)
	}
}

// BUG (round 2), to decide: the record's step after a plain release's run step now judges what
// the run step itself started. A release snapshot stops db, the run step starts everything, and
// db runs unhealthy by its own healthcheck: before, the step found nothing down (nothing exited,
// nothing without a container), dropped the snapshot's stop lines and the release ended ok, as
// the same release without a release snapshot still does. Now it ends live-services-down, exit
// 1, saying db did not start again and offering an up -d that changes nothing of a running
// container, and db's stop line stays in the record, so every settle after it starts a service
// that runs, waits on its health and warns. A service still starting (a long start period) is
// waited for there too, in silence, for up to healthyTimeout, then read the same way.
func TestReview2MythosAReleaseSnapshotsStopsStartedByTheRunStep(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	startFaultsDocker(t, s)
	s.envConfig("prod", "{snapshots: {release: true, mirror: true}}")
	s.releaseProd(nil)
	s.releaseProd(nil)
	s.waitReleaseTars()
	from := len(activityLines(t, host))
	// The run step ups every service; db, running, is unhealthy wherever its health is asked.
	out, code := s.run([]string{"FAKE_DEPLOY_UP=1", "FAKE_DB_UNHEALTHY=shop-prod"}, "@prod", "--release")
	s.waitReleaseTars()
	if down := heldDown(s, "shop-prod"); len(down) > 0 {
		t.Fatalf("the run step left %v stopped, the case is not staged (%d):\n%s", down, code, out)
	}
	end := syncEnd(activityLines(t, host)[from:], activity.KindRelease, "shop/prod")
	rec := readString(filepath.Join(s.root, "shop", "prod", syncState))
	if end == nil || code != 0 || end.Result != activity.ResultOK || strings.Contains(rec, "stop ") {
		t.Errorf("a release whose run step started all its snapshot stopped, db running unhealthy (%d): its end %+v, the record %q; want it ok with nothing recorded, as with no release snapshot: nothing devopsy stopped is stopped, and nothing it can start\n%s", code, end, rec, out)
	}
}

// BUG (round 2): a holder whose run step fails with its script alive removes its own mark
// whatever made the step fail. An activation's failure path, which that removal says it follows,
// keeps its mark when the step failed while Docker does not answer (the machine shutting down,
// whose stop ended the run step, or the daemon gone: "left as one cut off past its switch"). So
// a sync whose run step a shutdown ended leaves no mark: after the boot --status and --releases
// name nothing cut, a reload goes through, and the operator, whose session went with the
// machine and whose hint is --status, is told nothing of a run step that did not finish.
func TestReview2MythosHolderRunStepFailedWithoutDockerKeepsItsMark(t *testing.T) {
	t.Parallel()
	s, _ := activitySetup(t)
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	// Docker answers nothing once the file is there: the run step makes it as it starts
	// (FAKE_DEPLOY_WAIT, let go at once), then fails (FAKE_FAIL_DEPLOY).
	gone := filepath.Join(t.TempDir(), "docker-gone")
	s.fake("docker", "#!/bin/sh\n[ ! -e "+remote.Quote(gone)+" ] || { echo 'Cannot connect to the Docker daemon' >&2; exit 1; }\nexec "+remote.Quote(filepath.Join(shared, "docker"))+" \"$@\"\n")
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	write(t, gone+".go", "", 0o644)
	out, code := s.run([]string{"FAKE_DEPLOY_WAIT=" + gone, "FAKE_FAIL_DEPLOY=1"}, "@dev", "--sync", "--yes")
	if code != 3 || !fileExists(gone) || !strings.Contains(out, "run step failed (3)") {
		t.Fatalf("the holder's run step did not fail with Docker gone, the case is not staged (%d):\n%s", code, out)
	}
	a := remote.ParseActivating(readString(filepath.Join(s.root, "shop", "dev", remote.ActivatingFile)))
	if a == nil || !a.BySync() {
		t.Errorf("a holder whose run step failed while Docker does not answer left the mark %+v: want its own kept, as an activation keeps its own then, for --status to name once Docker answers again\n%s", a, out)
	}
}
