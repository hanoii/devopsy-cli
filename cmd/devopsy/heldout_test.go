package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// A wait for a lock the door takes that another's request or the deploy user takes says nothing
// on the door's output while the lock is held, and says its end once the lock is let go
// (lockHold, heldOut): a project's turn to write its lines; the live users' list's, every request's; the uid claims' lock, every
// tenant's; a project's starts' record, whose mutex a vet's bump takes for another project; a
// project's claimed images' record and a user's sync keys, which the admin's removal and end
// take; the server's image lock, a claim's, which the deploy user's removals take. The door's
// stderr is its caller's own pipe, and a line there its caller leaves unread would hold the lock
// for as long as the caller likes.
//
// Not parallel: the uid claims' store and the sync keys' lock say on the default logger.
func TestDoorSaysNothingWhileItHoldsALockOthersTake(t *testing.T) {
	old := report.Default()
	defer report.SetDefault(old)
	shop := uids.Owner{Project: "shop", Env: "prod"}
	closing := func(c interface{ Close() error }, err error) error {
		if err == nil {
			err = c.Close()
		}
		return err
	}
	for name, c := range map[string]struct {
		path func(dir string) string
		take func(dir string, log *report.Logger) error
	}{
		"a project's turn": {func(dir string) string { return filepath.Join(dir, "turns", "lock") }, func(dir string, log *report.Logger) error {
			if err := os.WriteFile(filepath.Join(dir, "activity.log"), nil, 0o600); err != nil {
				return err
			}
			w := newDoorLines(activity.Log{Path: filepath.Join(dir, "activity.log"), Max: activity.MaxDoorLine}, "devopsy-shop", "shop", testProjectID, testOp, "up",
				doorTurns{dir: filepath.Join(dir, "turns"), caps: activity.DoorCapsOf(0), bound: newSharedBound(startWait), say: log})
			l := w.line(activity.KindCompose)
			l.Verb = "up"
			_, err := w.fact(l)
			return err
		}},
		"the live users' list": {func(dir string) string { return door.LiveUsersOf(dir) + ".lock" }, func(dir string, log *report.Logger) error {
			return doorUsers{dir: dir, read: func() (*remote.Door, error) { return nil, nil }, log: log, wait: startWait}.rewrite()
		}},
		"the uid claims' lock": {func(dir string) string { return filepath.Join(dir, uids.DirName, ".lock") }, func(dir string, log *report.Logger) error {
			_, _, err := claimsStore(dir).LookupPair(shop)
			return err
		}},
		"a project's starts' record": {func(dir string) string { return door.GenerationMutexOf(dir, "shop") }, func(dir string, log *report.Logger) error {
			m, err := generations{doorDir: dir, log: log, wait: startWait}.mutex("shop")
			return closing(m, err)
		}},
		"a project's claimed images' record": {func(dir string) string { return filepath.Join(dir, "record.lock") }, func(dir string, log *report.Logger) error {
			l, err := recordLock(log, "shop", filepath.Join(dir, "record"), newSharedBound(startWait))
			return closing(l, err)
		}},
		"a user's sync keys": {func(dir string) string { return keysLockFile(filepath.Join(dir, "devopsy-shop")) }, func(dir string, log *report.Logger) error {
			l, err := takeKeysLock(context.Background(), filepath.Join(dir, "devopsy-shop"))
			return closing(l, err)
		}},
		"the server's images": {func(dir string) string { return filepath.Join(dir, remote.ImagesLock) }, func(dir string, log *report.Logger) error {
			unlock, err := imagesLock{root: dir, how: syscall.LOCK_SH, bound: startWait, who: "shop", doing: "claiming"}.take(context.Background(), log)
			if err == nil {
				unlock()
			}
			return err
		}},
	} {
		dir := t.TempDir()
		path := c.path(dir)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		// Another request's, under way.
		other, err := pathlock.Take(path, "the lock", syscall.LOCK_EX, nil)
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		others, waiting := true, make(chan struct{})
		var under, after []string
		said := writerFunc(func(p []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			if others {
				// The wait's first line, the lock still the other request's.
				select {
				case <-waiting:
				default:
					close(waiting)
				}
				return len(p), nil
			}
			if lockHeld(path) {
				under = append(under, string(p))
			} else {
				after = append(after, string(p))
			}
			return len(p), nil
		})
		// As the door's run says: through its output (runDoor).
		log := report.New(newHeldOut(said, false), false, 0)
		report.SetDefault(log)
		done := make(chan error, 1)
		go func() { done <- c.take(dir, log) }()
		select {
		case <-waiting:
		case err := <-done:
			t.Fatalf("%s: the take ended behind another's, saying nothing: %v", name, err)
		case <-time.After(startWait):
			t.Fatalf("%s: the take never said it waits", name)
		}
		mu.Lock()
		others = false
		mu.Unlock()
		if err := other.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("%s, once the lock was free: %v", name, err)
		}
		mu.Lock()
		if len(under) > 0 || len(after) == 0 {
			t.Errorf("%s: said while held %q, after %q", name, under, after)
		}
		mu.Unlock()
	}
}

// The door's output holds what is said, devopsy's lines and another program's bytes alike, from
// the first lock of its class taken until the last is let go, however they nest, then says it
// in order: a wait under a held lock, and a load's output under the server's image lock, are
// said after both.
func TestDoorOutputIsHeldUntilItsLastLockIsLetGo(t *testing.T) {
	t.Parallel()
	said := &lockedBuffer{}
	out := newHeldOut(said, false)
	log := report.New(out, false, 0)
	out.hold()
	out.hold()
	log.Info("waiting for the record")
	_, _ = out.Write([]byte("a load's output\n"))
	out.release()
	if said.String() != "" {
		t.Fatalf("said with one lock still held: %q", said.String())
	}
	out.release()
	if want := "devopsy: waiting for the record\na load's output\n"; said.String() != want {
		t.Errorf("said once the last lock was let go %q, want %q", said.String(), want)
	}
	log.Info("as it comes")
	if !strings.HasSuffix(said.String(), "devopsy: as it comes\n") {
		t.Errorf("said once nothing is held: %q", said.String())
	}
}

// A take that waits again, its file replaced meanwhile (pathlock.Take lets it go and waits on
// the file there now), lets its hold go first: that wait holds no lock, and is said as it comes.
func TestALockWaitedForAgainIsSaid(t *testing.T) {
	t.Parallel()
	said := &lockedBuffer{}
	log := report.New(newHeldOut(said, false), false, 0)
	h := holdOn(log)
	wait := h.waiter(context.Background(), boundedWait{what: "the lock", bound: startWait}, log)
	// Free at once, then found on a file another removed: let go, and waited for again.
	if err := wait("", func() (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	free := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- wait("", func() (bool, error) {
			select {
			case <-free:
				return true, nil
			default:
				return false, nil
			}
		})
	}()
	for start := time.Now(); !strings.Contains(said.String(), "waiting for the lock"); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("a wait taken again said nothing as it waited: %q", said.String())
		}
	}
	close(free)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	h.let()
}

// A line held while its lock was held is said once the lock is let go as it would have been said
// as it came: painted where its logger paints.
func TestAHeldLineKeepsItsColor(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "lock")
	other, err := pathlock.Take(path, "the lock", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	said := &lockedBuffer{}
	log := report.New(newHeldOut(said, true), true, 0)
	done := make(chan error, 1)
	go func() {
		l, err := takeHeldLock(context.Background(), path, syscall.LOCK_EX, boundedWait{what: "another edit", bound: startWait, every: 10 * time.Millisecond}, log)
		if err == nil {
			err = l.Close()
		}
		done <- err
	}()
	for start := time.Now(); said.String() == ""; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatal("a take behind another's never said it waits")
		}
	}
	other.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(said.String(), "\n"), "\n")
	if len(lines) < 2 {
		t.Fatalf("the wait said %q, want its start and its end", lines)
	}
	for _, line := range lines {
		if !strings.Contains(line, "\x1b[") {
			t.Errorf("a line of the wait's said with no color by a logger that paints: %q, of %q", line, lines)
		}
	}
}

// lockHeld says whether the lock at path is held now, by anyone.
func lockHeld(path string) bool {
	l, err := pathlock.Open(path)
	if err != nil {
		return false
	}
	defer l.Close()
	free, _ := l.Try(syscall.LOCK_EX)
	return !free
}
