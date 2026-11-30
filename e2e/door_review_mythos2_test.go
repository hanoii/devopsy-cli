//go:build e2e

package e2e

import (
	"testing"
)

// Review round 2 (mythos2), a bug: a project user's sync on the same server (the door's rsync
// form, the one request that names an entry already there for the door to make) fails with
// "exit status 1" once the entry's owner changed the entry's own mode. The door now sets the
// project user's ACL on an entry it finds (makeEntry, entryACL), as the deploy user, and an
// owned entry (devopsy.mnt.owner) is its container's uid's since the owners' step: setfacl
// says nothing while the ACL is as it would write it, and fails (EPERM, the deploy user neither
// the owner nor root) once it differs, which a chmod by the owner makes it, its group bits
// being the ACL's mask (a database's chmod 700 of its data directory at each start). The sync
// is cut after its services stopped, and syncing again fails the same way. Before entryACL, an
// entry found was left as it was, and the root container's regrant gave the project user its
// rwX back after the copy.
func TestDoorSyncIntoAnEntryItsOwnerSetTheModeOf(t *testing.T) {
	dir := doorProject(t, "doormode", `services:
  web:
`+doorService+`    command: [sleep, infinity]
    volumes: [./mnt/data:/d]
    labels: {devopsy.mnt.owner: user, devopsy.data: "true", devopsy.data.version: any}
`, nil)
	must := func(what, script string) {
		t.Helper()
		if out, code := op(t, dir, script); code != 0 {
			t.Fatalf("%s (%d):\n%s", what, code, out)
		}
	}
	must("a first release", "devopsy @prod --release")
	must("a child's release, its first sync", "devopsy @dev --release")
	// The entry's owner, its container's uid, sets its own directory's mode.
	must("the owner's chmod of its entry", "devopsy @dev exec -T web chmod 700 /d")
	if out, code := op(t, dir, "devopsy @dev --sync --yes"); code != 0 {
		t.Errorf("a sync into an entry whose owner set its mode (%d):\n%s\nthe child's entries:\n%s", code, out, doorEntries(t, "doormode-dev"))
	}
}
