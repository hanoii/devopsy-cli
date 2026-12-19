package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// testDoorUsers are doorUsers on a door directory of the test's own, its users users.
func testDoorUsers(t *testing.T, users map[string]remote.DoorUser) doorUsers {
	t.Helper()
	return doorUsers{dir: t.TempDir(), read: func() (*remote.Door, error) {
		return &remote.Door{Users: users}, nil
	}, log: report.New(io.Discard, false, 0)}
}

// A project user's id, as --project-users add takes it (doorUsers.idOf): one with none gets one,
// random, of its form, made as add then says, and the live users' list lists it right after;
// asked again (an add again) it keeps it, none made; renewed, for a Unix user add makes now, it replaces any id there, a leftover of a
// user of that name before; an id there that does not read is an error and stays as it is, never
// replaced. A link finding an id there takes it, as a request that lost the race to make one.
func TestProjectIDIsTheUnixUsers(t *testing.T) {
	t.Parallel()
	u := testDoorUsers(t, map[string]remote.DoorUser{"devopsy-shop": {Project: "shop"}})
	file := door.ProjectIDFileOf(u.dir, "shop")
	first, made, err := u.idOf("shop", false)
	if err != nil || !made || !door.ValidProjectID(first) || readString(file) != first+"\n" {
		t.Fatalf("a first id %q (made %v, %v), its file %q", first, made, err, readString(file))
	}
	if got := readString(door.LiveUsersOf(u.dir)); got != "devopsy-shop shop "+first+"\n" {
		t.Errorf("the live users after a first id: %q", got)
	}
	if again, made, err := u.idOf("shop", false); err != nil || made || again != first {
		t.Errorf("asked again: %q (made %v, %v), want %q kept", again, made, err, first)
	}
	renewed, made, err := u.idOf("shop", true)
	if err != nil || !made || !door.ValidProjectID(renewed) || renewed == first || readString(file) != renewed+"\n" {
		t.Errorf("renewed over %q: %q (%v), its file %q", first, renewed, err, readString(file))
	}
	if got := readString(door.LiveUsersOf(u.dir)); got != "devopsy-shop shop "+renewed+"\n" {
		t.Errorf("the live users after a renewed id: %q", got)
	}
	if got, err := writeProjectID(file, false); err != nil || got != renewed {
		t.Errorf("a link over an id there: %q (%v), want %q", got, err, renewed)
	}
	for _, bad := range []string{"", "0123456789ABCDEF\n", "0123456789abcde\n", "0123456789abcdef0\n"} {
		write(t, file, bad, 0o600)
		if got, _, err := u.idOf("shop", false); err == nil || !strings.Contains(err.Error(), file) || readString(file) != bad {
			t.Errorf("an id of %q: %q (%v), its file now %q", bad, got, err, readString(file))
		}
	}
	// Nothing of the temporary files stays beside the ids.
	if entries, _ := os.ReadDir(filepath.Dir(file)); len(entries) != 1 {
		t.Errorf("the ids' directory holds %v", entries)
	}
}

// The live users' list is a line for each project user with an id, by its name, an entry's
// and a door: users: line's alike, and none for a user with no id, which its rewrite never
// makes; it is replaced by rename, so a reader holding the old one reads it whole, and an id
// that does not read fails the rewrite and leaves the list as it was, never dropping its user.
func TestLiveUsersList(t *testing.T) {
	t.Parallel()
	u := testDoorUsers(t, map[string]remote.DoorUser{"devopsy-shop": {Project: "shop"}, "devopsy-blog": {Project: "blog"}, "devopsy-wiki": {Project: "wiki"}})
	write(t, door.ProjectIDFileOf(u.dir, "shop"), "00000000000000aa\n", 0o600)
	write(t, door.ProjectIDFileOf(u.dir, "blog"), "00000000000000bb\n", 0o600)
	list := door.LiveUsersOf(u.dir)
	if err := u.rewrite(); err != nil {
		t.Fatal(err)
	}
	const want = "devopsy-blog blog 00000000000000bb\ndevopsy-shop shop 00000000000000aa\n"
	if got := readString(list); got != want {
		t.Errorf("the list %q, want %q", got, want)
	}
	if fileExists(door.ProjectIDFileOf(u.dir, "wiki")) {
		t.Error("the rewrite made an id")
	}
	old, err := os.Open(list)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	write(t, door.ProjectIDFileOf(u.dir, "wiki"), "00000000000000cc\n", 0o600)
	if err := u.rewrite(); err != nil {
		t.Fatal(err)
	}
	if held, _ := io.ReadAll(old); string(held) != want || !strings.Contains(readString(list), "devopsy-wiki wiki 00000000000000cc\n") {
		t.Errorf("rewritten in place: a reader held %q, the list is %q", held, readString(list))
	}
	before := readString(list)
	write(t, door.ProjectIDFileOf(u.dir, "blog"), "not an id\n", 0o600)
	if err := u.rewrite(); err == nil || !strings.Contains(err.Error(), door.ProjectIDFileOf(u.dir, "blog")) || readString(list) != before {
		t.Errorf("an id that does not read: %v, the list now %q", err, readString(list))
	}
}

// A rewrite of the live users' list waits for another, said and bounded, and leaves the list as
// it was when the wait runs out. A request's start (doorSide.begin) is then refused, a wait
// that ran out at a judge (doorWaitRanOut), so the release says it ran out and the restart after
// a failed release says to try again, and like any refusal at another request.
func TestLiveUsersListWaitsForAnother(t *testing.T) {
	t.Parallel()
	u := testDoorUsers(t, map[string]remote.DoorUser{"devopsy-shop": {Project: "shop"}})
	var said bytes.Buffer
	u.log, u.wait = report.New(&said, false, 0), 300*time.Millisecond
	write(t, door.ProjectIDFileOf(u.dir, "shop"), "00000000000000aa\n", 0o600)
	held, err := pathlock.Take(door.LiveUsersOf(u.dir)+".lock", "", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := u.rewrite(); err == nil || !strings.HasSuffix(err.Error(), "another rewrite of the live project users' list did not end in 300ms") ||
		said.String() != "devopsy: waiting for another rewrite of the live project users' list, up to 300ms\n" || fileExists(door.LiveUsersOf(u.dir)) {
		t.Errorf("a rewrite beside another: %v, said:\n%s", err, said.String())
	}
	for request, want := range map[string]int{"judge": doorWaitRanOut, "compose": 2} {
		var refused bytes.Buffer
		if code := vetSide(t, &refused).begin(u, []string{request}); code != want {
			t.Errorf("a %s request's start beside another rewrite: exit %d, want %d, said:\n%s", request, code, want, refused.String())
		}
	}
}

// Bug: a full disk keeps a project from stopping. A request's start (doorSide.begin) rewrites
// the live users' list whatever it holds, and a full disk fails that write, so every request
// is refused by W0015 before the door knows what it asks: a stop, a down, a kill, and the uids
// a release's devopsy asks before any compose word, though the door lets a stop through when
// its line cannot be written (TestDoorRefusesAStartItCannotWrite). Seen on a server whose disk
// was filled: `stop`, `kill` and `down` refused, exit 1, W0015 said, W0016 never reached. Here
// the door's directory takes no file by its mode, as a full disk would, its list and its user's
// id already there as the last request left them.
func TestDoorStartOnAFullDiskLetsAStopThrough(t *testing.T) {
	t.Parallel()
	u := testDoorUsers(t, map[string]remote.DoorUser{"devopsy-shop": {Project: "shop"}})
	write(t, door.ProjectIDFileOf(u.dir, "shop"), "00000000000000aa\n", 0o600)
	if err := u.rewrite(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(u.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(u.dir, 0o700) })
	for _, request := range []string{"compose", "uids"} {
		var said bytes.Buffer
		if code := vetSide(t, &said).begin(u, []string{request}); code != 0 {
			t.Errorf("a %s request's start on a full disk: exit %d, want it to go on to what it asks, said:\n%s", request, code, said.String())
		}
	}
}

// A door request's start (doorSide.begin: doorUsers.idAtStart, then rewrite) rewrites the live
// users' list and gives its user's id: a door: users: user with no entry file and no id gets one there, its first need, and
// keeps it after; a user with an entry file and no id (one added before ids) gets none, its
// add again giving it one.
func TestDoorStartRewritesLiveUsers(t *testing.T) {
	t.Parallel()
	u := testDoorUsers(t, map[string]remote.DoorUser{"devopsy-shop": {Project: "shop"}, "devopsy-blog": {Project: "blog"}})
	write(t, door.EntryFileOf(u.dir, "blog"), "project: blog\n", 0o600)
	list := door.LiveUsersOf(u.dir)
	write(t, list, "devopsy-gone gone 00000000000000ff\n", 0o600)
	atStart := func(project string) (string, error) {
		id, err := u.idAtStart(project)
		if err == nil {
			err = u.rewrite()
		}
		return id, err
	}
	id, err := atStart("shop")
	if err != nil || !door.ValidProjectID(id) || readString(list) != "devopsy-shop shop "+id+"\n" {
		t.Fatalf("a config user's first request: id %q (%v), the list %q", id, err, readString(list))
	}
	if again, err := atStart("shop"); err != nil || again != id {
		t.Errorf("its next request: %q (%v), want %q", again, err, id)
	}
	write(t, list, "", 0o600)
	if got, err := atStart("blog"); err != nil || got != "" || fileExists(door.ProjectIDFileOf(u.dir, "blog")) || readString(list) != "devopsy-shop shop "+id+"\n" {
		t.Errorf("an entry with no id: %q (%v), the list %q", got, err, readString(list))
	}
}
