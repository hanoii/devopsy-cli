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
)

// A project user's end (a key's removal, --project-users remove and its destroy: endProjectUser)
// drops its sync keys and ends its processes under its sync keys' lock, which that user's own
// door requests take too (sync-key, editSyncKeys). The door's stderr is its caller's pipe, so a
// door that says a line while it holds that lock stays there for as long as its caller leaves
// the line unread, and the end waits behind it: a minute, then it gives up with the user's
// processes still running, each time it is asked again, and nothing of devopsy's ends that door,
// which is the deploy user's. So a sync-key request says nothing while it holds the lock, as the
// locks of heldSay, and the end goes through whatever the door's caller leaves unread.
//
// BUG, found in review 4, open (this test fails): the sync keys' lock is taken through takeLock
// (takeKeysLock), whose wait says its end ("done waiting for another edit of <user>'s sync
// keys") once the lock is taken, on the caller's stderr. Two sync-key requests of one user at
// once make the wait, and the one that waited then holds the lock at that line for as long as
// its caller likes: a removed key's processes outlive its removal. The held-say fix (heldSay,
// takeHeldLock) left this lock out, and internals/door.md gives no reason for it.
//
// Not parallel: it sets DEVOPSY_HOME (the door's directory) and the default logger.
func TestReview4MythosAUsersEndWaitsBehindNoLineOfItsDoors(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	old := report.Default()
	defer report.SetDefault(old)
	const who = "devopsy-shop"
	keys, syncKeys := remote.DoorKeysFile(who), remote.DoorSyncKeysFile(who)
	write(t, keys, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g op@laptop\n", 0o600)
	side := &doorSide{policy: door.Policy{Project: "shop", User: who, Tree: filepath.Join(t.TempDir(), "shop"), Space: t.TempDir()}, keysFile: keys}
	var err error
	if side.keysAt, err = os.Stat(keys); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(syncKeys), 0o700); err != nil {
		t.Fatal(err)
	}
	lock := keysLockFile(syncKeys)
	// Another sync-key request of the user's, in its edit.
	other, err := pathlock.Take(lock, "the lock", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	var otherEnds sync.Once
	otherEnded := func() { otherEnds.Do(func() { other.Close() }) }
	defer otherEnded()
	// The door's stderr, its caller's pipe, with room for the wait's first line and no more: a
	// write of anything after it is held until the caller reads (read).
	var mu sync.Mutex
	var said, under []string
	waits, stuck, read := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var reads sync.Once
	callerReads := func() { reads.Do(func() { close(read) }) }
	defer callerReads()
	report.SetDefault(report.New(review4MythosWriter(func(p []byte) (int, error) {
		mu.Lock()
		said = append(said, string(p))
		n := len(said)
		if n > 1 && review4MythosHeld(lock) {
			under = append(under, string(p))
		}
		mu.Unlock()
		switch n {
		case 1:
			close(waits)
			return len(p), nil
		case 2:
			close(stuck)
		}
		<-read
		return len(p), nil
	}), false, 0))
	asked := make(chan int, 1)
	go func() { asked <- side.syncKey([]string{"remove", "1762600000.00000a"}) }()
	select {
	case <-waits:
	case code := <-asked:
		t.Fatalf("a sync-key request behind another's edit ended saying nothing: exit %d", code)
	case <-time.After(startWait):
		t.Fatal("a sync-key request behind another's edit never said it waits")
	}
	otherEnded()
	// The request goes on to a line its caller leaves unread, or ends having said no more.
	ended := false
	select {
	case <-stuck:
	case code := <-asked:
		if ended = true; code != 0 {
			t.Errorf("the sync-key request, once the lock was free: exit %d", code)
		}
	case <-time.After(startWait):
		t.Fatal("the sync-key request neither ended nor said more once the lock was free")
	}
	// The deploy user's end of the user, a key's removal's, a process and a stderr of its own.
	var once sync.Once
	endWaits, endedUser := make(chan struct{}), make(chan struct{})
	report.SetDefault(report.New(review4MythosWriter(func(p []byte) (int, error) {
		if strings.Contains(string(p), "waiting for") {
			once.Do(func() { close(endWaits) })
		}
		return len(p), nil
	}), false, 0))
	endErr := make(chan error, 1)
	go func() {
		endErr <- endProjectUser(who, 0, func(string) error {
			close(endedUser)
			return nil
		})
	}()
	select {
	case <-endedUser:
	case <-endWaits:
		t.Errorf("the end of %s's processes waits for its sync keys' lock, held by a door request of its own at a line its caller left unread", who)
	case <-time.After(startWait):
		t.Fatal("the end neither ended the user's processes nor said it waits")
	}
	// The caller reads at last.
	callerReads()
	if !ended {
		if code := <-asked; code != 0 {
			t.Errorf("the sync-key request, its line read: exit %d", code)
		}
	}
	if err := <-endErr; err != nil {
		t.Errorf("the end, once the door's line was read: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(under) > 0 {
		t.Errorf("the sync-key request said, holding its user's sync keys' lock: %q", under)
	}
}

// A sync's key the door adds is a line of the activity log, written under the user's sync keys'
// lock, last before the keys file is replaced (editSyncKeys' added, syncKeyFact), and a line
// waits its project's turn, which says its wait past doorTurnQuiet, and its end. Nothing of what
// the turn says reaches the request's caller's stderr while the sync keys' lock is held, which
// the deploy user's end of the user waits for (endProjectUser).
//
// BUG, found in review 4, open (this test fails): the turn's wait holds its words only from its
// own lock's take to its release (heldSay in doorLines.take), so under the sync keys' lock its
// first line goes out as it comes, and what it held once the turn is let go, the keys' lock
// still held. It is the second way to the hold of
// TestReview4MythosAUsersEndWaitsBehindNoLineOfItsDoors, which a fix of the keys' lock's own
// wait alone leaves: a user whose requests keep its turn busy for doorTurnQuiet makes it.
//
// Not parallel: it sets DEVOPSY_HOME (the door's directory) and the default logger, the one
// both waits say on in the door.
func TestReview4MythosASyncKeysLineSaysNothingOfItsTurnUnderTheirLock(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	old := report.Default()
	defer report.SetDefault(old)
	const who = "devopsy-shop"
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	write(t, log, "", 0o600)
	_, pub, err := remote.NewSyncKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, syncKeys := remote.DoorKeysFile(who), remote.DoorSyncKeysFile(who)
	write(t, keys, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g op@laptop\n", 0o600)
	tree := filepath.Join(dir, "shop")
	turns := filepath.Join(dir, "turns", testProjectID)
	if err := os.MkdirAll(turns, 0o700); err != nil {
		t.Fatal(err)
	}
	// Another request of the user's, at its own line's write.
	turn, err := pathlock.Take(filepath.Join(turns, "lock"), "the turn", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	var letGo sync.Once
	free := func() { letGo.Do(func() { turn.Close() }) }
	defer free()
	var mu sync.Mutex
	var under []string
	report.SetDefault(report.New(review4MythosWriter(func(p []byte) (int, error) {
		if review4MythosHeld(keysLockFile(syncKeys)) {
			mu.Lock()
			under = append(under, string(p))
			mu.Unlock()
		}
		// The other request's write ends once this one said it waits.
		free()
		return len(p), nil
	}), false, 0))
	// And where this one says nothing while it waits, a moment past the time it would have.
	timer := time.AfterFunc(doorTurnQuiet+500*time.Millisecond, free)
	defer timer.Stop()
	side := &doorSide{policy: door.Policy{Project: "shop", User: who, Tree: tree, Space: t.TempDir()}, claims: testShopClaims, keysFile: keys}
	if side.keysAt, err = os.Stat(keys); err != nil {
		t.Fatal(err)
	}
	side.writer = newDoorLines(activity.Log{Path: log, Max: activity.MaxDoorLine}, who, "shop", testProjectID, testOp, "sync-key",
		doorTurns{dir: turns, caps: activity.DoorCapsOf(activity.DoorLines)})
	start := time.Now()
	if code := side.syncKey([]string{"add", "1762600000.00000a", tree + "/prod", "vm2:prod", "-", strings.Fields(pub)[1]}); code != 0 {
		t.Fatalf("the sync's key, its line's turn let go: exit %d", code)
	}
	// Its turn was waited for past the time its wait is said from.
	if took := time.Since(start); took < doorTurnQuiet {
		t.Fatalf("the turn was let go after %s, before its wait had anything to say", took)
	}
	if ls := activityLinesAt(t, log); len(ls) == 0 || ls[len(ls)-1].Kind != activity.KindSyncKeyAdded {
		t.Errorf("the sync's key wrote %+v", ls)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(under) > 0 {
		t.Errorf("the sync-key request said, holding its user's sync keys' lock: %q", under)
	}
}

// A line a wait held while its lock was held (heldSay) is said, once the lock is let go, as it
// would have been said as it came: painted where its logger paints, as the wait's first line,
// which went out as it came.
//
// BUG, found in review 4, open (this test fails): what was held is passed on to the logger's
// writer itself (report.Held.PassOn), which paints nothing, so where that writer proves nothing
// (a terminal on the server, no session's token) the wait's first line is painted and its end is
// not.
func TestReview4MythosAHeldLineKeepsItsColor(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "lock")
	other, err := pathlock.Take(path, "the lock", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	var otherEnds sync.Once
	otherEnded := func() { otherEnds.Do(func() { other.Close() }) }
	defer otherEnded()
	var mu sync.Mutex
	var lines []string
	var once sync.Once
	waits := make(chan struct{})
	log := report.New(review4MythosWriter(func(p []byte) (int, error) {
		mu.Lock()
		for line := range strings.Lines(string(p)) {
			lines = append(lines, strings.TrimSuffix(line, "\n"))
		}
		mu.Unlock()
		once.Do(func() { close(waits) })
		return len(p), nil
	}), true, 0)
	done := make(chan error, 1)
	go func() {
		l, err := takeHeldLock(context.Background(), path, syscall.LOCK_EX, boundedWait{what: "another edit", bound: startWait, every: 10 * time.Millisecond}, log)
		if err == nil {
			err = l.Close()
		}
		done <- err
	}()
	select {
	case <-waits:
	case err := <-done:
		t.Fatalf("a take behind another's ended saying nothing: %v", err)
	case <-time.After(startWait):
		t.Fatal("a take behind another's never said it waits")
	}
	otherEnded()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(lines) < 2 {
		t.Fatalf("the wait said %q, want its start and its end", lines)
	}
	for _, line := range lines {
		if !strings.Contains(line, "\x1b[") {
			t.Errorf("a line of the wait's said with no color by a logger that paints: %q, of %q", line, lines)
		}
	}
}

// review4MythosWriter is a writer by its function.
type review4MythosWriter func([]byte) (int, error)

func (w review4MythosWriter) Write(p []byte) (int, error) { return w(p) }

// review4MythosHeld says whether the lock at path is held now, by anyone.
func review4MythosHeld(path string) bool {
	l, err := pathlock.Open(path)
	if err != nil {
		return false
	}
	defer l.Close()
	free, _ := l.Try(syscall.LOCK_EX)
	return !free
}
