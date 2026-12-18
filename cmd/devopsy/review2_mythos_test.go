package main

import (
	"errors"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// review2DestroyInterrupted runs shop's destroy on s as the server's step does, an interrupt
// (SIGINT to this process, which the destroy has caught) coming during its user's end, in its
// first step, once its marks are written and its keys dropped: the end returns what ended gives
// only once the destroy took the interrupt (its context ended), as one that comes during a
// removal's docker call is taken. Its exit.
func review2DestroyInterrupted(t *testing.T, c *removalCut, s *destroyServer, ended func(who string) error) int {
	t.Helper()
	// This test's own channel too, so the signal is never Go's default (the test binary's exit).
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT)
	defer signal.Stop(sigs)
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
	x.end = func(who string) error {
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
		select {
		case <-x.ctx.Done():
		case <-time.After(startWait):
			t.Error("the destroy never took the interrupt")
		}
		return ended(who)
	}
	return x.runOp()
}

// BUG (review 2, Mythos): a destroy that stops in its first step, the removal, once its marks
// are written and its user's keys dropped, ends failed with the words "nothing changed": the
// operator reads "interrupted: the removal stopped once devopsy-shop's keys were dropped", the
// user logs in no more and its marks hold it, and the server's log says of the same run
// "destroying project shop's user failed (its removal step, exit 130), nothing changed". Round
// 1's new stop points (endRemoval's stopped) make it the common end of an interrupted destroy,
// and a user's end that fails ends it the same way with exit 1. The cause: projectUserWords
// says ", nothing changed" for every end with nothing in Changed, and a destroy's record learns
// nothing of its first change (began, the marks and the keys under their lock), its removal's
// parts going to an operation thrown away (userDestroy.removal's &goOp{}); round 1 took the
// claim of the marks off a cut with nothing in Changed, the other face of the same gap, and
// left the failed end's words. The end is failed only past the first change (resultOf, by
// op.changed), so the record has what the words lack.
//
// Not parallel: it sets DEVOPSY_HOME, PATH and the host's root (newRemovalCut, t.Setenv), and
// sends this process SIGINT while the destroy has it caught.
func TestReview2MythosDestroyStoppedPastItsKeysNeverSaysNothingChanged(t *testing.T) {
	c := newRemovalCut(t)
	s := c.destroyServer()
	t.Setenv("PATH", c.bin+":/usr/bin:/bin")
	code := review2DestroyInterrupted(t, c, s, c.fakeEnd)
	// What the interrupted destroy changed: the user's keys are dropped, and its mark holds it.
	if code != 130 || remote.KeysLeft(c.keys) || !fileExists(c.destroying) {
		t.Fatalf("the interrupted destroy (exit %d): its keys there %v, its mark there %v", code, remote.KeysLeft(c.keys), fileExists(c.destroying))
	}
	ends := c.ends(activity.KindProjectUserDestroy)
	if len(ends) != 1 || ends[0].Result != activity.ResultFailed || ends[0].Step != "removal" {
		t.Fatalf("its ends %+v", ends)
	}
	// The words are what this checks: the line of a run that dropped the user's keys.
	if strings.Contains(ends[0].Msg, "nothing changed") {
		t.Errorf("a destroy that dropped its user's keys and wrote its marks says nothing changed: %q", ends[0].Msg)
	}
}

// BUG (review 2, Mythos): an interrupt that also ends what a removal's step runs (a Ctrl-C at
// a terminal on the server and systemd's TERM of a session both reach devopsy's docker beside
// it, which then fails saying "signal: interrupt") is said as that step's own failure, exit 1,
// with a fix to run again "once that is fixed", and written failed with exit 1: nothing is to
// be fixed, and the run was interrupted, exit 130, as the same interrupt a moment later (at
// the step's next check) is said. Every other interruptible step's failure goes through
// interrupted(ctx, err), which says so itself ("so a cancel always says interrupted"); round
// 1 made the removal's and the destroy's steps interruptible with checks of their own between
// them, and the destroy's loop makes its exit by hand, so a step that ends by the interrupt it
// was to be checked for misses both.
//
// Not parallel: it sets DEVOPSY_HOME, PATH and the host's root (newRemovalCut, t.Setenv), and
// sends this process SIGINT while the destroy has it caught.
func TestReview2MythosDestroyStepEndedByItsInterruptIsInterrupted(t *testing.T) {
	c := newRemovalCut(t)
	s := c.destroyServer()
	t.Setenv("PATH", c.bin+":/usr/bin:/bin")
	// The user's end fails as its docker, ended by the same signal, makes it fail.
	code := review2DestroyInterrupted(t, c, s, func(string) error { return errors.New("docker kill: signal: interrupt") })
	ends := c.ends(activity.KindProjectUserDestroy)
	if len(ends) != 1 || ends[0].Result != activity.ResultFailed || ends[0].Exit == nil {
		t.Fatalf("its ends %+v", ends)
	}
	if code != 130 || *ends[0].Exit != 130 {
		t.Errorf("a destroy whose step the interrupt ended exits %d, its line's exit %d: want 130, an interrupt's", code, *ends[0].Exit)
	}
	// Run again, it goes on from what is left and ends ok.
	if code := c.destroy(s, 0); code != 0 {
		t.Errorf("run again: exit %d", code)
	}
	if left := c.destroyedLeft(s); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

// BUG (review 2, Mythos): a destroy whose first step ends before its first change (its keys'
// lock given up after its minute, which ends it busy, or not opened) offers as its fix "the
// destroy stopped at the removal, devopsy-shop held by its mark meanwhile: once that is fixed,
// run it again, which goes on from what is left", and no mark was written, nothing holds the
// user, and nothing is left of a destroy that removed nothing. Round 1 gave the interrupt alone
// its own words there ("interrupted: nothing removed", by errInterrupted && !x.op.changed), one
// symptom's fix: what decides is that nothing changed yet (!x.op.changed), whatever the error,
// as the checks above the loop say theirs ("%w: nothing removed") and as the operation's own
// end goes by (resultOf).
func TestReview2MythosDestroyEndedBeforeItsFirstChangeClaimsNoMark(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	c.destroyServer()
	// The keys' lock cannot be opened: the removal's first stretch ends before anything of it.
	if err := os.MkdirAll(keysLockFile(c.keys), 0o700); err != nil {
		t.Fatal(err)
	}
	out, code := runDevopsy(t, t.TempDir(), c.env(), remote.ProjectUsersFlag, "remove", "shop", "--destroy")
	// Nothing of it began: no mark, the user's keys all there.
	if code == 0 || fileExists(c.destroying) || fileExists(c.removing) || !remote.KeysLeft(c.keys) {
		t.Fatalf("the destroy (exit %d): its mark there %v, its removal's %v, its keys there %v:\n%s", code, fileExists(c.destroying), fileExists(c.removing), remote.KeysLeft(c.keys), out)
	}
	ends := c.ends(activity.KindProjectUserDestroy)
	if len(ends) != 1 || ends[0].Result != activity.ResultFailed || len(ends[0].Changed) != 0 {
		t.Fatalf("its ends %+v", ends)
	}
	// The words are what this checks: what the operator is told holds the user.
	if strings.Contains(out, "held by its mark") {
		t.Errorf("a destroy that wrote no mark says its mark holds the user:\n%s", out)
	}
}
