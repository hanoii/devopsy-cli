package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Review 3 (Opus), bug: --gc learns a batch of image removals only once the whole batch ended
// (removeStill for the dangling and the old util images, Set.RetryOnly for a project's names
// left: g.gone after the loop), so a --gc killed mid-batch (a reboot, a KILL) leaves an open
// record that names none of the images that went, and its cut line says "nothing removed"
// while one went. The record is open (the first effect opened it), so this is no record
// that lies rather than none: the builders' prune is not the one cut that misses what went.
func TestReview3OpusGCCutMidBatchSaysWhatWent(t *testing.T) {
	t.Parallel()
	tmp, bin, home, host, state := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	// Two dangling images, nothing else: the first's rm goes, the second's holds until hold goes.
	started, hold := filepath.Join(state, "rm-started"), filepath.Join(state, "hold")
	write(t, hold, "", 0o644)
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+testfile.Waits+`gone() { [ -e "`+state+`/rm-$1" ]; }
case "$*" in
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[]}' ;;
  'image ls -q --no-trunc --filter dangling=true') gone d1 || echo sha256:d1; gone d2 || echo sha256:d2; true ;;
  'image inspect --format {{.Id}} {{.Size}} '*) shift 4; for i; do echo "$i 1000"; done ;;
  'image rm sha256:d1') : >`+state+`/rm-d1 ;;
  'image rm sha256:d2') : >`+started+`; waitGone `+hold+`; : >`+state+`/rm-d2 ;;
  *) ;;
esac
`, 0o755)
	env := []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}
	said := filepath.Join(t.TempDir(), "said")
	f, err := os.Create(said)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.Command(binary, remote.GCStepFlag, "remove")
	cmd.Dir, cmd.Env, cmd.Stderr = tmp, env, f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	waitFile(t, started, "the second dangling image's rm", startWait, func() string { return readString(said) })
	if !fileExists(filepath.Join(state, "rm-d1")) {
		t.Fatalf("the first dangling image did not go:\n%s", readString(said))
	}
	// Killed as a reboot ends it, once the first image went.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	os.Remove(hold)
	// The next sweep ends its record as cut, as the next server operation's start does.
	if out, code := activityWrite(t, env, "sweep", t.TempDir()); code != 0 {
		t.Fatalf("the sweep (%d):\n%s", code, out)
	}
	var ends []activity.Line
	for _, l := range activityLines(t, host) {
		if l.Kind == activity.KindGC && l.Phase == activity.PhaseEnd {
			ends = append(ends, l)
		}
	}
	if len(ends) != 1 || ends[0].Result != activity.ResultCut {
		t.Fatalf("the --gc's ends %+v:\n%s", ends, readString(said))
	}
	if !slices.Equal(ends[0].Changed, []string{"1 dangling image"}) || ends[0].Freed != 1000 {
		t.Errorf("a --gc killed once a dangling image went is cut with changed %q, freed %d: %q", ends[0].Changed, ends[0].Freed, ends[0].Msg)
	}
}

// Review 3 (Opus), bug: a removal's record keeps claiming its marks once endRemoval cleared
// them (its last act, before the live users' list): the cut words claim a mark whenever any part
// went (projectUserWords: only an empty changed drops the claim), and the record never learns
// a mark went. A removal killed past its marks (here in its wait for the live users' list, 10
// seconds at most, or in heldBy for a user the config names) is cut with "the removal's marks
// hold the user until then" and "as does the next edit or listing of the user's keys", though
// no mark is there to hold the user or for a listing to finish.
func TestReview3OpusRemovalCutPastItsMarksClaimsNoMark(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	c.destroyServer()
	// Another rewrite of the live users' list holds its lock: the removal waits there, its
	// marks cleared.
	lock, err := os.OpenFile(door.LiveUsersOf(filepath.Join(c.home, "door"))+".lock", os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	said := filepath.Join(t.TempDir(), "said")
	f, err := os.Create(said)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.Command(binary, remote.ProjectUsersFlag, "remove", "shop")
	cmd.Dir = t.TempDir()
	cmd.Env = append(c.env(), "HOME="+t.TempDir())
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	waitText(t, said, "waiting for another rewrite of the live project users' list", "the removal's wait for the live users' list")
	if fileExists(c.removing) || fileExists(c.ending) {
		t.Fatalf("its marks are there in its wait for the live users' list:\n%s", readString(said))
	}
	// Killed as a reboot ends it.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if out, code := activityWrite(t, c.env(), "sweep", t.TempDir()); code != 0 {
		t.Fatalf("the sweep (%d):\n%s", code, out)
	}
	ends := c.ends(activity.KindProjectUserRemove)
	if len(ends) != 1 || ends[0].Result != activity.ResultCut {
		t.Fatalf("the removal's ends %+v:\n%s", ends, readString(said))
	}
	// The words are what this checks: what a cut line says holds the user.
	if strings.Contains(ends[0].Msg, "marks hold the user") || strings.Contains(ends[0].Msg, "listing of the user's keys") {
		t.Errorf("a removal cut once its marks were cleared says they hold the user: %q", ends[0].Msg)
	}
}

// Review 3 (Opus), the same bug in a destroy: cut once its last step removed its mark (the entry
// and the mark), its cut line says the destroy's mark holds the user and that the destroy run
// again goes on from what is left, though no mark is left and the destroy run again refuses (no
// project user for shop here). The window is small (the end of the run), the rule the same.
//
// Not parallel: it sets DEVOPSY_HOME, PATH and the host's root (newRemovalCut, t.Setenv), which
// the destroy's in-process run and the sweep read.
func TestReview3OpusDestroyCutPastItsMarkClaimsNoMark(t *testing.T) {
	c := newRemovalCut(t)
	s := c.destroyServer()
	t.Setenv("PATH", c.bin+":/usr/bin:/bin")
	if code := c.destroy(s, len(userDestroySteps)); code == 0 {
		t.Fatal("a cut destroy passed")
	}
	if fileExists(c.destroying) {
		t.Fatal("the destroy's mark is there after its last step")
	}
	sweepServer(false)
	ends := c.ends(activity.KindProjectUserDestroy)
	if len(ends) != 1 || ends[0].Result != activity.ResultCut {
		t.Fatalf("its ends %+v", ends)
	}
	// The words are what this checks: what a cut line says holds the user.
	if strings.Contains(ends[0].Msg, "mark holds the user") {
		t.Errorf("a destroy cut once its mark went says its mark holds the user: %q", ends[0].Msg)
	}
}

// Review 3 (Opus), bug: a removal that finishes a cut one (its entry gone since, its marks
// there) and fails past its marks' clearing (the live users' list not written) offers "run the
// removal again, which finishes it" (userOp's again, which checks the mark for its detail
// only), and the removal run again, finding neither an entry nor a mark, refuses: no project
// user for shop here.
func TestReview3OpusFinishedRemovalOffersARunThatRefuses(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	c.destroyServer()
	// A removal cut after its marks, its entry dropped since (its door: users: line gone).
	c.cutAfter(2)
	if err := os.Remove(c.entry); err != nil {
		t.Fatal(err)
	}
	// The live users' list's lock does not open: its rewrite fails.
	lockPath := door.LiveUsersOf(filepath.Join(c.home, "door")) + ".lock"
	if err := os.MkdirAll(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	out, code := runDevopsy(t, t.TempDir(), c.env(), remote.ProjectUsersFlag, "remove", "shop")
	if code == 0 || fileExists(c.removing) || !strings.Contains(out, "run the removal again") {
		t.Fatalf("the finishing removal (%d), its mark there %v:\n%s", code, fileExists(c.removing), out)
	}
	// Fixed, as its remedy asks, then run again.
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	if out, code := runDevopsy(t, t.TempDir(), c.env(), remote.ProjectUsersFlag, "remove", "shop"); code != 0 {
		t.Errorf("the removal run again, as the failure's fix offered (%d):\n%s", code, out)
	}
}
