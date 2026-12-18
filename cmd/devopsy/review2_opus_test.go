package main

import (
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// BUG (review 2, Opus): a removal interrupted once its keys' stretch went stops before its
// user's end, its processes left running. endRemoval's own rule is that the end comes before
// anything may stop it ("what it left running must not outlive a removal that stopped
// halfway"), but round 1 put an interrupt check before endProjectUser and let ctx end
// endProjectUser's wait for the sync keys' lock: a Ctrl-C, a TERM or the session's loss there
// leaves the keys dropped and the marks written while a session the user already has, and
// whatever it runs, go on until the removal is asked again or its keys are next listed or edited.
// The destroy's first step shares endRemoval, so it stops the same way.
func TestReview2OpusRemovalEndsItsUserOnceItsKeysWent(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	c.destroyServer()
	// Another edit of the user's sync keys holds their lock: the removal's end waits for it.
	lock, err := os.OpenFile(keysLockFile(c.syncKeys), os.O_CREATE|os.O_WRONLY, 0o600)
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
	cmd.Env = append(c.env(), "HOME="+t.TempDir(), "DEVOPSY_VERBOSE=1")
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	waitText(t, said, "waiting for "+remote.KeysHeld(remote.UserSyncKeysName("devopsy-shop")), "the end's wait for the sync keys' lock")
	_ = cmd.Process.Signal(syscall.SIGTERM)
	waitText(t, said, "debug: interrupted by terminated", "the interrupt taken")
	// The other edit ends.
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(startWait):
		t.Fatalf("the removal never ended:\n%s", readString(said))
	}
	if remote.KeysLeft(c.keys) {
		t.Fatalf("the removal dropped no keys:\n%s", readString(said))
	}
	ended := slices.ContainsFunc(activityLines(t, c.host), func(l activity.Line) bool { return l.Kind == activity.KindProjectUserEnded })
	if !ended || fileExists(c.syncKeys) {
		t.Errorf("a removal interrupted once its keys were dropped (exit %d) left its user's processes running: ended %v, its sync keys there %v:\n%s",
			cmd.ProcessState.ExitCode(), ended, fileExists(c.syncKeys), readString(said))
	}
}

// BUG (review 2, Opus): a --gc whose first thing gone is a release snapshot writes its
// snapshot-pruned note before its own start: round 1 opens the operation at its first thing
// gone (gcScope.gone, after snapshotRemoval.remove wrote the note), so the view, which gives a
// note to a server's operation only when its start comes before it (serverOwner), shows the
// pruning as a row of its own beside the --gc that did it. A lock-gave-up note from the image
// lock's wait, when that wait is the first thing to happen, comes before the start the same way.
func TestReview2OpusGCOwnsTheSnapshotItPrunesFirst(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin, home, host := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	// Nothing on Docker to remove: the release snapshot is the first and only thing that goes.
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
case "$*" in
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[]}' ;;
  *) ;;
esac
`, 0o755)
	base := filepath.Join(tmp, "shop", "prod")
	write(t, filepath.Join(base, "releases", "20261101000000", "code", "x"), "", 0o644)
	if err := os.Symlink(filepath.Join(base, "releases", "20261101000000", "code"), filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(base, "snapshots", "20261020000001")
	write(t, filepath.Join(snap, remote.SnapshotManifest), "format\t1\nkind\trelease\nrelease\t20261001000000\n", 0o600)
	write(t, filepath.Join(snap, "data", "mnt.x.tar.zst"), strings.Repeat("x", 3000), 0o600)
	cmd := exec.Command(binary, remote.GCStepFlag, "remove")
	cmd.Dir = tmp
	cmd.Env = []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}
	if out, err := cmd.CombinedOutput(); err != nil || fileExists(snap) {
		t.Fatalf("the removal (%v) left the snapshot %v:\n%s", err, fileExists(snap), out)
	}
	var rows []string
	for _, op := range activityOps(activityEntries(readString(filepath.Join(host, activity.Path)))) {
		c := op.cells(time.UTC)
		row := c[1] + " " + c[2] + " " + c[3]
		for _, n := range op.notes {
			row += " +" + n.Line.Kind
		}
		rows = append(rows, row)
	}
	if want := []string{"(server) gc ok +" + activity.KindSnapshotPruned}; !slices.Equal(rows, want) {
		t.Errorf("the view's rows %q, want %q; the lines:\n%s", rows, want, readString(filepath.Join(host, activity.Path)))
	}
}

// BUG (review 2, Opus): a --gc removal that warns that something stays writes no line when
// nothing else was listed: docs/servers.md and docs/activity.md say a run that removes
// something, or warns that something stays, writes how many things stay, and the same warning
// beside anything listed does open the operation (gcScope.stays). The cause: open goes by
// g.ctx, set only where plan.count() is above 0, which counts nothing unread.
func TestReview2OpusGCWarnedStaysWritesItsLine(t *testing.T) {
	t.Parallel()
	tmp, bin, home, host := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	// The one-offs do not read; nothing else is there to remove.
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
case "$*" in
  'ps -a -q --no-trunc --filter label=com.docker.compose.oneoff=True --filter status=exited') echo "error during connect" >&2; exit 1 ;;
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[]}' ;;
  *) ;;
esac
`, 0o755)
	write(t, filepath.Join(tmp, "shop", "prod", "releases", "1", "code", "x"), "", 0o644)
	cmd := exec.Command(binary, remote.GCStepFlag, "remove")
	cmd.Dir = tmp
	cmd.Env = []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}
	out, _ := cmd.CombinedOutput()
	if code := cmd.ProcessState.ExitCode(); code != gcLeftWarned || !strings.Contains(string(out), "the one-off containers") {
		t.Fatalf("the removal (%d) warned of no one-offs left:\n%s", code, out)
	}
	ls := activityLines(t, host)
	if len(ls) != 2 || ls[1].Kind != activity.KindGC || ls[1].Result != activity.ResultOK || ls[1].Left != 1 {
		t.Errorf("a removal that warned that 1 thing stays wrote %+v", ls)
	}
}

// BUG (review 2, Opus): a destroy cut inside its first step, once its mark is written (the
// removal's end, which ends the user's processes and removes its builder, unbounded), is worded
// as if no mark held the user: round 1 claims the mark only once a step went (Changed), but the
// destroy's mark is written at the step's start, inside markRemoval, so the sweep's cut line
// says less than what is there. The record learns nothing when the mark is written; only the
// step's end puts "the removal" in Changed.
//
// Not parallel: it sets DEVOPSY_HOME, PATH and the host's root (newRemovalCut, t.Setenv), which
// the destroy's in-process run and the sweep read.
func TestReview2OpusDestroyCutInItsRemovalClaimsItsMark(t *testing.T) {
	c := newRemovalCut(t)
	s := c.destroyServer()
	t.Setenv("PATH", c.bin+":/usr/bin:/bin")
	d, err := remote.ServerDoor()
	if err != nil {
		t.Fatal(err)
	}
	x := newUserDestroy(d, "shop", "devopsy-shop", c.entry, s.root)
	x.lookup = func(who string) (*user.User, error) {
		if !fileExists(filepath.Join(s.state, "users", who)) {
			return nil, user.UnknownUserError(who)
		}
		return &user.User{Username: who, Uid: "59999", Gid: "59999", HomeDir: s.home}, nil
	}
	x.projectUser = func(string) bool { return true }
	// Cut while it ends the user's processes, its mark written: its record let go with no end,
	// as a kill leaves it, and nothing more of the run.
	x.end = func(string) error {
		x.op.abandon()
		runtime.Goexit()
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.runOp()
	}()
	select {
	case <-done:
	case <-time.After(startWait):
		t.Fatal("the destroy never reached its end")
	}
	if !fileExists(c.destroying) {
		t.Fatal("the destroy wrote no mark before its end")
	}
	sweepServer(false)
	ends := c.ends(activity.KindProjectUserDestroy)
	if len(ends) != 1 || ends[0].Result != activity.ResultCut {
		t.Fatalf("its ends %+v", ends)
	}
	if !strings.Contains(ends[0].Msg, "the destroy's mark holds the user") {
		t.Errorf("a destroy cut with its mark written (%s there) says no mark holds the user: %q", c.destroying, ends[0].Msg)
	}
}

// BUG (review 2, Opus): a destroy interrupted in its first step, the removal it shares
// (endRemoval's stopped, new in round 1), offers as its first fix to "ask for the removal
// again, which finishes it", which the destroy's mark refuses: a plain removal over a destroy
// is refused, naming the destroy. endRemoval's remedies are a plain removal's, and the destroy
// adds its own after them (x.runAgain), so its operator gets two fixes, the first one failing.
func TestReview2OpusDestroyInterruptedOffersNoPlainRemoval(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	c.destroyServer()
	// Another edit of the user's sync keys holds their lock: the removal's end waits for it.
	lock, err := os.OpenFile(keysLockFile(c.syncKeys), os.O_CREATE|os.O_WRONLY, 0o600)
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
	cmd := exec.Command(binary, remote.ProjectUsersFlag, "remove", "shop", "--destroy")
	cmd.Dir = t.TempDir()
	cmd.Env = append(c.env(), "HOME="+t.TempDir(), "DEVOPSY_VERBOSE=1")
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	waitText(t, said, "waiting for "+remote.KeysHeld(remote.UserSyncKeysName("devopsy-shop")), "the end's wait for the sync keys' lock")
	_ = cmd.Process.Signal(syscall.SIGTERM)
	waitText(t, said, "debug: interrupted by terminated", "the interrupt taken")
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(startWait):
		t.Fatalf("the destroy never ended:\n%s", readString(said))
	}
	if code := cmd.ProcessState.ExitCode(); code != 130 || !fileExists(c.destroying) {
		t.Fatalf("the destroy (exit %d), its mark there %v:\n%s", code, fileExists(c.destroying), readString(said))
	}
	// The plain removal is refused under the destroy's mark.
	out, code := runDevopsy(t, t.TempDir(), c.env(), remote.ProjectUsersFlag, "remove", "shop")
	if code == 0 || !strings.Contains(out, "the destroy of shop's project user did not complete") {
		t.Fatalf("a plain removal over the destroy (%d):\n%s", code, out)
	}
	if strings.Contains(readString(said), "ask for the removal again") {
		t.Errorf("an interrupted destroy offers a plain removal, which its mark refuses:\n%s", readString(said))
	}
}

// BUG (review 2, Opus): a destroy interrupted while it waits for the server's images (its
// images step, a wait of up to 10 minutes) waits on to the end of that wait: x.images takes the
// image lock with context.Background(), though imagesLock.take ends its wait at its context's
// end, and internals/activity.md says userOp's context reaches every wait of its body. A Ctrl-C
// there is taken and does nothing until another holder lets the images go or the bound passes.
//
// Not parallel: it sets DEVOPSY_HOME, PATH and the host's root (newRemovalCut, t.Setenv), and
// sends this process SIGINT while the destroy has it caught.
func TestReview2OpusDestroyStopsInItsImagesWait(t *testing.T) {
	c := newRemovalCut(t)
	s := c.destroyServer()
	t.Setenv("PATH", c.bin+":/usr/bin:/bin")
	// This test's own channel too, so the signal is never Go's default (the test binary's exit).
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT)
	defer signal.Stop(sigs)
	// Another holds the server's images.
	lock, err := os.OpenFile(filepath.Join(s.root, remote.ImagesLock), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { done <- c.destroy(s, 0) }()
	// Its steps before the images went: it waits for the server's images.
	record := filepath.Join(serverRecords(), activity.RecordName(activity.KindProjectUserDestroy, os.Getpid()))
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		if l, ok := activity.ReadRecord(record); ok && slices.Contains(l.Changed, "the project's claims") {
			break
		}
		if time.Since(start) > startWait {
			t.Fatal("the destroy never reached its images")
		}
	}
	_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
	select {
	case <-sigs:
	case <-time.After(startWait):
		t.Fatal("the interrupt never came")
	}
	var code int
	select {
	case code = <-done:
	case <-time.After(5 * time.Second):
		t.Errorf("a destroy interrupted in its wait for the server's images waits on")
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
			t.Fatal(err)
		}
		select {
		case code = <-done:
		case <-time.After(startWait):
			t.Fatal("the destroy never ended")
		}
	}
	if ends := c.ends(activity.KindProjectUserDestroy); code != 130 || len(ends) != 1 || ends[0].Result != activity.ResultFailed || ends[0].Step != "images" {
		t.Errorf("an interrupted destroy (exit %d), its ends %+v", code, ends)
	}
}
