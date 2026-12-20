package uids

import (
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
)

// What a wait holds once it took its lock (Wait's release) the store lets go once per wait: for
// the claims' lock, which every tenant's request takes, only once that lock is free again, a
// lookup's, a read's or a free's; for a start lock, its own environment's, at once, the lock
// still held. Sound as reviewed (review 4): Wait's only callers are the store's own (wait for
// the claims' lock, waitOn for a start lock).
func TestReview4MythosAWaitsReleaseRunsOnceTheClaimsLockIsLetGo(t *testing.T) {
	t.Parallel()
	s := store(t)
	held := func(path string) bool {
		l, err := pathlock.Open(path)
		if err != nil {
			return false
		}
		defer l.Close()
		free, _ := l.Try(syscall.LOCK_EX)
		return !free
	}
	// Each release: the lock its wait was for, and whether that lock was held then.
	type let struct {
		lock string
		held bool
	}
	var lets []let
	takes := 0
	path := map[string]string{activity.LockUIDs: filepath.Join(s.Dir, ".lock")}
	s.Wait = func(lock, what string, try func() (bool, error)) (func(), error) {
		if ok, err := try(); err != nil || !ok {
			t.Fatalf("the wait for %s: %v, %v", what, ok, err)
		}
		takes++
		return func() { lets = append(lets, let{lock, held(path[lock])}) }, nil
	}
	o := env(t, "shop", "", "prod")
	p := o.ProjectOf()
	claims, starts := let{activity.LockUIDs, false}, let{activity.LockStart, true}
	// Two claims made, each under the claims' lock, then a read under it.
	if _, _, err := s.LookupPair(o); err != nil {
		t.Fatal(err)
	}
	if left, err := s.EnvClaimsLeft(p); err != nil || !left {
		t.Fatalf("the environment's claim left: %v, %v", left, err)
	}
	if !slices.Equal(lets, []let{claims, claims, claims}) {
		t.Fatalf("what the claims' lock's waits held was let go %+v, want once each, the lock free", lets)
	}
	// A start lock's, at once: before LockStart gives the lock.
	lets, path[activity.LockStart] = nil, filepath.Join(s.Dir, locksDir, o.String())
	start, err := s.LockStart(o, syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(lets, []let{starts}) {
		t.Errorf("what a start lock's wait held was let go %+v, want once, the lock held", lets)
	}
	if err := s.Free(o, start); err != nil {
		t.Fatal(err)
	}
	start.Close()
	// A free that reads under the claims' lock, its project's start lock held around it.
	lets, path[activity.LockStart] = nil, filepath.Join(s.Dir, locksDir, p.String())
	plock, err := s.LockStart(p, syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	defer plock.Close()
	if freed, err := s.FreeIfUnused(p, plock); err != nil || !freed {
		t.Fatalf("the project's claim freed: %v, %v", freed, err)
	}
	if !slices.Equal(lets, []let{starts, claims}) {
		t.Errorf("a free's waits let go %+v, want the start lock's at once, then the claims' lock's once it is free", lets)
	}
	if takes != 6 {
		t.Errorf("%d waits took a lock, want 6", takes)
	}
}
