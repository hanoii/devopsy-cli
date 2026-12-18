package main

import (
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// Review round 1 (Opus) of feat/activity-server: each test here fails on the branch as it stands,
// naming the bug it proves.

// BUG: --gc counts a builder whose prune removed nothing as a removal. The plan (section 15,
// "gc") says a run whose every removal was decided otherwise meanwhile ("a builder with nothing
// old") ends ok with no changed; runGCStep's prune calls gone(gcWentBuilders, 1, ...) whatever
// Docker's Total: says, so the end claims "the build cache of 1 builder" removed (and marks the
// operation changed, so an interrupt after it ends failed rather than cancelled).
func TestReview1GCBuilderWithNothingOldRemovesNothing(t *testing.T) {
	t.Parallel()
	tmp, bin, home, host := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	// The daemon's build cache old at the listing; by the prune a build used it again, so
	// BuildKit removes nothing and says so.
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
case "$*" in
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[{"ID":"a","Size":"1.5MB","LastUsedAt":"2026-01-01 00:00:00 +0000 UTC","InUse":"false","Shared":"false"}]}' ;;
  'buildx prune '*) printf 'Total:\t0B\n' ;;
  *) ;;
esac
`, 0o755)
	write(t, filepath.Join(tmp, "shop", "prod", "releases", "1", "code", "x"), "", 0o644)
	cmd := exec.Command(binary, remote.GCStepFlag, "remove")
	cmd.Dir = tmp
	cmd.Env = []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	ls := activityLines(t, host)
	if len(ls) != 2 || ls[1].Kind != activity.KindGC || ls[1].Result != activity.ResultOK {
		t.Fatalf("its lines %+v:\n%s", ls, out)
	}
	if len(ls[1].Changed) != 0 || ls[1].More != 0 {
		t.Errorf("a prune that removed nothing is said removed: %q (%s)", ls[1].Changed, ls[1].Msg)
	}
}

// BUG: a removal's end names its keys dropped though they were not. removeUser marks the part
// keys (wentPart) in markRemoval's began, before the marks are written and the keys emptied, so
// a write that fails there leaves the keys in place and the end saying "with its keys dropped".
// The plan: the record learns keys "as each completes"; only the first change (op.changed)
// belongs before the first mark.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv), where the user's keys are, and the host's root,
// where its activity log is.
func TestReview1RemovalThatFailedBeforeItsKeysNamesNone(t *testing.T) {
	home, host := t.TempDir(), t.TempDir()
	t.Setenv("DEVOPSY_HOME", home)
	t.Setenv(remote.HostRootEnv, host)
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	who := "devopsy-shop"
	entry := filepath.Join(t.TempDir(), who+".yaml")
	write(t, entry, "project: shop\n", 0o600)
	keys := remote.DoorKeysFile(who)
	write(t, keys, removedUserKey, 0o600)
	// The removal's mark cannot be written: the stretch fails before anything of it went.
	if err := os.MkdirAll(remote.DoorRemovingFile(who), 0o700); err != nil {
		t.Fatal(err)
	}
	if code := removeProjectUser(&remote.Door{Space: t.TempDir()}, "shop", who, entry, func(string) error { return nil }); code == 0 {
		t.Fatal("a removal whose mark did not write passed")
	}
	if !remote.KeysLeft(keys) {
		t.Fatal("the keys went though the stretch failed")
	}
	for _, l := range activityLines(t, host) {
		if l.Kind == activity.KindProjectUserRemove && l.Phase == activity.PhaseEnd && slices.Contains(l.Changed, activity.PartKeys) {
			t.Errorf("its end says its keys dropped, and they are all there: %s", l.Msg)
		}
	}
}

// BUG: a project user's destroy swallows an interrupt. userOp takes the signals (interruptible)
// but the destroy (and the removal) never reads its context, so a Ctrl-C, a TERM or the session's
// loss, which killed the destroy at its next write before this branch, now lets it run every
// step to the end. The plan (section 15, "The server's operations"): a signal ends them through
// resultOf at their next check, between two steps.
//
// Not parallel: it sets DEVOPSY_HOME, PATH and the host's root (newRemovalCut, t.Setenv), and
// sends this process SIGINT while the destroy has it caught.
func TestReview1DestroyStopsAtAnInterrupt(t *testing.T) {
	c := newRemovalCut(t)
	s := c.destroyServer()
	t.Setenv("PATH", c.bin+":/usr/bin:/bin")
	d, err := remote.ServerDoor()
	if err != nil {
		t.Fatal(err)
	}
	// This test's own channel too, so the signal is never Go's default (the test binary's exit)
	// and the test knows it was delivered.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT)
	defer signal.Stop(sigs)
	x := newUserDestroy(d, "shop", "devopsy-shop", c.entry, s.root)
	x.lookup = func(who string) (*user.User, error) {
		if !fileExists(filepath.Join(s.state, "users", who)) {
			return nil, user.UnknownUserError(who)
		}
		return &user.User{Username: who, Uid: "59999", Gid: "59999", HomeDir: s.home}, nil
	}
	x.projectUser = func(string) bool { return true }
	// The interrupt comes during the first step, the user's end (Ctrl-C, the session gone).
	x.end = func(who string) error {
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
		select {
		case <-sigs:
		case <-time.After(startWait):
			t.Fatal("the interrupt never came")
		}
		return c.fakeEnd(who)
	}
	code := x.runOp()
	ends := c.ends(activity.KindProjectUserDestroy)
	if code != 130 || !fileExists(s.home) || !strings.Contains(readString(filepath.Join(s.state, "containers")), "shop-prod") {
		t.Errorf("an interrupted destroy (exit %d) went on: its home there %v, its containers there %v, its ends %+v",
			code, fileExists(s.home), strings.Contains(readString(filepath.Join(s.state, "containers")), "shop-prod"), ends)
	}
	if len(ends) != 1 || ends[0].Result == activity.ResultOK {
		t.Errorf("its ends %+v", ends)
	}
}

// BUG: --reboot's ok line is lost to the shutdown. The act writes it once systemd took the reboot,
// but catches no signal, so the shutdown's SIGTERM to the session (which may come before the
// root run returns: docker run --rm still cleaning up) kills it before the line. The plan
// (section 15, "--reboot"): ok is written "in process, with the step's signals caught, before
// RebootAsked is printed: the shutdown then cannot take the line with the session".
func TestReview1RebootLineOutlivesTheShutdownsTerm(t *testing.T) {
	t.Parallel()
	s := newRebootServer(t)
	docker := filepath.Join(s.bin, "docker")
	run := "'run --rm --network none -i --pid host '*)\n"
	body := readString(docker)
	if !strings.Contains(body, run) {
		t.Fatal("the reboot's root run is not in the fake docker")
	}
	// systemd took the reboot and stops the system at once: the session's TERM comes before the
	// root run returns.
	write(t, docker, strings.Replace(body, run, run+"    [ -e "+s.state+"/termrun ] && { echo boot-2 >"+s.host+"/proc/sys/kernel/random/boot_id; : >"+s.state+"/stopping; kill -TERM $PPID; exit 0; }\n", 1), 0o755)
	s.set("termrun")
	out, errs, code := s.step("act", "1")
	ls := s.lines()
	if len(ls) == 0 || ls[0].Kind != activity.KindReboot || ls[0].Result != activity.ResultOK {
		t.Errorf("a reboot systemd took has no ok line (act exit %d) %+v:\n%s\n%s", code, ls, out, errs)
	}
}

// BUG: a project user's add, removal and destroy write for but never project, the project's id.
// docs/activity.md says a project user's lines carry "that project's id where the server keeps
// one", and the plan (section 15, Decided 12) puts it there for step 4's reads by id; userOp's
// start sets only For (setFor, the keys' lines' one helper, sets both).
//
// Not parallel: it sets DEVOPSY_HOME and the host's root (newRemovalCut).
func TestReview1ProjectUserLinesCarryTheProjectsID(t *testing.T) {
	c := newRemovalCut(t)
	d, err := remote.ServerDoor()
	if err != nil {
		t.Fatal(err)
	}
	if code := removeProjectUser(d, "shop", "devopsy-shop", c.entry, c.fakeEnd); code != 0 {
		t.Fatalf("the removal: exit %d", code)
	}
	id := strings.TrimSpace(readString(c.id))
	for _, l := range activityLines(t, c.host) {
		if l.Kind == activity.KindProjectUserRemove && (l.For != "shop" || l.Project != id) {
			t.Errorf("its %s line: for %q, project %q, want shop and %s", l.Phase, l.For, l.Project, id)
		}
	}
}
