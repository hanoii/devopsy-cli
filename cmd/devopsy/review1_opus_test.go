package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// crashOnStart makes db of shop's environment env exit right after it starts, once the file the
// returned path names exists, as a data service whose image crashes on start does: compose
// start succeeds, as Docker's does, and db is exited when looked at; an up that waits naming db
// fails, as compose's --wait does. Through the fake docker's file for that project, which it
// sources on every call.
func crashOnStart(s *syncSetup, env string) string {
	s.t.Helper()
	on := filepath.Join(s.t.TempDir(), "crash")
	write(s.t, s.log+".shop-"+env, `if [ -e '`+on+`' ]; then
  cr_stopped="$DOCKER_LOG.stopped.${COMPOSE_PROJECT_NAME:-}"
  case "$*" in
    *" start "*)
      cr_w= cr_db=
      for cr_a; do
        if [ -n "$cr_w" ]; then
          grep -vx "$cr_a" "$cr_stopped" >"$cr_stopped.new" 2>/dev/null; mv "$cr_stopped.new" "$cr_stopped"
          [ "$cr_a" != db ] || cr_db=1
        fi
        [ "$cr_a" != start ] || cr_w=1
      done
      [ -z "$cr_db" ] || echo db >>"$cr_stopped"
      exit 0 ;;
    *" up -d --wait "*" db"*|*" up -d --no-deps --wait "*" db"*) exit 1 ;;
    *" up -d") : >"$cr_stopped"; rm -f "$DOCKER_LOG.down.${COMPOSE_PROJECT_NAME:-}"; echo db >>"$cr_stopped"; exit 0 ;;
  esac
fi
`, 0o644)
	return on
}

// Review round 1 (Opus), a bug: a service that exits right after its start (its image crashes
// on the data) is no service started. The sync's finish counts it left down (restoreServices'
// waitHealthy fails), and the sync goes on to its run step (sync_left); the record's one step
// after it (--sync-services start-left, startRecorded) then starts it once more, the start
// succeeds, the wait fails, and startLeftDown only warns of that: the service is dropped from
// the record and the sync ends ok, exit 0, a release that syncs goes live ok, with db down and
// nothing left to name it (--status, the next settle). Before the branch a release that syncs
// rolled back here, and a sync ended live-services-down. Each should end live-services-down
// naming db, exit 1, db kept in the record.
func TestReview1OpusStartLeftCountsACrashAsStarted(t *testing.T) {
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
			s, host := activitySetup(t)
			s.releaseProd(nil)
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				t.Fatalf("dev (%d):\n%s", code, out)
			}
			on := crashOnStart(s, "dev")
			write(t, on, "", 0o644)
			from := len(activityLines(t, host))
			out, code := s.run(nil, append([]string{"@dev"}, c.args...)...)
			ls := activityLines(t, host)[from:]
			if !slices.Contains(fakeDown(s, "shop-dev"), "db") {
				t.Fatalf("db runs: the crash is not staged (%d)\n%s", code, out)
			}
			end := syncEnd(ls, c.kind, "shop/dev")
			rec := readString(filepath.Join(s.root, "shop", "dev", syncState))
			if end == nil || code != 1 || end.Result != activity.ResultLiveServicesDown || !slices.Contains(end.Down, "db") || !strings.Contains(rec, "stop db ") {
				t.Errorf("%s whose db crashes on start (%d): its end %+v, the record %q, want live-services-down naming db, exit 1, db kept in the record\n%s", c.name, code, end, rec, out)
			}
			if err := os.Remove(on); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// holderCut leaves dev's holder killed outright in its run step (FAKE_KILL_RUN), its mark
// there, the holder's kind on the current release.
func holderCut(s *syncSetup) {
	s.t.Helper()
	killed := filepath.Join(s.t.TempDir(), "killed")
	out, _ := s.run([]string{"FAKE_KILL_RUN=" + killed}, "@dev", "--sync", "--yes")
	a := remote.ParseActivating(readString(filepath.Join(s.root, "shop", "dev", remote.ActivatingFile)))
	if !fileExists(killed) || a == nil || !a.BySync() {
		s.t.Fatalf("the holder was not cut in its run step, its mark %+v:\n%s", a, out)
	}
}

// Review round 1 (Opus), a bug: a sync whose run step fails with its script alive ends
// live-step-failed and leaves no mark (sync_cut, its own removed), but where an earlier holder,
// killed in its run step, left its mark on the same release, cutMark keeps that one ("never
// over a mark naming current") and the failed run step leaves it: --status still says a sync
// was cut past its copy, and a reload stays refused, where the same sync after none leaves
// neither. A sync's mark, the holder's own kind, says nothing the next holder's own would not:
// it is no cut release's, whose fix differs.
func TestReview1OpusFailedRunStepKeepsAnEarlierHoldersMark(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("FAKE_KILL_RUN reads /proc")
	}
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	holderCut(s)
	from := len(activityLines(t, host))
	out, code := s.run([]string{"FAKE_FAIL_DEPLOY=1"}, "@dev", "--sync", "--yes")
	end := syncEnd(activityLines(t, host)[from:], activity.KindSync, "shop/dev")
	if end == nil || end.Result != activity.ResultLiveStepFailed || code != 3 {
		t.Fatalf("the sync whose run step fails (%d): its end %+v\n%s", code, end, out)
	}
	if mark := filepath.Join(s.root, "shop", "dev", remote.ActivatingFile); fileExists(mark) {
		status, _ := s.run(nil, "@dev", "--status")
		t.Errorf("a sync whose run step failed left the cut holder's mark %q before it, which --status says as a cut:\n%s", readString(mark), status)
	}
}

// Review round 1 (Opus), a bug: a holder's mark says the data is the parent's (Activating.Cut,
// activity.AtCopied's words), in --status and in a reload's refusal, for as long as it stays,
// but the mark is no record of the data: an import completed since (or a --no-code restore)
// replaced it without touching the mark, which then states what is no longer so, its first fix
// a sync that would replace the import with the parent's data.
func TestReview1OpusHolderMarkClaimsTheDataAfterAnImport(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("FAKE_KILL_RUN reads /proc")
	}
	s, _ := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	holderCut(s)
	if _, errs, code := s.runIO(nil, tarOf(t, map[string]string{"db/ibdata": "imported\n"}), "@dev", "--import", "db", "--yes"); code != 0 {
		t.Fatalf("the import (%d):\n%s", code, errs)
	}
	if got := readString(filepath.Join(s.mnt("dev"), "db", "ibdata")); got != "imported\n" {
		t.Fatalf("dev's db holds %q after the import", got)
	}
	status, _ := s.run(nil, "@dev", "--status")
	if strings.Contains(status, "the data is the parent's") {
		t.Errorf("--status after an import into a child whose holder was cut in its run step says its data is the parent's:\n%s", status)
	}
}

// Review round 1 (Opus), a bug: a holder's mark says its run step may not have run, and the
// holder clears it (clearCut) only after the record's step that follows a run step that went
// through (--sync-services start-left, its waits up to healthyTimeout a service): killed there,
// the run step having run, the mark stays, a reload is refused and --status says the run step
// may not have run. What it left down is the record's (stop lines), which the next settle starts
// with or without the mark.
func TestReview1OpusHolderKilledAfterItsRunStepKeepsItsMark(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("FAKE_CUT_HOW=kill reads /proc")
	}
	staged := func() *syncSetup {
		s, _ := activitySetup(t)
		s.releaseProd(nil)
		if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
			t.Fatalf("dev (%d):\n%s", code, out)
		}
		return s
	}
	// The start-left's start: the last start of dev's services, once its finish's failed.
	s := staged()
	count := filepath.Join(t.TempDir(), "count")
	if out, code := s.run([]string{"FAIL_START=shop-dev", "FAKE_CUT_COUNT=" + count}, "@dev", "--sync", "--yes"); code != 1 {
		t.Fatalf("the sync whose starts fail (%d):\n%s", code, out)
	}
	at := 0
	for i, l := range strings.Split(strings.TrimSpace(readString(count)), "\n") {
		if strings.HasPrefix(l, "shop-dev ") && strings.Contains(l, " start ") {
			at = i + 1
		}
	}
	if at == 0 {
		t.Fatalf("no start of dev's services among the calls:\n%s", readString(count))
	}
	s = staged()
	count = filepath.Join(t.TempDir(), "count")
	out, _ := s.run([]string{"FAIL_START=shop-dev", "FAKE_CUT_COUNT=" + count, "FAKE_CUT_AT=" + strconv.Itoa(at), "FAKE_CUT_HOW=kill"}, "@dev", "--sync", "--yes")
	log := readString(filepath.Join(s.root, "shop", "dev", s.current("dev"), remote.ServerLogFile))
	if !strings.Contains(log, "deploy in shop-dev") || !strings.Contains(readString(count), " start ") {
		t.Fatalf("the holder was not killed past its run step:\n%s\n--- the server's log:\n%s", out, log)
	}
	if mark := filepath.Join(s.root, "shop", "dev", remote.ActivatingFile); fileExists(mark) {
		status, _ := s.run(nil, "@dev", "--status")
		t.Errorf("a holder killed after its run step went through left its mark %q, which says its run step may not have run:\n%s", readString(mark), status)
	}
}

// Review round 1 (Opus), a bug: what a finish could not make (the record's make lines) is made
// by the next settle or finish go unless it runs (makeServices: any other state is made, a
// container left created included), but start-left now takes them to startLeftDown, which brings
// back only an exited service or one with no container (planStarts' exited): a container left
// created, as an up whose start failed leaves it, is taken for started, dropped from the record,
// and the reset ends ok, exit 0, nothing running and nothing left to make them. On main it ended
// live-services-down naming them. Two helpers, two readings of "down" for one line.
func TestReview1OpusStartLeftDropsCreatedContainers(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// An up that waits fails once its containers are made, leaving them created, as an up whose
	// start fails (a port taken, say) leaves them; a start or an up that starts them ends that.
	created := filepath.Join(t.TempDir(), "created")
	write(t, s.log+".shop-dev", `case "$*" in
  *" up -d --wait "*|*" up -d --no-deps --wait "*) : >'`+created+`'; exit 1 ;;
  *" ps --all --format json"*) [ ! -e '`+created+`' ] || { printf '{"Service":"app","State":"created"}\n{"Service":"db","State":"created"}\n'; exit 0; } ;;
  *" start "*) [ ! -e '`+created+`' ] || exit 1 ;;
  *" up -d") rm -f '`+created+`' ;;
esac
`, 0o644)
	from := len(activityLines(t, host))
	out, code := s.run(nil, "@dev", "--reset", "--yes")
	ls := activityLines(t, host)[from:]
	if !fileExists(created) {
		t.Fatalf("the reset's services were not left created (%d):\n%s", code, out)
	}
	end := syncEnd(ls, activity.KindReset, "shop/dev")
	rec := readString(filepath.Join(s.root, "shop", "dev", syncState))
	if end == nil || code != 1 || end.Result != activity.ResultLiveServicesDown || len(end.Down) == 0 || !strings.Contains(rec, "make ") {
		t.Errorf("a reset whose services were left created, never started (%d): its end %+v, the record %q, want live-services-down naming them, kept to make\n%s", code, end, rec, out)
	}
}

// Review round 1 (Opus), a bug from before the branch: a release's script exits
// LiveServicesDownExit (78) only once it went live with services left down, its operator then
// running the local after steps and failing; but a run step's own exit passes through the
// script as it is (exit "$status" on its way back), so a run step that exits 78 rolls the
// release back and its operator still runs the local after steps of a release that is not
// live, as a step's 255 would be ssh's (NoExit255 maps it).
func TestReview1OpusRunStepExiting78RunsAfterSteps(t *testing.T) {
	t.Parallel()
	s, _ := activitySetup(t)
	s.releaseProd(nil)
	ran := filepath.Join(t.TempDir(), "after-ran")
	config := filepath.Join(s.dot, "config.yaml")
	write(t, config, strings.Replace(readString(config), "  release: deploy\n", "  release: {run: deploy, after: [local: noted]}\n", 1), 0o644)
	write(t, filepath.Join(s.dot, "commands", "noted"), "#!/bin/sh\n: >"+ran+"\n", 0o755)
	deploy := filepath.Join(s.dot, "commands", "deploy")
	write(t, deploy, strings.Replace(readString(deploy), "#!/bin/sh\n", "#!/bin/sh\n[ -z \"${FAKE_DEPLOY_78:-}\" ] || exit 78\n", 1), 0o755)
	was := s.current("prod")
	out, code := s.run([]string{"FAKE_DEPLOY_78=1"}, "@prod", "--release")
	if s.current("prod") != was {
		t.Fatalf("the release whose run step exits 78 stayed live (%d):\n%s", code, out)
	}
	if fileExists(ran) {
		t.Errorf("a release rolled back, its run step exiting 78, ran its local after steps (%d):\n%s", code, out)
	}
}

// Review round 1 (Opus), a bug from before the branch: exit 75 means a wait gave up and nothing
// changed (docs/local.md), but a run step's own code passes through as it is, so a sync whose
// run step exits 75, its data replaced, and a release rolled back by its run step's 75 exit 75
// too: a script retrying on 75 syncs or releases again what went through or was rolled back.
func TestReview1OpusRunStepExiting75SaysNothingChanged(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		args []string
	}{
		{"a sync", []string{"@dev", "--sync", "--yes"}},
		{"a release", []string{"@prod", "--release"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, _ := activitySetup(t)
			deploy := filepath.Join(s.dot, "commands", "deploy")
			write(t, deploy, strings.Replace(readString(deploy), "#!/bin/sh\n", "#!/bin/sh\n[ -z \"${FAKE_DEPLOY_75:-}\" ] || exit 75\n", 1), 0o755)
			s.releaseProd(nil)
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				t.Fatalf("dev (%d):\n%s", code, out)
			}
			out, code := s.run([]string{"FAKE_DEPLOY_75=1"}, c.args...)
			if !strings.Contains(out, "running 'devopsy deploy'") || !strings.Contains(out, "failed (75)") {
				t.Fatalf("the run step did not fail with 75 (%d):\n%s", code, out)
			}
			if code == 75 {
				t.Errorf("%s whose run step exited 75 exits 75, which says a wait gave up and nothing changed:\n%s", c.name, out)
			}
		})
	}
}
