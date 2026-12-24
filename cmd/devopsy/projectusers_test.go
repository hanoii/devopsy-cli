package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"bytes"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/howto"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// A compose name is a project user's by the door's rule (door.Policy's OwnName): a longer
// project's names are that project's, the target's own included, whose first release has
// no directory yet.
func TestDoorNameOwner(t *testing.T) {
	t.Parallel()
	d := &remote.Door{Users: map[string]remote.DoorUser{"devopsy-shop": {Project: "shop"}, "devopsy-shop-admin": {Project: "shop-admin"}}}
	root := t.TempDir()
	type c struct{ project, want string }
	for name, c := range map[string]c{
		"shop-stage":      {"shop", "devopsy-shop"},
		"shop-eu-prod":    {"shop", "devopsy-shop"},
		"shop-admin-prod": {"shop", "devopsy-shop-admin"},
		"blog-prod":       {"blog", ""},
		"shopping-prod":   {"shopping", ""},
		// A deploy user's project shop-eu, before its first release.
		"shop-eu-stage": {"shop-eu", ""},
	} {
		if got, err := doorNameOwner(d, root, c.project, name); got != c.want || err != nil {
			t.Errorf("%s of %s: %q (%v), want %q", name, c.project, got, err, c.want)
		}
	}
	if got, err := doorNameOwner(nil, root, "shop", "shop-stage"); got != "" || err != nil {
		t.Errorf("no door: %q (%v)", got, err)
	}
	// A project in the release root holds its names too, the deploy user's own: one whose
	// name extends a project user's is not that user's.
	if err := os.Mkdir(filepath.Join(root, "shop-eu"), 0o700); err != nil {
		t.Fatal(err)
	}
	// So does one linked there, its disk mounted or not: its name is what holds them.
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "shop-us")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "not-mounted"), filepath.Join(root, "shop-ca")); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"shop-eu-prod": "", "shop-eur-prod": "devopsy-shop", "shop-stage": "devopsy-shop", "shop-us-prod": "", "shop-ca-prod": ""} {
		if got, err := doorNameOwner(d, root, "shop", name); got != want || err != nil {
			t.Errorf("%s, beside the release root's shop-eu: %q (%v), want %q", name, got, err, want)
		}
	}
	// A release root it cannot read is unknown, never a root with no project: a deploy
	// project's names would read as a project user's. A missing one too, which a project user
	// never sees (--project-users add makes the root first); with no project user, nothing of
	// the root changes the answer.
	gone := filepath.Join(t.TempDir(), "gone")
	if got, err := doorNameOwner(d, gone, "shop-eu", "shop-eu-prod"); err == nil || !strings.Contains(err.Error(), gone) {
		t.Errorf("a missing root: %q, %v", got, err)
	}
	if got, err := doorNameOwner(&remote.Door{}, gone, "shop", "shop-prod"); got != "" || err != nil {
		t.Errorf("a missing root, no project user: %q, %v", got, err)
	}
	if os.Getuid() != 0 {
		if err := os.Chmod(root, 0o300); err != nil {
			t.Fatal(err)
		}
		_, err := doorNameOwner(d, root, "shop-eu", "shop-eu-prod")
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err == nil || !strings.Contains(err.Error(), root) {
			t.Errorf("an unreadable root: %v", err)
		}
	}
}

// The door's other projects, which a project's names stop at (door.Policy.OwnName), are the
// door's users' and the release root's but its own: a root that does not read is an error,
// never none.
func TestOtherProjects(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, p := range []string{"shop", "blog"} {
		if err := os.Mkdir(filepath.Join(root, p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s := remote.DoorUser{Project: "shop", Others: []string{"shop-admin"}}
	if got, err := otherProjects(s, root); err != nil || strings.Join(got, " ") != "shop-admin blog" {
		t.Errorf("others: %v, %v", got, err)
	}
	if got, err := otherProjects(s, filepath.Join(root, "gone")); err == nil {
		t.Errorf("a missing root: %v", got)
	}
}

// Every script of the deploy user's on an environment whose compose name is a project
// user's stops before it changes anything (--release-settings, the first call of every
// one): a --destroy takes compose's project down by its name, that user's containers and
// volumes with it, and a release would leave a directory only --destroy removes.
func TestDeployUserLeavesAProjectUsersNames(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	home := filepath.Join(filepath.Dir(s.root), "home")
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  root: "+s.root+"\ndoor:\n  space: /var/lib/devopsy-door\n", 0o644)
	write(t, filepath.Join(home, "door", "users", "devopsy-shop.yaml"), "project: shop\n", 0o644)
	releases := func() int { e, _ := os.ReadDir(filepath.Join(s.root, "shop", "prod", "releases")); return len(e) }
	before := releases()
	// Its fix is the command typed, by that user's login, or in words when the address names no
	// server; never a placeholder.
	for _, args := range [][]string{{"@prod", "--destroy", "--yes"}, {"@prod", "--release"}, {"@devopsy@one:prod", "--release"}} {
		out, code := s.run(nil, args...)
		docker, _ := s.logs()
		fix := "address it as that user, devopsy-shop, by its login in the address"
		if args[0] != "@prod" {
			fix = "$ devopsy @devopsy-shop@one:prod --release\n"
		}
		if code == 0 || !strings.Contains(out, "compose project shop-prod is project user devopsy-shop's on this server") || !strings.Contains(out, fix) || strings.Contains(out, "<") ||
			strings.Contains(out, "cannot tell its release settings") || docker != "" {
			t.Errorf("%v (%d):\n%s\n%s", args, code, out, docker)
		}
	}
	if n := releases(); n != before {
		t.Errorf("a refused release left a release: %d, %d before", n, before)
	}
	// A project user's entry that does not read stops the script rather than passing it.
	write(t, filepath.Join(home, "door", "users", "devopsy-shop.yaml"), "project: [not, a, name\n", 0o644)
	out, code := s.run(nil, "@prod", "--destroy", "--yes")
	if docker, _ := s.logs(); code == 0 || !strings.Contains(out, "devopsy-shop.yaml") || strings.Contains(out, "cannot tell its release settings") || docker != "" {
		t.Errorf("a door that does not read (%d):\n%s\n%s", code, out, docker)
	}
	// Another project user's names leave the deploy user's alone.
	write(t, filepath.Join(home, "door", "users", "devopsy-shop.yaml"), "project: blog\n", 0o644)
	if err := os.Rename(filepath.Join(home, "door", "users", "devopsy-shop.yaml"), filepath.Join(home, "door", "users", "devopsy-blog.yaml")); err != nil {
		t.Fatal(err)
	}
	if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code != 0 {
		t.Errorf("--destroy beside another project user's names (%d):\n%s", code, out)
	}
	// A project user's project extending this one's name refuses its release, whatever its
	// environment: shop's environment eu-prod would be shop-eu's prod.
	users := filepath.Join(home, "door", "users")
	if err := os.Rename(filepath.Join(users, "devopsy-blog.yaml"), filepath.Join(users, "devopsy-shop-eu.yaml")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(users, "devopsy-shop-eu.yaml"), "project: shop-eu\n", 0o644)
	before = releases()
	if out, code := s.run(nil, "@prod", "--release"); code == 0 || !strings.Contains(out, "project shop shares compose names with project user devopsy-shop-eu here, shop-eu extends shop's name") {
		t.Errorf("a release beside a project user whose name extends the project's (%d):\n%s", code, out)
	}
	if n := releases(); n != before {
		t.Errorf("a refused release left a release: %d, %d before", n, before)
	}
	write(t, filepath.Join(users, "devopsy-shop-eu.yaml"), "project: blog\n", 0o644)
	if err := os.Rename(filepath.Join(users, "devopsy-shop-eu.yaml"), filepath.Join(users, "devopsy-blog.yaml")); err != nil {
		t.Fatal(err)
	}
	// A server's script addressed by that environment acts on none, so a project user's
	// names are no refusal there: --project-users add, run again, must reach the server.
	write(t, filepath.Join(home, "door", "users", "devopsy-shop.yaml"), "project: shop\n", 0o644)
	if out, code := s.run(nil, "@prod", "--project-users", "list"); code != 0 || strings.Contains(out, "under the names of project user") {
		t.Errorf("a server's script by the environment's address (%d):\n%s", code, out)
	}
}

// --project-users remove ends the project user's processes once its keys are gone, so the
// door answers no new call meanwhile: one it left running would outlive its logins. What the
// door kept for it goes too (its registry logins, its claimed images' record), another
// project's staying, and its entry stays. A kill that fails fails the command, which says the
// rest is done.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv), where the user's keys are.
func TestRemoveProjectUserEndsItsProcesses(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	entry := filepath.Join(t.TempDir(), "devopsy-shop.yaml")
	var ended []string
	end := func(fails error) func(string) error {
		return func(who string) error {
			if remote.KeysLeft(remote.DoorKeysFile(who)) {
				t.Errorf("%s's processes ended while its keys stay", who)
			}
			ended = append(ended, who)
			return fails
		}
	}
	write(t, entry, "project: shop\n", 0o600)
	// Its keys and its sync keys go with its entry: it logs in no more, by either.
	keys, syncKeys := remote.DoorKeysFile("devopsy-shop"), remote.DoorSyncKeysFile("devopsy-shop")
	write(t, keys, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g op@laptop\n", 0o600)
	write(t, syncKeys, "a sync's key\n", 0o600)
	other := remote.DoorKeysFile("devopsy-blog")
	write(t, other, "another's keys\n", 0o600)
	space := t.TempDir()
	logins, record := filepath.Join(space, "logins", "shop", "config.json"), filepath.Join(space, "images", "devopsy-shop")
	theirs := filepath.Join(space, "logins", "blog", "config.json")
	for _, f := range []string{logins, record, record + ".lock", theirs} {
		write(t, f, "{}\n", 0o600)
	}
	if code := removeProjectUser(&remote.Door{Space: space}, "shop", "devopsy-shop", entry, end(nil)); code != 0 || strings.Join(ended, " ") != "devopsy-shop" {
		t.Errorf("remove (exit %d) ended %q", code, ended)
	}
	if fileExists(logins) || fileExists(record) || fileExists(record+".lock") || !fileExists(theirs) {
		t.Errorf("after remove: its logins %v, its images' record %v and its lock %v, another's logins %v", fileExists(logins), fileExists(record), fileExists(record+".lock"), fileExists(theirs))
	}
	// Its entry stays, holding its names and its tree.
	if !fileExists(entry) || fileExists(keys) || fileExists(syncKeys) || !fileExists(other) {
		t.Errorf("after remove: its entry %v, its keys %v, its sync keys %v, another's keys %v", fileExists(entry), fileExists(keys), fileExists(syncKeys), fileExists(other))
	}
	ended = nil
	if code := removeProjectUser(nil, "shop", "devopsy-shop", entry, end(errors.New("no docker"))); code == 0 {
		t.Error("a kill that failed passes")
	}
	if !fileExists(remote.DoorEndingFile("devopsy-shop")) {
		t.Error("a kill that failed left no mark of the end pending")
	}
	// Asked again, the marked end completes and its mark goes.
	ended = nil
	if code := removeProjectUser(nil, "shop", "devopsy-shop", entry, end(nil)); code != 0 || strings.Join(ended, " ") != "devopsy-shop" || fileExists(remote.DoorEndingFile("devopsy-shop")) {
		t.Errorf("a removal asked again after a failed end (exit %d) ended %q, its mark there %v", code, ended, fileExists(remote.DoorEndingFile("devopsy-shop")))
	}
	ended = nil
	if code := removeProjectUser(nil, "shop", "devopsy-shop", filepath.Join(t.TempDir(), "devopsy-shop.yaml"), end(nil)); code == 0 || len(ended) != 0 {
		t.Errorf("no such user (exit %d) ended %q", code, ended)
	}
}

// --project-users remove drops the user's sync keys after its processes are ended, under the
// sync keys' lock (endProjectUser, as a key's removal does): a door request already past its
// sudo, which no end reaches, holds that lock with the user's keys file still as it found it,
// and writes its line before the removal gets the lock, so the removal drops it. Else the sync
// key would stay, and --authorized-keys print it for the Unix user, which stays too.
//
// The add here is the door's (editSyncKeys with its check under the lock): the removal runs
// while it holds the lock, past its check, as a request in flight does.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv), where the user's keys are.
func TestRemoveProjectUserDropsSyncKeysUnderTheirLock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DEVOPSY_HOME", home)
	who := "devopsy-shop"
	entry := remote.DoorDir() + "/users/" + who + ".yaml"
	// A server with an entry has a door: in its config, where the removal's rewrite of the live
	// users' list reads the users.
	write(t, filepath.Join(home, remote.ConfigFile), "door:\n  space: "+t.TempDir()+"\n", 0o600)
	keys, syncKeys := remote.DoorKeysFile(who), remote.DoorSyncKeysFile(who)
	write(t, entry, "project: shop\n", 0o600)
	write(t, keys, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g op@laptop\n", 0o600)
	_, pub, err := remote.NewSyncKey()
	if err != nil {
		t.Fatal(err)
	}
	blob := strings.Fields(pub)[1]
	removed := make(chan int, 1)
	// The door's check under the lock: the keys file is the one its request found. Then the
	// removal starts, and the request goes on to write once the removal reached the keys (or,
	// waiting for this lock as it should, got no further).
	still := func() error {
		if _, err := os.Stat(keys); err != nil {
			return err
		}
		go func() {
			removed <- removeProjectUser(&remote.Door{Space: t.TempDir()}, "shop", who, entry, func(string) error { return nil })
		}()
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if _, err := os.Stat(keys); err != nil {
				break
			}
		}
		return nil
	}
	if err := editSyncKeys(syncKeys, "/usr/local/bin/devopsy", []string{"add", "1762600000.00000a", "/home/devopsy-shop/shop/dev", "vm2:dev", "-", blob}, time.Now(), still, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-removed:
		if code != 0 {
			t.Fatalf("remove: exit %d", code)
		}
	case <-time.After(startWait):
		t.Fatal("remove did not end")
	}
	if data, err := os.ReadFile(syncKeys); err == nil {
		t.Errorf("a sync key added by a request in flight outlives --project-users remove:\n%s", data)
	}
}

// writeSyncKey writes a sync's key as the door writes it for who (remote.SyncKeyLine) into
// its sync keys file.
func writeSyncKey(t *testing.T, who string) {
	t.Helper()
	_, pub, err := remote.NewSyncKey()
	if err != nil {
		t.Fatal(err)
	}
	line, err := remote.SyncKeyLine("/usr/local/bin/devopsy", "1762600000.00000a", "/srv/shop/dev", "vm2:dev", false, strings.Fields(pub)[1], time.Now().Add(remote.SyncKeyLife))
	if err != nil {
		t.Fatal(err)
	}
	write(t, remote.DoorSyncKeysFile(who), line+"\n", 0o600)
}

// A project user's sync keys go before its processes are ended and stay gone through the end
// (endProjectUser, under their lock): sshd, told them by --authorized-keys, would otherwise
// take one a leaked key added for a login that lands after the end's last scan, its session
// the user's and past the key's removal.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv), where the user's sync keys are.
func TestSyncKeysOpenNoLoginThroughTheEnd(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	who := "devopsy-shop"
	writeSyncKey(t, who)
	var told bytes.Buffer
	err := endProjectUser(who, 0, func(string) error {
		// What sshd is told of the user's sync keys while its processes are ended.
		if code := printAuthorizedKeys(&told, remote.DoorSyncKeysFile(who)); code != 0 {
			t.Errorf("--authorized-keys' read of the sync keys: exit %d", code)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if told.Len() != 0 {
		t.Errorf("while %s's processes are ended, sshd still takes its sync key for a login:\n%s", who, told.String())
	}
	if fileExists(remote.DoorSyncKeysFile(who)) {
		t.Error("the sync keys stay after the end")
	}
}

// A door request begun before a user's end, its keysAt the keys file a key's removal left, adds
// no sync key after the end: the end makes that file anew (renewKeys), so the request's check
// under the sync keys' lock finds it changed. Else a leaked key's process, past its sudo,
// which no end reaches, would add one that outlives the removal for its life.
//
// Not parallel: it sets DEVOPSY_HOME (the door's directory).
func TestNoSyncKeyAddedPastTheEnd(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	tree := filepath.Join(t.TempDir(), "shop")
	_, pub, err := remote.NewSyncKey()
	if err != nil {
		t.Fatal(err)
	}
	blob := strings.Fields(pub)[1]
	_, kept, err := remote.NewSyncKey()
	if err != nil {
		t.Fatal(err)
	}
	keys := remote.DoorKeysFile("devopsy-shop")
	if err := os.MkdirAll(filepath.Dir(keys), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keys, []byte("ssh-ed25519 "+blob+" leaked@laptop\n"+strings.TrimSpace(kept)+" kept@laptop\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The removal of the leaked key, a rename as KeysRemoveScript's mv.
	if err := os.WriteFile(keys+".tmp", []byte(strings.TrimSpace(kept)+" kept@laptop\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(keys+".tmp", keys); err != nil {
		t.Fatal(err)
	}
	// A request the leaked key's process started meanwhile: runDoor finds a key left.
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Tree: tree, Space: t.TempDir()}}
	if !remote.KeysLeft(keys) {
		t.Fatal("no key left")
	}
	side.keysFile = keys
	if side.keysAt, err = os.Stat(keys); err != nil {
		t.Fatal(err)
	}
	// The end: the user's processes (not this request's, past its sudo), then its sync keys.
	if err := endProjectUser("devopsy-shop", 0, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if code := side.syncKey([]string{"add", "1762600000.000009", tree + "/prod", "vm2:prod", "-", blob}); code == 0 &&
		strings.Contains(readString(remote.DoorSyncKeysFile("devopsy-shop")), "1762600000.000009") {
		t.Errorf("a sync key added after the end of the user's processes: %q", readString(remote.DoorSyncKeysFile("devopsy-shop")))
	}
}

// --project-users add closes the deploy user's projects in the release root to everyone else:
// a project user enters the root to reach its own tree when it is not the deploy user's home,
// and what a project made before the server had project users (with the session's umask) is
// then that user's to read. Only a project's directory (none of a home's own, .cache or
// .config, nor the door's space) that the deploy user owns and others may enter changes, and
// add says which.
func TestCloseDeployProjects(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	space := filepath.Join(root, "door")
	for name, mode := range map[string]os.FileMode{"shop": 0o775, "blog": 0o755, "closed": 0o700, ".cache": 0o755, "door": 0o755} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(root, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(root, "note"), "a file\n", 0o644)
	if closed, err := closeDeployProjects(root, space, os.Getuid()+1); err != nil || len(closed) != 0 {
		t.Errorf("another user's directories closed: %q (%v)", closed, err)
	}
	closed, err := closeDeployProjects(root, space, os.Getuid())
	if err != nil || strings.Join(closed, " ") != "blog shop" {
		t.Fatalf("closed %q (%v)", closed, err)
	}
	for _, name := range []string{"shop", "blog", "closed"} {
		if fi, err := os.Stat(filepath.Join(root, name)); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v (%v)", name, fi.Mode(), err)
		}
	}
	for _, name := range []string{".cache", "door"} {
		if fi, err := os.Stat(filepath.Join(root, name)); err != nil || fi.Mode().Perm() != 0o755 {
			t.Errorf("%s, no project, closed: %v (%v)", name, fi.Mode(), err)
		}
	}
	if fi, _ := os.Stat(filepath.Join(root, "note")); fi.Mode().Perm() != 0o644 {
		t.Errorf("a file changed: %v", fi.Mode())
	}
}

// --project-users add, once it added a project user, warns of /proc as --project-users setup
// judges it (procHiding): a host that shows that user every other user's processes, in
// --server-info's words (processesShownWarning), and a /proc hidden another way the setup
// refuses (no gid=, a gid= of a group the deploy user is not in), in the setup's words, each
// once; it says nothing where /proc hides them as the setup leaves them or where it cannot
// tell. The mounts are a file of the test's, as the host root puts them, never the test
// machine's own /proc, and the groups the test's own.
func TestProjectUsersAddWarnsOfProcessesShown(t *testing.T) {
	t.Parallel()
	msg, detail, fixes := processesShownWarning("devopsy@one:")
	warning := strings.Join(report.Lines(report.WarnLevel, msg, []string{detail}, fixes), "\n") + "\n"
	// Its fix is the setup on the server as typed, by hand the processes topic.
	if !strings.Contains(warning, "devopsy: | set the server up for project users:\ndevopsy: | $ devopsy @devopsy@one: --project-users setup\n"+
		"devopsy: | or set it up by hand, with the steps this prints:\ndevopsy: | $ "+howto.Command(howto.Processes)+"\n") {
		t.Errorf("the warning's remedies:\n%s", warning)
	}
	me := deployUserName()
	for _, c := range []struct {
		name, mounts string // mounts "" writes no mounts file: another system
		member       bool   // the deploy user in group 990
		want         string
	}{
		{name: "shown", mounts: "proc /proc proc rw,nosuid,nodev,noexec,relatime 0 0\n", want: warning},
		{name: "hidden", mounts: "proc /proc proc rw,nosuid,nodev,noexec,relatime,gid=990,hidepid=invisible 0 0\n", member: true},
		{name: "hidden for a group the deploy user is not in", mounts: "proc /proc proc rw,nosuid,nodev,noexec,relatime,gid=990,hidepid=invisible 0 0\n",
			want: "devopsy: warning: /proc hides other users' processes (hidepid=invisible, gid=990), and the deploy user is not in that group\ndevopsy: | to fix it:\ndevopsy: | put " + me + " in the group proc-seers, as root\n"},
		{name: "hidden, by number, with no gid=", mounts: "proc /proc proc rw,relatime,hidepid=2 0 0\n",
			want: "devopsy: warning: /proc hides other users' processes (hidepid=2) with no gid=, so the deploy user sees only its own\ndevopsy: | to fix it:\ndevopsy: | add gid= with a group the deploy user is in to /proc's options where they are set (its line in /etc/fstab)\n"},
		{name: "no /proc mount", mounts: "sysfs /sys sysfs rw 0 0\n"},
		{name: "another system"},
	} {
		h := setupHost{root: t.TempDir()}
		if c.mounts != "" {
			write(t, h.path(procMounts), c.mounts, 0o644)
		}
		groups := func(key, who string) (string, string, bool) {
			if key != "990" {
				return "", "", false
			}
			return "proc-seers", "990", c.member && who == me
		}
		var out bytes.Buffer
		warnProcesses(report.New(&out, false, 0), h, "devopsy@one:", groups)
		if out.String() != c.want {
			t.Errorf("%s: said %q, want %q", c.name, out.String(), c.want)
		}
	}
}

// --project-users add's last line names the user and its entry, and whether it was there
// already, a second add being no failure (it finishes a cut add, brings back a removed user);
// while the user has no key, the ways to its keys: adding one, a key's file by its placeholder,
// the operator's to name, by the address as typed when the session named it, then keyWays' pairs
// (made and added as the deploy user, or made without a target), the first after an "or", and a
// restricted one for CI. With no address known each hint that needs one names the server by its
// placeholder, the CI one too, never "the same way" after the pair made without a target, where
// --for is refused; that pair stays a command, which needs none.
func TestProjectUsersAddSaysTheWayToKeys(t *testing.T) {
	t.Parallel()
	way := func(ref, with string) string {
		return "devopsy: | it has no key yet: add each person's public key, with " + with + ":\ndevopsy: | $ devopsy @" + ref + " --ssh-keys --for shop add {public-key-file}\n"
	}
	file := "the public key file in place of {public-key-file}"
	without := "devopsy: | or make a key without a target, and the server's admin then adds it:\ndevopsy: | $ devopsy --ssh-keys-generate devopsy-shop\n"
	generate := "devopsy: | or make a key for devopsy-shop and add it:\ndevopsy: | $ devopsy @devopsy@one: --ssh-keys-generate --for shop\n" + without +
		"devopsy: | or make and add a restricted key, for CI:\ndevopsy: | $ devopsy @devopsy@one: --ssh-keys-generate --for shop --restricted\n"
	for _, c := range []struct {
		ref       string
		had, keys bool
		gave      string
		want      string
	}{
		{"devopsy@one:", false, false, "", "devopsy: project user devopsy-shop for shop, its entry in /e\n" + way("devopsy@one:", file) + generate},
		{"", false, false, "", "devopsy: project user devopsy-shop for shop, its entry in /e\n" + way("{server}:", "the server's address in place of {server} and "+file) +
			"devopsy: | or make a key for devopsy-shop and add it, with the server's address in place of {server}:\ndevopsy: | $ devopsy @{server}: --ssh-keys-generate --for shop\n" + without +
			"devopsy: | or make and add a restricted key, for CI, with the server's address in place of {server}:\ndevopsy: | $ devopsy @{server}: --ssh-keys-generate --for shop --restricted\n"},
		{"devopsy@one:", true, false, "", "devopsy: project user devopsy-shop for shop is there already, its entry in /e\n" + way("devopsy@one:", file) + generate},
		{"devopsy@one:", true, true, "", "devopsy: project user devopsy-shop for shop is there already, its entry in /e\n"},
		// One there with no id (added before devopsy gave ids) is given one, and that is said.
		{"devopsy@one:", true, true, "00000000000000aa", "devopsy: gave project user devopsy-shop for shop its id 00000000000000aa, its entry in /e\n"},
	} {
		var out bytes.Buffer
		sayAdded(report.New(&out, false, 0), "devopsy-shop", "shop", "/e", c.ref, c.had, c.keys, c.gave)
		if out.String() != c.want {
			t.Errorf("%+v: said %q, want %q", c, out.String(), c.want)
		}
	}
}

// A project user whose Unix user is gone already runs nothing to end: its removal goes on to
// what the door kept rather than failing on the lookup.
func TestEndUserOfAUserGone(t *testing.T) {
	t.Parallel()
	if err := endUser("devopsy-nosuchuser-zz9"); err != nil {
		t.Errorf("a user gone: %v", err)
	}
}

// A removal's mark (remote.DoorRemovingFile) holds what is left of it until done: settled by
// the end that keysSettle runs, what the door kept for the project goes (its logins, its record
// and the record's lock), then both marks; with no mark, the end touches none of it.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv), where the door's config and marks are.
func TestPendingRemovalFinishesWhatItKept(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DEVOPSY_HOME", home)
	space := t.TempDir()
	write(t, filepath.Join(home, remote.ConfigFile), "door:\n  space: "+space+"\n", 0o600)
	logins := filepath.Join(door.LoginsDirOf(space, "shop"), "config.json")
	record := door.ImagesFileOf(space, "shop")
	for _, f := range []string{logins, record, record + ".lock"} {
		write(t, f, "{}\n", 0o600)
	}
	// With no removal pending, a key's end leaves them.
	if err := finishPendingRemoval("devopsy-shop"); err != nil || !fileExists(logins) || !fileExists(record) {
		t.Fatalf("a key's end with no removal pending (%v): its logins %v, its record %v", err, fileExists(logins), fileExists(record))
	}
	write(t, remote.DoorRemovingFile("devopsy-shop"), "shop\n", 0o600)
	write(t, remote.DoorEndingFile("devopsy-shop"), "", 0o600)
	if err := finishPendingRemoval("devopsy-shop"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{logins, record, record + ".lock", remote.DoorRemovingFile("devopsy-shop"), remote.DoorEndingFile("devopsy-shop")} {
		if fileExists(f) {
			t.Errorf("a pending removal finished left %s", f)
		}
	}
}

// A --project-users remove cut before its keys went is finished by a removal asked again,
// its keys included: sshd takes keys from the file alone, so a removal that said them removed
// and left them would let the removed user log in.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv), where the user's keys are.
func TestRemovalAskedAgainTakesTheKeys(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	entry := filepath.Join(t.TempDir(), "devopsy-shop.yaml")
	keys := remote.DoorKeysFile("devopsy-shop")
	// As a first removal cut before its keys' write left it: its marks, the entry gone, the keys.
	write(t, keys, removedUserKey, 0o600)
	write(t, remote.DoorRemovingFile("devopsy-shop"), "shop\n", 0o600)
	write(t, remote.DoorEndingFile("devopsy-shop"), "", 0o600)
	if code := removeProjectUser(&remote.Door{Space: t.TempDir()}, "shop", "devopsy-shop", entry, func(string) error { return nil }); code != 0 {
		t.Fatalf("a removal asked again: exit %d", code)
	}
	if remote.KeysLeft(keys) {
		t.Error("a removal asked again said the user's keys removed, and they are there: sshd still takes them")
	}
}

// removedUserKey is a project user's key, for the tests of its removal.
const removedUserKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g op@laptop\n"

// A user under door: users: in the config is removed as any is, its entry aside (the admin's,
// which the removal names to drop): its keys emptied, which sshd takes from the keys file
// alone, its sync keys and processes ended, what the door kept gone; once the admin drops the
// line, nothing of it logs in.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv), where the user's keys are.
func TestRemovalOfAConfigUserLeavesNoKeys(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	who := "devopsy-shop"
	entry := remote.DoorDir() + "/users/" + who + ".yaml"
	keys, syncKeys := remote.DoorKeysFile(who), remote.DoorSyncKeysFile(who)
	write(t, keys, removedUserKey, 0o600)
	write(t, syncKeys, "a sync's key\n", 0o600)
	var ended []string
	end := func(w string) error { ended = append(ended, w); return nil }
	inConfig := &remote.Door{Space: t.TempDir(), Users: map[string]remote.DoorUser{who: {Project: "shop"}}}
	if code := removeProjectUser(inConfig, "shop", who, entry, end); code == 0 {
		t.Fatal("a config user's removal passed")
	}
	// The admin follows the refusal: the user goes from config.yaml, and the removal is asked again.
	gone := &remote.Door{Space: inConfig.Space}
	code := removeProjectUser(gone, "shop", who, entry, end)
	var printed bytes.Buffer
	_ = printAuthorizedKeys(&printed, keys)
	if remote.KeysLeft(keys) || strings.Contains(printed.String(), "AAAA") || fileExists(syncKeys) || len(ended) == 0 {
		t.Errorf("a config user removed as devopsy says (exit %d): sshd still takes its key %v, its sync keys there %v, its processes ended %q",
			code, strings.Contains(printed.String(), "AAAA"), fileExists(syncKeys), ended)
	}
}

// --project-users add refuses a server without sudo, visudo or setfacl first, before anything
// changes, naming what is missing and the tools topic: past that point a missing visudo fails
// the sudo rules' check, and a missing setfacl a bare exec, halfway through.
func TestProjectUsersAddRefusesWithoutTheDoorsTools(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	space := t.TempDir()
	write(t, filepath.Join(home, remote.ConfigFile), "door:\n  space: "+space+"\n", 0o600)
	// A PATH with no sudo and no setfacl; visudo may still be found in sbin.
	out, code := runDevopsy(t, t.TempDir(), []string{"DEVOPSY_HOME=" + home, "PATH=" + t.TempDir()}, remote.ProjectUsersFlag, "add", "shop")
	if code != 1 || !strings.Contains(out, "devopsy: error: no sudo or ") || !strings.Contains(out, " on this server, which project users need: no project user made\n") ||
		!strings.Contains(out, "$ "+howto.Command(howto.ProjectUsers)+"\n") {
		t.Errorf("add without the door's tools (%d):\n%s", code, out)
	}
	if entries, _ := os.ReadDir(home); len(entries) != 1 {
		t.Errorf("add without the door's tools changed its config's directory: %v", entries)
	}
}

// --project-users add on a server with no door names the setting, the setup as its fix, then
// the project-users topic, whose steps make the door's directory and its config, as the other
// way after it.
func TestProjectUsersAddWithoutADoorNamesItsSteps(t *testing.T) {
	t.Parallel()
	out, code := runDevopsy(t, t.TempDir(), []string{remote.ServerEnv + "=devopsy@one:"}, remote.ProjectUsersFlag, "add", "shop")
	if code != 1 || !strings.Contains(out, "this server is not ready for project users: ") || !strings.Contains(out, " has no \"door: space:\"\n") ||
		!strings.Contains(out, "devopsy: | to fix it:\ndevopsy: | set the server up for project users:\ndevopsy: | $ devopsy @devopsy@one: --project-users setup\n"+
			"devopsy: | or set it up by hand, with the steps this prints:\ndevopsy: | $ "+howto.Command(howto.ProjectUsers)+"\n") {
		t.Errorf("add with no door (%d):\n%s", code, out)
	}
	// With no server named, the setup by the server's placeholder, which its text names.
	out, _ = runDevopsy(t, t.TempDir(), nil, remote.ProjectUsersFlag, "add", "shop")
	if !strings.Contains(out, "devopsy: | set the server up for project users, with the server's address in place of {server}:\ndevopsy: | $ devopsy @{server}: --project-users setup\n") {
		t.Errorf("add with no door, no server named:\n%s", out)
	}
}

// --project-users list says a project user with no key that still holds anything a plain
// remove refuses for and its destroy removes (heldBy: its claims, the containers, volumes and
// networks under its names, its mnts, images and door directories), each a detail, a
// container by its name, with its destroy offered
// by the session's server, by the server's placeholder with none. One with a key, or holding
// nothing, is no such line, nor one whose destroy did not complete: its own line says how to
// complete it, by the same address or placeholder, and no key takes it back while its mark holds it. Each user's line ends with its
// project id, or no id, and an id that does not read is said with its way out.
func TestProjectUsersListSaysKeyless(t *testing.T) {
	t.Parallel()
	home, root := t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  root: "+root+"\ndoor:\n  space: "+t.TempDir()+"\n  users:\n    devopsy-shop: {project: shop}\n    devopsy-blog: {project: blog}\n    devopsy-wiki: {project: wiki}\n    devopsy-news: {project: news}\n    devopsy-mail: {project: mail}\n", 0o644)
	write(t, filepath.Join(home, "door", "keys", "devopsy-blog"), "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g op@laptop\n", 0o600)
	write(t, door.ProjectIDFileOf(filepath.Join(home, "door"), "blog"), "00000000000000bb\n", 0o600)
	write(t, door.ProjectIDFileOf(filepath.Join(home, "door"), "wiki"), "not an id\n", 0o600)
	// mail's destroy did not complete (remote.DoorDestroyingFile), its claim still there.
	write(t, filepath.Join(home, "door", "keys", "devopsy-mail.destroying"), "mail\nhome /home/devopsy-mail\nuid 50000\n", 0o600)
	for _, o := range []uids.Owner{{Project: "shop", Env: "prod"}, {Project: "blog", Env: "prod"}, {Project: "mail", Env: "prod"}} {
		if _, err := uids.StoreAt(root).Lookup(o); err != nil {
			t.Fatal(err)
		}
	}
	bin := t.TempDir()
	// news holds only a volume, which a plain remove of it refuses for.
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
case "$1 $2" in
  'ps -a') echo '["c1c1c1c1","shop-stage","","","shop-stage-web-1"]'; echo '["c2","blog-dev","","","blog-dev-web-1"]'; echo '["c3","other-prod","","","other-prod-web-1"]' ;;
  'volume ls') echo '["news-prod_db","news-prod"]' ;;
esac
`, 0o755)
	// wiki's id that does not read keeps the door from serving anyone: the list says W0014 first
	// and fails, as every request of the server's project users is refused (doorServes).
	out, code := runDevopsy(t, t.TempDir(), []string{"DEVOPSY_HOME=" + home, "PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin"}, "--project-users-step", "list")
	if code != 1 || !strings.HasPrefix(out, "devopsy: error: "+report.DoorConfigUnread.Msg()+"\n") || !strings.Contains(out, "devopsy: devopsy-shop has no key and still holds:\n"+
		"devopsy: | the uid claims env:shop:prod\n"+
		"devopsy: | the containers shop-stage-web-1\n"+
		"devopsy: | to remove the project user and what it holds, with the server's address in place of {server}:\n"+
		"devopsy: | $ devopsy @{server}: --project-users remove shop --destroy\n"+
		"devopsy: | or, to keep the project user, add a person's key, with the server's address in place of {server} and the public key file in place of {public-key-file}:\n"+
		"devopsy: | $ devopsy @{server}: --ssh-keys --for shop add {public-key-file}\n") ||
		!strings.Contains(out, "devopsy: | run the destroy again, which completes it, with the server's address in place of {server}:\n"+
			"devopsy: | $ devopsy @{server}: --project-users remove mail --destroy\n") ||
		!strings.Contains(out, "devopsy: devopsy-news has no key and still holds:\ndevopsy: | the volumes news-prod_db\n") ||
		strings.Contains(out, "devopsy-blog has") || strings.Contains(out, "devopsy-wiki has") ||
		!strings.Contains(out, "devopsy-mail: the destroy of mail's project user did not complete") || strings.Contains(out, "devopsy-mail has") ||
		!strings.Contains(out, "devopsy-blog  project blog  no Unix user  1 key   id 00000000000000bb\n") || !strings.Contains(out, "devopsy-shop  project shop  no Unix user  0 keys  no id\n") ||
		!strings.Contains(out, "devopsy-wiki  project wiki  no Unix user  0 keys  id unread\n") ||
		!strings.Contains(out, "devopsy: warning: "+door.ProjectIDFileOf(filepath.Join(home, "door"), "wiki")+" holds no project id (16 lowercase hex digits)\n"+
			"devopsy: | the door refuses every project user's request while it does not read\ndevopsy: | to fix it:\ndevopsy: | remove that file, then add the user again, which gives it a new id\n") {
		t.Errorf("list (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, t.TempDir(), []string{"DEVOPSY_HOME=" + home, "PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", remote.ServerEnv + "=devopsy@vm1:"}, "--project-users-step", "list")
	if code != 1 || !strings.Contains(out, "devopsy: | the containers shop-stage-web-1\n"+
		"devopsy: | to remove the project user and what it holds:\n"+
		"devopsy: | $ devopsy @devopsy@vm1: --project-users remove shop --destroy\n") ||
		!strings.Contains(out, "devopsy: | run the destroy again, which completes it:\n"+
			"devopsy: | $ devopsy @devopsy@vm1: --project-users remove mail --destroy\n") {
		t.Errorf("list in a session (%d):\n%s", code, out)
	}
	// A user's entry that does not read is the door's settings not reading, said by the code
	// a project user is refused with, the error its detail.
	write(t, filepath.Join(home, "door", "users", "devopsy-x.yaml"), "project: x\nshell: /bin/sh\n", 0o644)
	out, code = runDevopsy(t, t.TempDir(), []string{"DEVOPSY_HOME=" + home, "PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin"}, "--project-users-step", "list")
	if code == 0 || !strings.Contains(out, "devopsy: error: "+report.DoorConfigUnread.Msg()+"\ndevopsy: | ") || !strings.Contains(out, `unknown key "shell"`) {
		t.Errorf("list with an entry that does not read (%d):\n%s", code, out)
	}
}

// A project user's id is given once: the next past both the record's highest and the highest
// of the range in passwd and group (ids outside it ignored), recorded before the user is
// made, so an add after a removal never takes the removed user's uid, which its files left on
// the host still carry; once the range is spent, add refuses.
func TestTakeProjectID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	record, passwd, group := filepath.Join(dir, "door", "uids-given"), filepath.Join(dir, "passwd"), filepath.Join(dir, "group")
	write(t, passwd, "root:x:0:0::/root:/bin/sh\ndevopsy-shop:x:50000:50000::/home/devopsy-shop:/x\nnobody:x:65534:65534::/:/x\n", 0o644)
	write(t, group, "devopsy-shop:x:50000:\ndevopsy-blog:x:50003:\n", 0o644)
	take := func() int {
		t.Helper()
		n, err := takeProjectID(record, passwd, group)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := take(); n != 50004 || strings.TrimSpace(readString(record)) != "50004" {
		t.Errorf("first id %d, recorded %q", n, readString(record))
	}
	// The user removed (its lines gone), its id stays given.
	write(t, passwd, "root:x:0:0::/root:/bin/sh\n", 0o644)
	write(t, group, "", 0o644)
	if n := take(); n != 50005 {
		t.Errorf("an id after the users went: %d", n)
	}
	write(t, record, fmt.Sprintf("%d\n", door.ProjectIDMax), 0o600)
	if _, err := takeProjectID(record, passwd, group); err == nil || !strings.Contains(err.Error(), "was given once already") {
		t.Errorf("a range spent: %v", err)
	}
}

// A group of the user's name with no user, which an add cut after its groupadd leaves, gives
// its gid to the next add, which then takes no new id; one with a member or out of the project
// users' range is someone else's, and refused.
func TestLeftGroupID(t *testing.T) {
	t.Parallel()
	group := filepath.Join(t.TempDir(), "group")
	for _, c := range []struct {
		file      string
		gid       int
		left, bad bool
	}{
		{file: "users:x:100:\n"},
		{file: "users:x:100:\ndevopsy-shop:x:50002:\n", gid: 50002, left: true},
		{file: "devopsy-shop:x:50002:alice\n", bad: true},
		{file: "devopsy-shop:x:1001:\n", bad: true},
	} {
		write(t, group, c.file, 0o644)
		gid, left, err := leftGroupID(group, "devopsy-shop")
		if gid != c.gid || left != c.left || (err != nil) != c.bad || (c.bad && !strings.Contains(err.Error(), "no project user's left")) {
			t.Errorf("%q: gid %d, left %v, %v", c.file, gid, left, err)
		}
	}
}

// Asked as a project user, --project-users names the deploy user's address with the words as
// typed, none added: bare, the command offered ends at --project-users, so it copies as it is.
func TestProjectUsersAskedAsAProjectUser(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	for _, words := range [][]string{nil, {"list"}, {"remove", "shop", "--destroy"}, {"remove", "shop", "--destroy", "--yes"}} {
		out, code := s.run([]string{"FAKE_PROJECT_HOST=one"}, append([]string{"@devopsy@one:", "--project-users"}, words...)...)
		want := strings.Join(append([]string{"@one: --project-users"}, words...), " ") + "\n"
		if code != 1 || !strings.Contains(out, "only the server's deploy user may manage the server's project users") || !strings.Contains(out, want) {
			t.Errorf("%v (%d), want %q:\n%s", words, code, want, out)
		}
	}
}

// The admin's --project-users says, by the code its project users are refused with, whatever
// keeps the door from serving them (doorServes): a door: with no space:, a release root that
// does not read, a Docker config whose proxy holds a login, never said, or that is no JSON; the
// listing then fails on it, as their every request does.
func TestProjectUsersListSaysTheDoorCannotServe(t *testing.T) {
	t.Parallel()
	served := "door:\n  space: " + t.TempDir() + "\n  users:\n    devopsy-shop: {project: shop}\n"
	for name, conf := range map[string]string{
		"a proxy with a login":            served,
		"a Docker config that is no JSON": served,
		"no space":                        "releases:\n  root: " + t.TempDir() + "\ndoor:\n  users:\n    devopsy-shop: {project: shop}\n",
		"a release root gone":             "releases:\n  root: " + filepath.Join(t.TempDir(), "gone") + "\ndoor:\n  space: " + t.TempDir() + "\n  users:\n    devopsy-shop: {project: shop}\n",
	} {
		home := t.TempDir()
		write(t, filepath.Join(home, "config.yaml"), conf, 0o644)
		want := ""
		if docker := map[string]string{"a proxy with a login": `{"proxies":{"default":{"httpProxy":"http://alice:s3cret@proxy.example.com:3128"}}}`, "a Docker config that is no JSON": "s3cret"}[name]; docker != "" {
			want = filepath.Join(home, ".docker", "config.json")
			write(t, want, docker, 0o600)
		}
		out, code := runDevopsy(t, t.TempDir(), []string{"HOME=" + home, "DEVOPSY_HOME=" + home, "PATH=" + fakeBin(t) + ":/usr/bin:/bin"}, "--project-users-step", "list")
		if !strings.Contains(out, want) || strings.Contains(out, "s3cret") {
			t.Errorf("%s: the list names no %s, or says its value:\n%s", name, want, out)
		}
		if code == 0 || !strings.Contains(out, "devopsy: error: "+report.DoorConfigUnread.Msg()+"\ndevopsy: | ") || !strings.Contains(out, "devopsy-shop  project shop") {
			t.Errorf("%s: the list (%d):\n%s", name, code, out)
		}
	}
}

// A project user added for a project the deploy user released here takes over the uid claims
// those releases left, which its removal later lists as its own: add says so, naming them and
// that the deploy user's directories stay; with none, nothing.
func TestProjectUsersAddSaysWhatItTakesOver(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	sayTakenOver(report.New(&out, false, 0), "devopsy-shop", "shop", "/srv/shop", nil)
	if out.Len() != 0 {
		t.Errorf("no claims, said %q", out.String())
	}
	claims := []uids.Claim{{Owner: uids.Owner{Project: "shop", Env: "staging"}, UID: 2034896422}, {Owner: uids.Owner{Project: "shop"}, UID: 1901975403}}
	sayTakenOver(report.New(&out, false, 0), "devopsy-shop", "shop", "/srv/shop", claims)
	want := "devopsy: devopsy-shop takes over the uid claims the deploy user's releases of shop left here: env:shop:staging (2034896422), project:shop (1901975403)\n" +
		"devopsy: | their directories stay the deploy user's, in /srv/shop, until --destroy of each environment, from its checkout, removes them\n"
	if out.String() != want {
		t.Errorf("said %q, want %q", out.String(), want)
	}
}

// --project-users add's firewall load that the root run failed and said itself (exit
// remote.RootSaid) is said once: the error back is the outcome alone (saidAbove), never the
// run's exit said as a second error.
func TestProjectUsersAddSaysAFailedFirewallOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Docker with the util image, made today, whose root run says its failure and exits so.
	docker := filepath.Join(dir, "docker")
	write(t, docker, "#!/bin/sh\ncase \"$1\" in\n  image) echo \"sha256:1 $(date -u +%Y-%m-%dT%H:%M:%SZ)\" ;;\n  run) echo 'devopsy: error: devopsy-firewall.service did not load devopsy'\"'\"'s firewall' >&2; exit "+fmt.Sprint(remote.RootSaid)+" ;;\nesac\n", 0o755)
	run := firewallRun(remote.FirewallInstall(true), true)
	run.Docker, run.Stderr = docker, new(bytes.Buffer)
	_, err := doorFirewallLoad(run)
	if !errors.As(err, new(saidAbove)) {
		t.Errorf("a load the run said failed came back as %v, said again as an error", err)
	}
}

// userOp decides once what an add's, a removal's or a destroy's error means: before the first
// change with its kind's words of what did not happen, after it with again's detail and fixes,
// told whether it was an interrupt (exit 130) and whether the record says a mark holds the
// user, and an error the body said itself with the exit it gave.
//
// Not parallel: it sets DEVOPSY_HOME, the host's root (t.Setenv) and report's default.
func TestUserOpDecidesOnce(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	t.Setenv(remote.HostRootEnv, t.TempDir())
	old := report.Default()
	defer report.SetDefault(old)
	var said strings.Builder
	report.SetDefault(report.New(&said, false, 0))
	var told []bool
	again := func(interrupted, holds bool) (string, []report.Remedy) {
		told = []bool{interrupted, holds}
		return "held", []report.Remedy{report.Fix("run it again")}
	}
	for _, c := range []struct {
		name, kind, nothing string
		act                 func(*goOp) (int, error)
		code                int
		says                string
		told                []bool
	}{
		{"an add before its first change", activity.KindProjectUserAdd, "no project user made", func(*goOp) (int, error) { return 0, errors.New("the root did not read") },
			1, "devopsy: error: the root did not read: no project user made\n", nil},
		{"a removal interrupted past its marks", activity.KindProjectUserRemove, "nothing removed", func(op *goOp) (int, error) {
			op.wentPart(activity.PartMarks, "keys")
			return 0, errInterrupted
		}, 130, "devopsy: error: interrupted\ndevopsy: | held\ndevopsy: | to fix it:\ndevopsy: | run it again\n", []bool{true, true}},
		{"a removal failed once its marks were cleared", activity.KindProjectUserRemove, "nothing removed", func(op *goOp) (int, error) {
			op.wentPart(activity.PartMarks, "keys")
			op.wentPart(activity.PartMarksCleared, "kept")
			return 0, errors.New("the list did not write")
		}, 1, "devopsy: error: the list did not write\ndevopsy: | held\ndevopsy: | to fix it:\ndevopsy: | run it again\n", []bool{false, false}},
		{"a failure said by the body", activity.KindProjectUserDestroy, "nothing removed", func(op *goOp) (int, error) {
			op.changed = true
			return 1, errSaid
		}, 1, "", nil},
	} {
		said.Reset()
		told = nil
		code := userOp(c.kind, "shop", c.nothing, again, func(_ context.Context, op *goOp) (int, error) { return c.act(op) })
		if code != c.code || said.String() != c.says || !slices.Equal(told, c.told) {
			t.Errorf("%s: exit %d, again told %v, said:\n%s", c.name, code, told, said.String())
		}
	}
}
