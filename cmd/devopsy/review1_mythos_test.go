package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// Review round 1 (Mythos) of feat/activity-server: each test here fails on the branch as it
// stands, and names the bug it proves.

// BUG: a project user's removal goes through after its interrupt. userOp takes the signals
// (interruptible), which ended devopsy where it stood before this branch, and hands its context
// to a body that drops it (removeProjectUser's func(_ context.Context, ...)); the wait for the
// keys' lock is on context.Background() (takeLock). So a removal told to stop while it waits
// for another edit of the user's keys, with nothing changed yet, waits on, takes the lock,
// empties the keys, ends the user's processes and ends ok with exit 0. The plan (section 15,
// "The server's operations"): a signal ends them through resultOf at their next check, so
// cancelled here, where nothing changed. The destroy's steps have the same cause; this is its
// twin, which a check between the destroy's steps alone leaves as it is.
func TestReview1MythosRemovalStopsAtAnInterruptInItsKeysWait(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	c.destroyServer()
	// Another edit of the user's keys holds their lock.
	lock, err := os.OpenFile(keysLockFile(c.keys), os.O_CREATE|os.O_WRONLY, 0o600)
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
	// Ended already, but where the test stops before its end.
	defer func() { _ = cmd.Process.Kill() }()
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	waitText(t, said, "waiting for "+remote.KeysHeld(remote.UserKeysName("devopsy-shop")), "the removal's wait for the keys' lock")
	_ = cmd.Process.Signal(syscall.SIGTERM)
	// The interrupt taken, as its debug line says, unless it ended the removal already.
	for start, taken := time.Now(), false; !taken && !strings.Contains(readString(said), "debug: interrupted by terminated"); time.Sleep(50 * time.Millisecond) {
		select {
		case <-done:
			taken = true
		default:
			if time.Since(start) > startWait {
				t.Fatalf("the interrupt was never taken:\n%s", readString(said))
			}
		}
	}
	// The other edit ends: the lock is the removal's to take.
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	<-done
	code, ends := cmd.ProcessState.ExitCode(), c.ends(activity.KindProjectUserRemove)
	if code != 130 || !remote.KeysLeft(c.keys) || fileExists(c.removing) {
		t.Errorf("a removal interrupted before anything changed (exit %d) went on: its keys there %v, its mark %v, its ends %+v:\n%s",
			code, remote.KeysLeft(c.keys), fileExists(c.removing), ends, readString(said))
	}
	if len(ends) != 1 || ends[0].Result != activity.ResultCancelled {
		t.Errorf("its ends, want one cancelled: %+v", ends)
	}
}

// BUG: --gc counts as left a listed release snapshot that is gone by its turn. removeAll
// starts from every listed snapshot (snapsLeft) and takes one off only where its own removal
// went, so one another holder pruned meanwhile (a release there, a --snapshots remove), which
// pruneGone no longer finds and so never tries, is counted as staying: the end says "1 thing
// stays, for the next --gc" and the exit is gcLeftWarned, with no warning naming it, while
// nothing stays and the next --gc finds nothing. Before this branch that run exited 0. The plan
// (section 15, "gc"): left is what stays, not read, skipped as busy or not removed, each said
// as a warning.
func TestReview1MythosGCSnapshotGoneMeanwhileIsNotLeft(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin, home, host := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	// shop/prod with a release snapshot of a release gone, and one old one-off: its rm, which
	// comes before the snapshots' turn, is when the snapshot's own environment prunes it.
	base := filepath.Join(tmp, "shop", "prod")
	write(t, filepath.Join(base, "releases", "20261101000000", "code", "x"), "", 0o644)
	if err := os.Symlink(filepath.Join(base, "releases", "20261101000000", "code"), filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(base, "snapshots", "20261020000001")
	write(t, filepath.Join(snapshot, remote.SnapshotManifest), "format\t1\nkind\trelease\nrelease\t20261001000000\n", 0o600)
	write(t, filepath.Join(snapshot, "data", "mnt.x.tar.zst"), strings.Repeat("x", 3000), 0o600)
	removed := filepath.Join(tmp, "c1-removed")
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
case "$*" in
  'ps -a -q --no-trunc --filter label=com.docker.compose.oneoff=True --filter status=exited') [ -e `+removed+` ] || echo c1 ;;
  'container inspect --size --format {{json .}} c1') echo '{"Id":"c1","Name":"/shop-prod-web-run-1a2b","SizeRw":12000000,"State":{"Status":"exited","FinishedAt":"2026-01-01T00:00:00Z"},"Config":{"Labels":{"com.docker.compose.project":"shop-prod","com.docker.compose.oneoff":"True"}}}' ;;
  'rm c1') rm -rf `+snapshot+`; : >`+removed+` ;;
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[]}' ;;
  *) ;;
esac
`, 0o755)
	cmd := exec.Command(binary, remote.GCStepFlag, "remove")
	cmd.Dir = tmp
	cmd.Env = []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}
	out, _ := cmd.CombinedOutput()
	code, ls := cmd.ProcessState.ExitCode(), activityLines(t, host)
	// The setup holds: the snapshot was listed, the one-off went, and its rm took the snapshot.
	if len(ls) != 2 || ls[1].Kind != activity.KindGC || ls[1].Result != activity.ResultOK || !slices.Equal(ls[1].Changed, []string{"1 one-off"}) || fileExists(snapshot) {
		t.Fatalf("(%d) its lines %+v, the snapshot there %v:\n%s", code, ls, fileExists(snapshot), out)
	}
	if code != 0 || ls[1].Left != 0 {
		t.Errorf("a listed snapshot gone by its turn counts as left: exit %d, left %d, %q:\n%s", code, ls[1].Left, ls[1].Msg, out)
	}
}

// BUG: a daily --gc --yes on a clean server writes two lines once a project user's builder
// ever booted. A removal lists every booted builder of a project user unread, a candidate it
// reads only where it boots it (builders, its mode not "list"), so its plan counts one thing
// whatever the builder holds, and runGCStep opens the operation: a start and an end that
// removed nothing, every day, for each such server. The plan (section 15, "gc", and Decided
// 38): a removal with nothing listed writes nothing, so a daily --gc --yes on a clean server
// adds no line; docs/servers.md: "a run with something to remove writes what it removed".
func TestReview1MythosGCOnACleanServerWithABuilderWritesNothing(t *testing.T) {
	t.Parallel()
	tmp, bin, home, host, space := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	// shop's project user, its builder booted once and stopped, with nothing in its cache.
	write(t, filepath.Join(home, remote.ConfigFile), "door:\n  space: "+space+"\n", 0o600)
	write(t, filepath.Join(home, "door", "users", door.UserOf("shop")+".yaml"), "project: shop\n", 0o600)
	log := filepath.Join(tmp, "docker.log")
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
echo "$*" >>`+log+`
case "$*" in
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[]}' ;;
  'buildx ls --format json') echo '{"Name":"devopsy-shop","Nodes":[{"Name":"devopsy-shop0","Status":"stopped"}]}' ;;
  'container inspect --format {{range .NetworkSettings.Networks}}'*|'network ls -q --no-trunc --filter '*) echo netid ;;
  'exec buildx_buildkit_devopsy-shop0 buildctl du --format {{json .}}') echo '[]' ;;
  *) ;;
esac
`, 0o755)
	cmd := exec.Command(binary, remote.GCStepFlag, "remove")
	cmd.Dir = tmp
	cmd.Env = []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}
	out, _ := cmd.CombinedOutput()
	// The builder's stopper, which --gc started for its read, ends once the builder is free:
	// awaited, so the test leaves no process.
	idle, err := os.OpenFile(door.BuilderIdleLockOf(space, "shop"), os.O_RDONLY, 0)
	if err == nil {
		defer idle.Close()
		for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
			if ok, err := tryFlock(idle, syscall.LOCK_EX); ok || err != nil {
				break
			}
			if time.Since(start) > startWait {
				t.Fatalf("the builder's stopper never ended:\n%s", readString(log))
			}
		}
	}
	// The setup holds: the builder was read where it was booted, and nothing was pruned.
	calls := readString(log)
	if code := cmd.ProcessState.ExitCode(); code != 0 || !strings.Contains(calls, "buildctl du") || strings.Contains(calls, "prune") {
		t.Fatalf("(%d) docker was asked:\n%s\n%s", code, calls, out)
	}
	if ls := activityLines(t, host); len(ls) != 0 {
		t.Errorf("a --gc with nothing to remove wrote %d lines, the last %q:\n%s", len(ls), ls[len(ls)-1].Msg, out)
	}
}
