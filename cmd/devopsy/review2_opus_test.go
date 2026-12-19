package main

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Bug (review round 2, Opus): a make line's service whose container is left exited or created
// by an earlier release's create, on another image than the current release gives it, is made
// by makeServices through bringBack with no recreate, so it is started as it is (compose start):
// the old image runs under the current release, where the up it ran before the branch made it
// anew on the current one. A settle and the next finish go both make the record's make lines so.
func TestReview2OpusMakeLineMadeOnTheCurrentImage(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	// The current release holds db on y@sha256:new; db's container, exited, is on y@sha256:old.
	write(t, filepath.Join(dev, s.current("dev"), "devopsy-compose.yaml"),
		"services:\n  \"db\":\n    labels:\n      \"devopsy.digest\": \"y@sha256:new\"\n", 0o644)
	containers := s.log + ".containers.shop-dev"
	write(t, containers, "db y@sha256:old\n", 0o644)
	write(t, s.log+".stopped.shop-dev", "db\n", 0o644)
	write(t, filepath.Join(dev, syncState), "make db\n", 0o644)
	s.logs()
	cmd := exec.Command(binary, "--sync-services", "settle")
	cmd.Dir = filepath.Join(dev, "current")
	cmd.Env = append(append([]string{}, s.env...), "COMPOSE_PROJECT_NAME=shop-dev", "PWD="+cmd.Dir)
	out, err := cmd.CombinedOutput()
	docker, _ := s.logs()
	if err != nil || slices.Contains(fakeDown(s, "shop-dev"), "db") {
		t.Fatalf("the settle of a make line (%v) left db down:\n%s\n%s", err, out, docker)
	}
	if got := readString(containers); !strings.Contains(got, "db y@sha256:new") || strings.Contains(docker, " start db") {
		t.Errorf("a settle made db, a make line whose container runs another image than the current release gives it, by starting it as it is (its container %q):\n%s\n%s", got, out, docker)
	}
}

// Bug (review round 2, Opus): the sweep words a sync's holder cut anywhere past its accepted copy
// as cut past its copy "before its run step finished" (activity.AtCopied, read from SyncedFile
// alone, never from its mark): a holder killed once its run step went through, in the record's
// step that starts what its finish left down (its mark cleared by clearCut), is ended in the
// log in words of a run step that never finished, which docs/activity.md's copied says too.
func TestReview2OpusSweepOfAHolderCutPastItsRunStep(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("FAKE_CUT_HOW=kill reads /proc")
	}
	staged := func() (*syncSetup, string) {
		s, host := activitySetup(t)
		s.releaseProd(nil)
		if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
			t.Fatalf("dev (%d):\n%s", code, out)
		}
		return s, host
	}
	// The start-left's start: the last start of dev's services, once its finish's failed.
	s, _ := staged()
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
	s, host := staged()
	count = filepath.Join(t.TempDir(), "count")
	from := len(activityLines(t, host))
	out, _ := s.run([]string{"FAIL_START=shop-dev", "FAKE_CUT_COUNT=" + count, "FAKE_CUT_AT=" + strconv.Itoa(at), "FAKE_CUT_HOW=kill"}, "@dev", "--sync", "--yes")
	dev := filepath.Join(s.root, "shop", "dev")
	log := readString(filepath.Join(dev, s.current("dev"), remote.ServerLogFile))
	if !strings.Contains(log, "deploy in shop-dev") || fileExists(filepath.Join(dev, remote.ActivatingFile)) {
		t.Fatalf("the holder was not killed past its run step, its mark cleared:\n%s\n--- the server's log:\n%s", out, log)
	}
	// The next lock-taker ends the cut holder's record.
	if again, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 {
		t.Fatalf("the next sync (%d):\n%s", code, again)
	}
	var cut *activity.Line
	ls := activityLines(t, host)[from:]
	for i, l := range ls {
		if l.Kind == activity.KindSync && l.Env == "shop/dev" && l.Phase == activity.PhaseEnd && l.Result == activity.ResultCut {
			cut = &ls[i]
		}
	}
	if cut == nil {
		t.Fatalf("no cut end of the killed holder among %+v", ls)
	}
	if cut.At == activity.AtCopied {
		t.Errorf("a holder killed once its run step went through is ended cut %q, at %s: its run step finished", cut.Msg, cut.At)
	}
}

// Bug (review round 2, Opus): a --no-code restore clears a cut activation's or a sync's holder's
// mark (clearCut) only once its restored step went through too, rs set by both: when restored
// fails with the script alive (its devopsy killed as it starts what the restore stopped), the
// run step went through and the mark stays, saying the run step may not have run, which a
// reload then refuses on. A holder clears its own right after its run step (HolderScript): the
// same reading written twice, apart.
func TestReview2OpusNoCodeRestoreClearsACutOnceItsRunStepWentThrough(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("FAKE_KILL_RUN reads /proc")
	}
	s, _ := startFaultsChild(t)
	out, code := s.run(nil, "@dev", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("no snapshot taken (%d):\n%s", code, out)
	}
	holderCut(s)
	dev := filepath.Join(s.root, "shop", "dev")
	log := filepath.Join(dev, s.current("dev"), remote.ServerLogFile)
	ran := strings.Count(readString(log), "deploy in shop-dev")
	// Every start of dev's services kills its devopsy, from the first: restored's.
	killed := filepath.Join(t.TempDir(), "start-killed")
	write(t, killed, "", 0o644)
	out, code = s.run([]string{"FAIL_START=shop-dev", "FAKE_START_KILLED=" + killed}, "@dev", "--snapshots", "restore", m[1], "--no-code", "--yes")
	if !fileExists(killed+".killed") || strings.Count(readString(log), "deploy in shop-dev") <= ran || code == 0 {
		t.Fatalf("the restore's run step did not go through before its restored step was killed (%d):\n%s\n--- the server's log:\n%s", code, out, readString(log))
	}
	if mark := filepath.Join(dev, remote.ActivatingFile); fileExists(mark) {
		status, _ := s.run(nil, "@dev", "--status")
		t.Errorf("a --no-code restore whose run step went through left the mark %q, which says it may not have run:\n%s\n--- --status:\n%s", readString(mark), out, status)
	}
}
