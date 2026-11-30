package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/door"
)

// Review round 1 (mythos1), a bug: an entry the door made but was cut before it gave the
// project user its ACL (makeEntry's Mkdir, or its exclusive create, then setfacl) is taken as
// made by every later request, which returns at "exists" and never sets the ACL, so the project
// user cannot write in its own entry until an admin runs setfacl by hand. The cut reaches the
// door mid-ask since an ask's sudo runs in the caller's process group (doorAnswered): a Ctrl-C,
// the session's watcher or the ask's bound now end the door of `entries` and `entry` wherever
// it is, where it ran on to its end in a group of its own. An entry found there must get its
// ACL again, or a cut must leave none.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorEntryCutBeforeItsACLGetsItAgain(t *testing.T) {
	acl, _ := doorFakes(t)
	space := t.TempDir()
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space}}
	for _, c := range []struct {
		name string
		file bool
	}{{"dir", false}, {"file", true}} {
		entry := filepath.Join(space, c.name)
		// What a door ended between making the entry and its setfacl leaves.
		if c.file {
			if err := os.WriteFile(entry, nil, 0o664); err != nil {
				t.Fatal(err)
			}
		} else if err := os.Mkdir(entry, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := side.makeEntry(entry, c.file); err != nil {
			t.Fatal(err)
		}
		log, _ := os.ReadFile(acl)
		if !strings.Contains(string(log), entry) {
			t.Errorf("an entry (%s) left with no ACL by a cut door got none from the next request: setfacl ran for %q", c.name, log)
		}
	}
}
