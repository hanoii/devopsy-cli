package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// Review round 2 (opus2), a bug: round 1's fix gives an entry the door finds its ACL in
// makeEntry, but no request reaches makeEntry with an entry already there. bindEntries (the
// `entries` request at `compose config`, and `up`) skips any entry that exists, and the
// client's own makeEntry (mnt.go) and readyEntry (data.go) ask the door's `entry` only when
// their mkdir or create is refused, never for one there. So an entry a door made and was ended
// before its setfacl (the state round 1 found, an ask's sudo being in the caller's group) is
// still taken as made by every later request, and its project user still cannot write in it.
// Here the cut is a setfacl that fails for the new entry, which leaves the same state. The fix
// at the cause: a new entry is made whole with its ACL under a name of its own and renamed
// into place (RENAME_NOREPLACE, link for a file), so no cut leaves one without it.
//
// Not parallel: it sets PATH.
func TestReviewOpus2EntryCutBeforeItsACLGetsItFromTheNextStart(t *testing.T) {
	bin := t.TempDir()
	acl, cut := filepath.Join(bin, "acl.log"), filepath.Join(bin, "cut")
	// setfacl fails once for the entry, as a door ended there would leave it: made, no ACL.
	write(t, filepath.Join(bin, "setfacl"), `#!/bin/sh
for last; do :; done
case $last in
  */data) if [ ! -e '`+cut+`' ]; then : >'`+cut+`'; exit 1; fi ;;
esac
echo "$*" >>'`+acl+`'
`, 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: t.TempDir()}}
	name := "shop-prod"
	entry := filepath.Join(side.policy.Mnt(name), "data")
	file := map[string]any{"name": name, "services": map[string]any{"web": map[string]any{"volumes": []any{
		map[string]any{"type": "bind", "source": entry, "target": "/data"},
	}}}}
	same := func(p string) (string, error) { return p, nil }
	if err := side.bindEntries(file, name, same); err == nil {
		t.Fatal("the first request's setfacl failed, and bindEntries said nothing")
	}
	// The next start, `entries` or `up`, finds what the cut left.
	if err := side.bindEntries(file, name, same); err != nil {
		t.Fatal(err)
	}
	if log, _ := os.ReadFile(acl); !strings.Contains(string(log), entry) {
		t.Errorf("an entry left with no ACL by a cut got none from the next start: setfacl ran for %q", log)
	}
}

// Review round 2 (opus2), a bug: a judge's waits share one bound (doorSide.bound), but the
// lock of the project's record of claimed images is taken with its own waitBound
// (recordLock, through whileAUser), which a `judge images` takes for every claim it makes
// (record, unrecord, writeLogins). Past what is left of the shared bound it waits on alone, so
// the door can still go on after its caller's doorAskWait. The fix at the cause: recordLock
// takes the side's bound, as claimLock does (s.bound.within(waitBound)).
func TestReviewOpus2JudgeRecordLockWaitsWithinTheSharedBound(t *testing.T) {
	t.Parallel()
	side := &doorSide{
		policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: t.TempDir()},
		log:    report.New(io.Discard, false, 0),
		bound:  newSharedBound(time.Second),
	}
	lockFile := side.policy.ImagesFile() + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockFile), 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := os.OpenFile(lockFile, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- side.lockedRecord(func(l []claimed) ([]claimed, error) { return l, nil }) }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("the record's lock taken while held")
		}
	case <-time.After(5 * time.Second):
		t.Error("a judge's wait for the record's lock went on 5s past its shared bound of 1s")
		syscall.Flock(int(held.Fd()), syscall.LOCK_UN)
		<-done
	}
}
