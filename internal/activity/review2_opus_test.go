package activity

import (
	"errors"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/pathlock"
)

// A read lock held is a read of its project's under way, and CollectReadLocks removes it all the
// same where the owners it was given do not name its user: a flush whose owners were read before
// a new user's add rewrote the live users' list, that user's first read taking the lock between
// that look and the collect. The read goes on holding a lock on a file no longer there, and the
// next read of the project takes a new one and runs beside it: two reads of one project at once.
// A turns' directory is removed under its lock, tried once (FlushDoorTurns); a read lock is not.
//
// Review round 2 (Opus): fails until CollectReadLocks tries each lock once and leaves a held one
// for a later collect.
func TestCollectReadLocksLeavesAReadUnderWay(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "0123456789abcdef"+DoorReadSuffix)
	held := errors.New("held")
	first, err := pathlock.TakeOnce(file, syscall.LOCK_EX, held)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	// Owners read before the user was added: none of them names it.
	stale := func(string) (DoorOwner, bool) { return DoorOwner{}, false }
	CollectReadLocks(dir, stale, "")
	second, err := pathlock.TakeOnce(file, syscall.LOCK_EX, held)
	if err == nil {
		second.Close()
		t.Errorf("a second read took the project's read lock while the first held it: the collect removed a held lock")
	} else if !errors.Is(err, held) {
		t.Errorf("the second take: %v", err)
	}
}
