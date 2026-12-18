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

// BUG (review 3, Mythos): an interrupt that comes during --gc's last removal is never taken.
// Round 2 moved the builders' prunes last, and removeBuildCache checks for an interrupt only
// before each builder: after the last one nothing does, so a prune that failed as the
// interrupt came (a Ctrl-C at a terminal on the server and a session's TERM both reach its
// docker) is counted as a thing that stays, and the removal ends ok, exit 3, where an
// interrupt in any earlier removal ends it cancelled or failed, exit 130 (TestGCInterrupted).
// With build cache alone listed it also opens the operation for that warning, so the run an
// interrupt stopped before anything went writes a start and an ok end. A destroy's step that
// failed as its interrupt came is that interrupt (interrupted); --gc's removals are not read so.
func TestReview3MythosGCInterruptedInItsLastPruneIsInterrupted(t *testing.T) {
	t.Parallel()
	for name, oneOff := range map[string]string{activity.ResultCancelled: "", activity.ResultFailed: "echo c1"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tmp, bin, home, host := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
			write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
			write(t, filepath.Join(host, activity.Path), "", 0o640)
			// The daemon's old build cache, whose prune holds until hold goes and then fails, as
			// one its signal ended does; in the failed case one old one-off goes before it.
			started, hold := filepath.Join(tmp, "prune-started"), filepath.Join(tmp, "hold")
			write(t, hold, "", 0o644)
			write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+testfile.Waits+`case "$*" in
  'ps -a -q --no-trunc --filter label=com.docker.compose.oneoff=True --filter status=exited') `+oneOff+` ;;
  'container inspect --size --format {{json .}} c1') echo '{"Id":"c1","Name":"/shop-prod-web-run-1a2b","SizeRw":12000000,"State":{"Status":"exited","FinishedAt":"2026-01-01T00:00:00Z"},"Config":{"Labels":{"com.docker.compose.project":"shop-prod","com.docker.compose.oneoff":"True"}}}' ;;
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[{"ID":"a","Size":"1.5MB","LastUsedAt":"2026-01-01 00:00:00 +0000 UTC","InUse":"false","Shared":"false"}]}' ;;
  'buildx prune '*) : >`+started+`; waitGone `+hold+`; echo "signal: interrupt" >&2; exit 1 ;;
  *) ;;
esac
`, 0o755)
			write(t, filepath.Join(tmp, "shop", "prod", "releases", "1", "code", "x"), "", 0o644)
			cmd := exec.Command(binary, remote.GCStepFlag, "remove")
			cmd.Dir = tmp
			cmd.Env = []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host, "DEVOPSY_VERBOSE=1"}
			log := filepath.Join(tmp, "said")
			f, err := os.Create(log)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			cmd.Stderr = f
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			// Ended already, but where the test stops before its end.
			defer func() { _ = cmd.Process.Kill() }()
			waitFile(t, started, "the build cache's prune", startWait, func() string { return readString(log) })
			_ = cmd.Process.Signal(syscall.SIGINT)
			// The interrupt taken before the prune ends, as one that comes during a removal is.
			waitText(t, log, "debug: interrupted by interrupt", "the interrupt taken")
			os.Remove(hold)
			_ = cmd.Wait()
			code, ls := cmd.ProcessState.ExitCode(), activityLines(t, host)
			if code != 130 {
				t.Errorf("a --gc interrupted in its last prune, which failed as the interrupt came, exits %d, want 130, an interrupt's; its lines %+v:\n%s", code, ls, readString(log))
			}
			for _, l := range ls {
				if l.Phase == activity.PhaseEnd && l.Result == activity.ResultOK {
					t.Errorf("a --gc interrupted in its last prune ends ok: %q", l.Msg)
				}
			}
			// What went before the interrupt is in its end, failed in the build cache's step.
			if name == activity.ResultFailed && (len(ls) != 2 || ls[1].Result != activity.ResultFailed || !slices.Equal(ls[1].Changed, []string{"1 one-off"})) {
				t.Errorf("its lines, want a start and an end failed after 1 one-off: %+v", ls)
			}
		})
	}
}

// BUG (review 3, Mythos): a --gc killed while it removes its images leaves a record that names
// none of the images that went. gone puts what went into the record "as it goes" for a one-off
// and a release snapshot, one at a time, but removeStill removes a whole kind (the old util
// images, the dangling images) and returns, and only then removeOldUtil and removeDangling
// count them, as RetryOnly's names are counted a project at a time: a kill, a reboot or Docker
// not answering between the first image's removal and the last one's leaves the sweep a record
// with none of them, so its cut line says "nothing removed", or names only what went before the
// images, after images went.
func TestReview3MythosGCCutAmongItsImagesNamesThoseThatWent(t *testing.T) {
	t.Parallel()
	tmp, bin, home, host, state := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	// Two dangling images: the first's removal goes through, the second's holds until hold goes.
	started, hold := filepath.Join(tmp, "rm-started"), filepath.Join(tmp, "hold")
	write(t, hold, "", 0o644)
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+testfile.Waits+`gone() { [ -e "`+state+`/rm-$1" ]; }
case "$*" in
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[]}' ;;
  'image ls -q --no-trunc --filter dangling=true') gone d1 || echo d1; gone d2 || echo d2 ;;
  'image inspect --format {{.Id}} {{.Size}} '*) shift 4; for i; do echo "$i 600000000"; done ;;
  'image rm d1') : >"`+state+`/rm-d1" ;;
  'image rm d2') : >`+started+`; waitGone `+hold+`; : >"`+state+`/rm-d2" ;;
  *) ;;
esac
`, 0o755)
	write(t, filepath.Join(tmp, "shop", "prod", "releases", "1", "code", "x"), "", 0o644)
	env := []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}
	cmd := exec.Command(binary, remote.GCStepFlag, "remove")
	cmd.Dir, cmd.Env = tmp, env
	log := filepath.Join(tmp, "said")
	f, err := os.Create(log)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, started, "the second image's rm", startWait, func() string { return readString(log) })
	// Killed outright between two images, the first gone.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	os.Remove(hold)
	if !fileExists(filepath.Join(state, "rm-d1")) {
		t.Fatalf("the first image did not go before the kill:\n%s", readString(log))
	}
	// The next --gc sweeps the record the killed one left, then removes what is left.
	again := exec.Command(binary, remote.GCStepFlag, "remove")
	again.Dir, again.Env = tmp, env
	if out, err := again.CombinedOutput(); err != nil {
		t.Fatalf("the next --gc: %v:\n%s", err, out)
	}
	var cut []activity.Line
	for _, l := range activityLines(t, host) {
		if l.Kind == activity.KindGC && l.Result == activity.ResultCut {
			cut = append(cut, l)
		}
	}
	if len(cut) != 1 {
		t.Fatalf("the killed --gc's cut lines, want one: %+v, of %+v", cut, activityLines(t, host))
	}
	if !slices.Equal(cut[0].Changed, []string{"1 dangling image"}) {
		t.Errorf("a --gc killed once a dangling image went was cut with %q, %q: want the image that went", cut[0].Changed, cut[0].Msg)
	}
}

// BUG (review 3, Mythos): a removal cut once its marks are gone is worded as held by them. The
// record learns the marks as a part when they are written (round 2), and the cut's words claim
// "the removal's marks hold the user until then" for any record with a part, but endRemoval
// removes both marks as its last act and the record learns nothing of it: a removal killed
// past that (in finishRemoval's wait for the live users' list, up to 10 s, or in a config
// user's read of what it holds, Docker's) leaves a cut line that says the marks hold a user no
// mark holds, and that the next edit or listing of its keys finishes what no mark asks them to.
func TestReview3MythosRemovalCutPastItsMarksClaimsNone(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	c.destroyServer()
	// Another rewrite of the live users' list holds its lock: the removal waits for it once its
	// keys, its user's end, what the door kept and its marks went.
	lock, err := os.OpenFile(door.LiveUsersOf(filepath.Dir(filepath.Dir(c.id)))+".lock", os.O_CREATE|os.O_WRONLY, 0o600)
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
	waitText(t, said, "waiting for another rewrite of the live project users' list", "the removal's wait for the live users' list")
	// Killed outright there, as a reboot or the session's KILL leaves it.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	// The setup holds: its marks went before the wait, and its keys with them.
	if fileExists(c.removing) || fileExists(c.ending) || remote.KeysLeft(c.keys) {
		t.Fatalf("killed in its wait for the live users' list: its removal's mark there %v, its end's %v, its keys %v:\n%s",
			fileExists(c.removing), fileExists(c.ending), remote.KeysLeft(c.keys), readString(said))
	}
	// The removal run again sweeps the record the killed one left.
	if out, code := runDevopsy(t, t.TempDir(), c.env(), remote.ProjectUsersFlag, "remove", "shop"); code != 0 {
		t.Fatalf("run again (%d):\n%s", code, out)
	}
	ends := c.ends(activity.KindProjectUserRemove)
	if len(ends) != 2 || ends[0].Result != activity.ResultCut || ends[1].Result != activity.ResultOK {
		t.Fatalf("its ends, want one cut and one ok: %+v", ends)
	}
	// The words are what this checks: what the cut line says holds the user.
	if strings.Contains(ends[0].Msg, "marks hold the user") {
		t.Errorf("a removal cut once its marks were removed says they hold the user: %q", ends[0].Msg)
	}
}

// BUG (review 3, Mythos): the destroy of a user under door: users: writes that "the entry and
// the mark" went, and neither did. Its last step (userDestroy.last) drops the project's id for
// such a user and returns, its line in the config the admin's to drop and its mark kept until
// then, but run's loop puts every step that returned nil into the record by its words, so its
// end, failed in its entry step, lists "the entry and the mark" among the steps done while the
// same run says the config still names the user and its mark stays, and a cut there says both
// that they went and that the destroy's mark holds the user.
func TestReview3MythosConfigUsersDestroyNamesNoMarkGone(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	s := c.destroyServer()
	// Under door: users: in the config, with no entry file.
	if err := os.Remove(c.entry); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(c.home, remote.ConfigFile)
	write(t, config, readString(config)+"  users:\n    devopsy-shop: {project: shop, tree: "+s.tree+"}\n", 0o600)
	out, code := runDevopsy(t, t.TempDir(), c.env(), remote.ProjectUsersFlag, "remove", "shop", "--destroy")
	// The setup holds: everything went but its line, the admin's, and its mark with it.
	if code != 1 || !fileExists(c.destroying) || !strings.Contains(readString(config), "devopsy-shop") {
		t.Fatalf("a config user's destroy (%d), its mark there %v:\n%s", code, fileExists(c.destroying), out)
	}
	ends := c.ends(activity.KindProjectUserDestroy)
	if len(ends) != 1 || ends[0].Result != activity.ResultFailed {
		t.Fatalf("its ends, want one failed: %+v", ends)
	}
	if last := userDestroySteps[len(userDestroySteps)-1]; slices.Contains(ends[0].Changed, last) {
		t.Errorf("its end lists %q among the steps done, its mark still there and the config still naming it: %q", last, ends[0].Msg)
	}
}
