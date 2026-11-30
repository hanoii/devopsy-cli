package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// Review round 3 (mythos3t), a bug: the entries request (bindEntries on a file not yet checked,
// its paths the project user's own answers) makes whatever name the file binds of its mnt, one
// that is no door.Word included, so a project user has the door make an entry under the prefix
// of the names entries are made under (entryTempPrefix), which makeEntry's comment and
// internals/door.md say no entry, bind or request ever names. The next make then takes it for
// what a door gone left and removes it (sweepEntryTemps), with whatever its user wrote in it.
// No start binds such a name (Policy.MntPath takes a Word only), so the door makes there an
// entry nothing can use.
//
// Not parallel: it sets PATH.
func TestDoorEntriesMakeNoNameUnderTheTemporaryPrefix(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "setfacl"), "#!/bin/sh\nexit 0\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: t.TempDir()}}
	name := "shop-prod"
	mnt := side.policy.Mnt(name)
	// pid 1 is never a door's: a name the sweep takes for a leftover.
	planted := filepath.Join(mnt, entryTempPrefix+"1-planted")
	binds := func(source string) map[string]any {
		return map[string]any{"name": name, "services": map[string]any{"web": map[string]any{"volumes": []any{
			map[string]any{"type": "bind", "source": source, "target": "/data"},
		}}}}
	}
	same := func(p string) (string, error) { return p, nil }
	if err := side.bindEntries(binds(planted), name, same); err != nil {
		t.Fatal(err)
	}
	if !fileExists(planted) {
		// Fixed: the door makes no entry of a name no start can bind.
		return
	}
	t.Errorf("the entries request made %s, a name under the prefix kept for entries being made", filepath.Base(planted))
	// What its user then writes there goes with the next entry made beside it.
	kept := filepath.Join(planted, "kept")
	if err := os.WriteFile(kept, []byte("data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := side.bindEntries(binds(filepath.Join(mnt, "data")), name, same); err != nil {
		t.Fatal(err)
	}
	if !fileExists(kept) {
		t.Errorf("the next make removed %s with what its user wrote in it", filepath.Base(planted))
	}
}

// Review round 3 (mythos3t), a bug: a release root that does not read (a missing one, a disk not
// mounted) refuses every project user's request by W0014 since the door's policy errors go
// through refuseSettings (doorPolicy's serverProjects), and the deploy user's --project-users,
// where docs/codes.md sends the admin told that code, lists the users and exits 0 with no word
// of it: the door reads its settings, the release settings and the release root before a
// request, and the admin's two sites (sayDoorUnread, ServerInfo.DoorUnread) only what
// remote.ServerDoor reads. --server-info warns of the root with no code. On a server:
//
//	$ devopsy @prod ps                       (a project user's)
//	devopsy: error: W0014: the server's settings for project users do not read
//	devopsy: | report W0014 to the server's admin
//	$ devopsy @devopsy@vm1: --project-users  (the admin's)
//	devopsy-shop  project shop  user there  1 key  id c86f6e47ab30848d
//
// The same gap as a door: with no space: (TestProjectUsersListSaysADoorWithNoSpace), from the
// same cause: one read of what the door reads before a request would serve all three.
func TestProjectUsersListSaysAReleaseRootGone(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  root: "+filepath.Join(t.TempDir(), "gone")+"\ndoor:\n  space: "+t.TempDir()+"\n  users:\n    devopsy-shop: {project: shop}\n", 0o644)
	out, code := runDevopsy(t, t.TempDir(), []string{"DEVOPSY_HOME=" + home}, "--project-users-step", "list")
	if !strings.Contains(out, report.DoorConfigUnread.Msg()) {
		t.Errorf("the list with a release root gone says nothing of %s, the code its project users are refused with (%d):\n%s", report.DoorConfigUnread.ID, code, out)
	}
}
