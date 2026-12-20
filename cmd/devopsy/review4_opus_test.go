package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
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
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Found in review 4 (a bug of the door's from before this branch, the one round 3 fixed at five
// sites): the door's edit of a project user's sync keys (doorSide.syncKey, editSyncKeys,
// lockedKeys) takes their lock through takeKeysLock, a plain takeLock, so its wait's end is said
// on the caller's stderr with the lock held; and the sync key's fact (syncKeyFact) takes the
// project's turn under that lock, whose wait is said there too, the turn's heldSay holding only
// what is said once the turn is taken. endProjectUser takes that same lock before it ends the
// user's processes (--project-users remove, a key's removal): a project user whose door is
// stopped on a pipe it leaves unread keeps the lock, and its removal waits a minute and fails,
// the user's processes left running.
//
// Not parallel: the keys' lock and the turn say on the default logger.
func TestReview4OpusASyncKeysEditSaysNothingUnderItsLock(t *testing.T) {
	old := report.Default()
	defer report.SetDefault(old)
	_, pub, err := remote.NewSyncKey()
	if err != nil {
		t.Fatal(err)
	}
	tree := "/home/devopsy-shop/shop"
	for _, c := range []struct {
		name string
		// other holds the keys' lock until the edit says it waits for it.
		other bool
		edit  func(dir, file string) error
	}{
		{"its wait for the lock", true, func(_, file string) error {
			return editSyncKeys(file, "/usr/local/bin/devopsy", []string{"remove", "1762600000.00000a"}, time.Now(), nil, nil)
		}},
		{"its fact's wait for the project's turn", false, func(dir, file string) error {
			log := filepath.Join(dir, "activity.log")
			write(t, log, "", 0o600)
			turns := filepath.Join(dir, "turns", testProjectID)
			if err := os.MkdirAll(turns, 0o700); err != nil {
				return err
			}
			// Another request's turn, under way past this one's bound.
			turn, err := pathlock.Take(filepath.Join(turns, "lock"), "", syscall.LOCK_EX, nil)
			if err != nil {
				return err
			}
			defer turn.Close()
			side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Tree: tree}, claims: testShopClaims}
			side.writer = newDoorLines(activity.Log{Path: log, Max: activity.MaxDoorLine}, "devopsy-shop", "shop", testProjectID, testOp, "sync-key",
				doorTurns{dir: turns, caps: activity.DoorCapsOf(0), bound: newSharedBound(300 * time.Millisecond)})
			// Its turn runs out: the add is refused, said by the door once the edit let go.
			_ = editSyncKeys(file, "/usr/local/bin/devopsy", []string{"add", "1762600000.00000a", tree + "/prod", "vm2:prod", "-", strings.Fields(pub)[1]}, time.Now(), nil, side.syncKeyFact)
			return nil
		}},
	} {
		dir := t.TempDir()
		file := filepath.Join(dir, "sync-keys", "devopsy-shop")
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		lock := keysLockFile(file)
		var other *pathlock.Lock
		if c.other {
			if other, err = pathlock.Take(lock, "", syscall.LOCK_EX, nil); err != nil {
				t.Fatal(err)
			}
		}
		var mu sync.Mutex
		others, waiting := c.other, make(chan struct{})
		var under []string
		report.SetDefault(report.New(review4OpusWriter(func(p []byte) (int, error) {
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
			if l, err := pathlock.Open(lock); err == nil {
				if free, _ := l.Try(syscall.LOCK_EX); !free {
					under = append(under, string(p))
				}
				l.Close()
			}
			return len(p), nil
		}), false, 0))
		done := make(chan error, 1)
		go func() { done <- c.edit(dir, file) }()
		if c.other {
			select {
			case <-waiting:
			case err := <-done:
				t.Fatalf("%s: the edit ended behind another's, saying nothing: %v", c.name, err)
			case <-time.After(startWait):
				t.Fatalf("%s: the edit never said it waits", c.name)
			}
			mu.Lock()
			others = false
			mu.Unlock()
			if err := other.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if err := <-done; err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		mu.Lock()
		if len(under) > 0 {
			t.Errorf("%s: said with the sync keys' lock held: %q", c.name, under)
		}
		mu.Unlock()
	}
}

// Found in review 4 (left out of round 3's fix, internals/door.md's reason "other tenants take it
// shared"): a claim holds the server's image lock shared from its load to its record (claimLock),
// and says what it says there on its caller's stderr, here its wait for its own project's record
// of claimed images (recordLock), which another claim of the same project holds: a project user
// that runs two claims at once, its pipe left unread, keeps the server's image lock held for as
// long as it likes. Its exclusive takers are the deploy user's (--gc, a snapshot's pruning, a
// --destroy, --releases remove, --project-users remove --destroy of any project, a release's
// pruning, which skips while it is held): each waits its bound and fails, for every project.
func TestReview4OpusAClaimSaysNothingUnderTheServersImages(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fake := doorImageFake(t, dir)
	private := "registry.example.com/blog/private"
	fakeManifest(t, dir, plainManifest("private"), private+":1")
	imagesLock := filepath.Join(dir, remote.ImagesLock)
	var mu sync.Mutex
	var under []string
	said := review4OpusWriter(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		if f, err := os.OpenFile(imagesLock, os.O_RDWR, 0); err == nil {
			if free, _ := pathlock.TryFlock(f, syscall.LOCK_EX); !free {
				under = append(under, string(p))
			}
			f.Close()
		}
		return len(p), nil
	})
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(dir, "space")}, real: fake, imagesRoot: dir,
		log: report.New(said, false, 0), bound: newSharedBound(3 * time.Second)}
	// The request's logins, written once under the record's lock (whileAUser) before its claims.
	if _, err := side.logins(filepath.Join(dir, "none.json")); err != nil {
		t.Fatal(err)
	}
	// Another claim of the project's, its record's edit under way past this claim's bound.
	record := side.policy.ImagesFile() + ".lock"
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		t.Fatal(err)
	}
	other, err := pathlock.Take(record, "", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	// Its wait for the record runs out: the claim is refused, said by the door once it let go.
	_, _, _ = side.claim(private+":1", filepath.Join(dir, "none.json"))
	if c := readString(filepath.Join(dir, "calls")); !strings.Contains(c, "load") {
		t.Fatalf("the claim never loaded:\n%s", c)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(under) > 0 {
		t.Errorf("a claim said with the server's image lock held: %q", under)
	}
}

// Found in review 4: a heldSay holds what is said from the first take of its lock (hold) until
// release, and pathlock.Take lets that lock go and waits again, through the same wait, when the
// file it took was replaced meanwhile (removed, and made again by another request that holds
// it): that second wait goes on with no lock held, saying nothing, its words held until the lock
// it takes at last is let go. A first take that got its file at once said nothing before, so the
// wait after it is never announced.
func TestReview4OpusAWaitTakenAgainIsSaid(t *testing.T) {
	t.Parallel()
	said := &lockedBuffer{}
	h := newHeldSay(report.New(said, false, 0))
	wait := h.waiter(context.Background(), boundedWait{what: "the lock", bound: startWait})
	// Free at once, then found on a file another removed (pathlock's samePath): let go.
	if err := wait("", func() (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	// Taken again where the path is now, a file another request holds until the test lets go.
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
	// The wait's quiet is none: its first line comes at its first try.
	start := time.Now()
	for said.String() == "" && time.Since(start) < 5*time.Second {
		time.Sleep(10 * time.Millisecond)
	}
	announced := said.String()
	close(free)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	h.release()
	if announced == "" {
		t.Errorf("a wait taken again said nothing while it waited, then:\n%s", said.String())
	}
}

// Found in review 4: an ask's wait (doorAsked) ends with the ask whatever its end, and an ask
// past askQuiet that failed (the door refused it, or its bound ended it) says the wait done with
// its time, as a line it asked for that went in, where a stretch says its time once it went
// through, never on a failure: the line is lost, and the operator is told it waited it through.
//
// Not parallel: it sets PATH and the default logger.
func TestReview4OpusAFailedAskSaysNoTime(t *testing.T) {
	bin := t.TempDir()
	hold := filepath.Join(bin, "hold")
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\n"+testfile.Waits+"cat >/dev/null\nwaitGone "+remote.Quote(hold)+"\nexit "+strconv.Itoa(doorWaitRanOut)+"\n", 0o755)
	write(t, hold, "", 0o644)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := report.Default()
	defer report.SetDefault(old)
	said := &lockedBuffer{}
	report.SetDefault(report.New(said, false, 0))
	done := make(chan error, 1)
	go func() { done <- askActivity([]byte(`{"kind":"switch","phase":"note","env":"shop/prod"}` + "\n")) }()
	for start := time.Now(); !strings.Contains(said.String(), "waiting for the server's activity log"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("an ask past its quiet time said:\n%s", said.String())
		}
	}
	os.Remove(hold)
	err := <-done
	if err == nil || strings.Contains(said.String(), "done waiting for the server's activity log") {
		t.Errorf("an ask the door failed past its quiet time: %v, said:\n%s", err, said.String())
	}
}

// review4OpusWriter is a writer by its function.
type review4OpusWriter func([]byte) (int, error)

func (w review4OpusWriter) Write(p []byte) (int, error) { return w(p) }
