package main

import (
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// review1MythosDocker replaces s's docker with the setup's own (syncBinOnce) but for:
//   - FAKE_START_EXITS=<project>: a compose start of that project's services goes through, as
//     Docker's does, and each service it started is exited again at once, as one whose image
//     refuses the data it finds is;
//   - FAKE_DB_UNHEALTHY=<project>: that project's db, running, is unhealthy wherever its
//     health is asked with its name (waitHealthy's ps);
//   - FAKE_START_KILLED=<file>, beside FAIL_START=<project>: that project's first start fails
//     as FAIL_START's does and makes the file, and every start after it kills its devopsy
//     outright instead (FAKE_KILL_START: SIGKILL, the OOM killer), making <file>.killed first.
func review1MythosDocker(t *testing.T, s *syncSetup) {
	t.Helper()
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	s.fake("docker", `#!/bin/sh
real=`+remote.Quote(filepath.Join(shared, "docker"))+`
p=${COMPOSE_PROJECT_NAME:-}
starts= health=
if [ "$1" = compose ] && [ -n "$p" ]; then
  case " $* " in
    *" start "?*) starts=1 ;;
    *" ps --all --format json "?*) health=1 ;;
  esac
fi
if [ -n "$starts" ] && [ "${FAKE_START_EXITS:-}" = "$p" ]; then
  "$real" "$@" || exit $?
  w=0
  for a; do
    [ "$w" != 1 ] || echo "$a" >>"$DOCKER_LOG.stopped.$p"
    [ "$a" != start ] || w=1
  done
  exit 0
fi
if [ -n "$health" ] && [ "${FAKE_DB_UNHEALTHY:-}" = "$p" ]; then
  "$real" "$@" | sed 's/"Service":"db","State":"running","Health":"healthy"/"Service":"db","State":"running","Health":"unhealthy"/'
  exit 0
fi
if [ -n "$starts" ] && [ -n "${FAKE_START_KILLED:-}" ] && [ "${FAIL_START:-}" = "$p" ]; then
  if [ -e "$FAKE_START_KILLED" ]; then
    : >"$FAKE_START_KILLED.killed"
    FAKE_KILL_START=1 exec "$real" "$@"
  fi
  : >"$FAKE_START_KILLED"
fi
exec "$real" "$@"
`)
}

// review1MythosChild is an activity setup with the fake above, prod released and dev, its
// child, released once without a sync.
func review1MythosChild(t *testing.T) (*syncSetup, string) {
	t.Helper()
	s, host := activitySetup(t)
	review1MythosDocker(t, s)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	return s, host
}

// review1MythosDown is what the fake holds down of project, sorted, each once.
func review1MythosDown(s *syncSetup, project string) []string {
	down := fakeDown(s, project)
	slices.Sort(down)
	return slices.Compact(down)
}

// Review round 1 (Mythos), a bug: the record's one step after a run step (startRecorded,
// startLeftDown) takes for started whatever compose start took, and whatever is not exited.
// A service that exits again right after its start is only warned of (waitHealthy's failure
// is no "down"), and one that runs unhealthy is not looked at (planStarts' exited): both are
// dropped from the record and the operation ends ok, exit 0, where the sync's finish, by the
// same waitHealthy, had just counted them left down and sent the sync on to its run step for
// that. Decided 19 made this step the only thing between a finish that left services down and
// an end that says ok: before it, a sync ended live-services-down there and a release that
// syncs rolled back. A release snapshot's stops go the same way (release-record done, on main
// too): the fix is the helper's, for its three callers. Each should end live-services-down
// naming what is down, exit 1, the record keeping it for whatever takes the lock next.
func TestReview1MythosStartLeftTakesWhatIsNotUpForStarted(t *testing.T) {
	t.Parallel()
	t.Run("a release snapshot's stops exit again once started", func(t *testing.T) {
		t.Parallel()
		s, host := activitySetup(t)
		review1MythosDocker(t, s)
		s.envConfig("prod", "{snapshots: {release: true, mirror: true}}")
		s.releaseProd(nil)
		s.releaseProd(nil)
		s.waitReleaseTars()
		from := len(activityLines(t, host))
		out, code := s.run([]string{"FAKE_START_EXITS=shop-prod"}, "@prod", "--release")
		s.waitReleaseTars()
		down := review1MythosDown(s, "shop-prod")
		if len(down) == 0 || !strings.Contains(out, "is exited after starting") {
			t.Fatalf("no service exited again past the run step, the case is not staged (%d), %v down:\n%s", code, down, out)
		}
		end := syncEnd(activityLines(t, host)[from:], activity.KindRelease, "shop/prod")
		if end == nil || code != 1 || end.Result != activity.ResultLiveServicesDown || !slices.Equal(end.Down, down) {
			t.Errorf("a release whose snapshot's stops exited again once started (%d): its end %+v, %v down\n%s", code, end, down, out)
		}
		rec := readString(filepath.Join(s.root, "shop", "prod", syncState))
		for _, d := range down {
			if !strings.Contains(rec, "stop "+d+" ") {
				t.Errorf("%s is down, and not in the record %q", d, rec)
			}
		}
	})
	t.Run("a sync's service runs unhealthy", func(t *testing.T) {
		t.Parallel()
		s, host := review1MythosChild(t)
		from := len(activityLines(t, host))
		out, code := s.run([]string{"FAKE_DB_UNHEALTHY=shop-dev"}, "@dev", "--sync", "--yes")
		ls := activityLines(t, host)[from:]
		if len(notesOf(ls, activity.KindLeftDown, "shop/dev")) == 0 || !strings.Contains(out, "db is unhealthy after starting") {
			t.Fatalf("the finish did not count db left down, the case is not staged (%d):\n%s", code, out)
		}
		end := syncEnd(ls, activity.KindSync, "shop/dev")
		if end == nil || code != 1 || end.Result != activity.ResultLiveServicesDown || !slices.Contains(end.Down, "db") {
			t.Errorf("a sync whose finish counted db left down, unhealthy, and still is past its run step (%d): its end %+v\n%s", code, end, out)
		}
		if rec := readString(filepath.Join(s.root, "shop", "dev", syncState)); !strings.Contains(rec, "stop db ") {
			t.Errorf("db is unhealthy still, and not in the record %q", rec)
		}
	})
}

// Review round 1 (Mythos), a bug: syncBlock empties act_down once it noted what the finish
// left down, counting on --sync-services start-left to name what stays down after the run
// step. A start-left that ends any other way than 0 or LeftDownExit (its devopsy killed
// outright as it starts them, its record or its LeftDownFile not written on a full disk) is
// swallowed (|| act_left_down $? || true, which answers only LeftDownExit): the script knew
// services were down, nothing said they started, and the sync ends ok, exit 0, with them
// down. A restore's restored ends live-step-failed on such an exit. It should not end ok.
func TestReview1MythosStartLeftKilledEndsOK(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, kind string
		args       []string
	}{
		{"a sync", activity.KindSync, []string{"--sync", "--yes"}},
		{"a release that syncs", activity.KindRelease, []string{"--release-sync", "--yes"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, host := review1MythosChild(t)
			failed := filepath.Join(t.TempDir(), "start-failed")
			from := len(activityLines(t, host))
			out, code := s.run([]string{"FAIL_START=shop-dev", "FAKE_START_KILLED=" + failed}, append([]string{"@dev"}, c.args...)...)
			ls := activityLines(t, host)[from:]
			down := review1MythosDown(s, "shop-dev")
			if !fileExists(failed+".killed") || len(down) == 0 || len(notesOf(ls, activity.KindLeftDown, "shop/dev")) == 0 {
				t.Fatalf("start-left's devopsy was not killed with services down, the case is not staged (%d), %v down:\n%s", code, down, out)
			}
			if end := syncEnd(ls, c.kind, "shop/dev"); end == nil || code == 0 || end.Result == activity.ResultOK {
				t.Errorf("%s whose start-left was killed, %v down (%d): its end %+v\n%s", c.name, down, code, end, out)
			}
		})
	}
}

// Review round 1 (Mythos), a bug: an end carries the services its operation left down
// whatever its result (internals/activity.md), but syncBlock empties act_down once the finish
// noted them, so a run step that fails after it ends live-step-failed (a sync) or rolled-back
// (a release that syncs, which before the branch rolled back with them on its end) naming
// none, with nothing started after it: the services are down, the record names them, and the
// end of the operation that left them so does not.
func TestReview1MythosRunStepFailedEndNamesNoneDown(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, kind, result string
		args               []string
	}{
		{"a sync", activity.KindSync, activity.ResultLiveStepFailed, []string{"--sync", "--yes"}},
		{"a release that syncs", activity.KindRelease, activity.ResultRolledBack, []string{"--release-sync", "--yes"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, host := review1MythosChild(t)
			from := len(activityLines(t, host))
			out, code := s.run([]string{"FAIL_START=shop-dev", "FAKE_FAIL_ONCE=" + filepath.Join(t.TempDir(), "failed-once")}, append([]string{"@dev"}, c.args...)...)
			ls := activityLines(t, host)[from:]
			down := review1MythosDown(s, "shop-dev")
			end := syncEnd(ls, c.kind, "shop/dev")
			if end == nil || code != 3 || end.Result != c.result || len(down) == 0 {
				t.Fatalf("no run step failed after a finish that left services down, the case is not staged (%d), its end %+v, %v down:\n%s", code, end, down, out)
			}
			if !slices.Equal(end.Down, down) {
				t.Errorf("%s whose run step failed after its finish left %v down: its end names %v", c.name, down, end.Down)
			}
		})
	}
}

// Review round 1 (Mythos), sound: a holder killed outright in its run step after a finish
// that left services down leaves one state, its mark (the data the parent's, its run step
// perhaps not run) and its record's stop lines, each read for what it is: --status says both,
// and the next sync starts what the record names, runs its run step and clears the mark,
// nothing left down.
func TestReview1MythosHolderCutInItsRunStepWithServicesDown(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("FAKE_KILL_RUN reads /proc")
	}
	s, host := review1MythosChild(t)
	dev := filepath.Join(s.root, "shop", "dev")
	mark := filepath.Join(dev, remote.ActivatingFile)
	killed := filepath.Join(t.TempDir(), "killed")
	from := len(activityLines(t, host))
	out, _ := s.run([]string{"FAIL_START=shop-dev", "FAKE_KILL_RUN=" + killed}, "@dev", "--sync", "--yes")
	down := review1MythosDown(s, "shop-dev")
	if !fileExists(killed) || len(down) == 0 {
		t.Fatalf("the holder was not killed in its run step with services down, the case is not staged, %v down:\n%s", down, out)
	}
	a := remote.ParseActivating(readString(mark))
	if a == nil || a.Kind != activity.KindSync || "releases/"+a.ID != s.current("dev") {
		t.Errorf("the holder killed in its run step left the mark %q, want its kind on the current release", readString(mark))
	}
	rec := readString(filepath.Join(dev, syncState))
	for _, d := range down {
		if !strings.Contains(rec, "stop "+d+" ") {
			t.Errorf("%s is down, and not in the record %q", d, rec)
		}
	}
	if fileExists(filepath.Join(dev, remote.LeftDownFile)) || fileExists(filepath.Join(dev, remote.SyncTakenFile)) || fileExists(filepath.Join(dev, remote.SyncIncompleteFile)) {
		t.Errorf("the cut holder left a file of its sync beside its mark and its record")
	}
	if status, _ := s.run(nil, "@dev", "--status"); !strings.Contains(status, "was cut off past its copy") {
		t.Errorf("--status on it does not say the cut:\n%s", status)
	}
	if notes := notesOf(activityLines(t, host)[from:], activity.KindLeftDown, "shop/dev"); len(notes) != 1 || !slices.Equal(notes[0].Down, down) {
		t.Errorf("its left-down notes %+v, want one naming %v", notes, down)
	}
	again, code := s.run(nil, "@dev", "--sync", "--yes")
	if left := review1MythosDown(s, "shop-dev"); code != 0 || len(left) != 0 || fileExists(mark) {
		t.Errorf("the next sync (%d) left %v down, its mark %q:\n%s", code, left, readString(mark), again)
	}
	ls := activityLines(t, host)[from:]
	var cut *activity.Line
	for i, l := range ls {
		if l.Kind == activity.KindSync && l.Env == "shop/dev" && l.Phase == activity.PhaseEnd && l.Result == activity.ResultCut {
			cut = &ls[i]
		}
	}
	if end := syncEnd(ls, activity.KindSync, "shop/dev"); cut == nil || cut.At != activity.AtCopied || end == nil || end.Result != activity.ResultOK {
		t.Errorf("the cut holder's end %+v, want cut past its copy, and the next sync's %+v, want ok", cut, end)
	}
}
