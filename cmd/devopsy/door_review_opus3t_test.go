package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// Review round 3 (opus3t), a bug: makeEntry's directory path drops its setfacl's error. In
// `if err := os.Chmod(tmp, 0o755); err == nil { err = s.acl(tmp, "rwX", true) }` the err the
// ACL's failure lands in is the if's own, shadowing the one MkdirTemp set, so the rename goes on
// and the entry appears at its name with no ACL for its project user, the very case making it
// under a temporary name is for. TestDoorEntryIsMadeWholeBeforeItsName misses it: its setfacl
// fails first at bindEntries' closedDir of the mnt, before makeEntry runs. A file entry, whose
// ACL error is returned, is checked beside it.
//
// Not parallel: it sets PATH.
func TestDoorEntryWhoseACLFailedIsNotPlaced(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "setfacl"), "#!/bin/sh\necho 'setfacl: refused' >&2\nexit 1\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	space := t.TempDir()
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space}}
	for _, c := range []struct {
		name string
		file bool
	}{{"data", false}, {"app.ini", true}} {
		entry := filepath.Join(space, c.name)
		err := side.makeEntry(entry, c.file)
		left, _ := filepath.Glob(filepath.Join(space, entryTempPrefix+"*"))
		if err == nil || !strings.Contains(err.Error(), "setfacl: refused") || fileExists(entry) || len(left) != 0 {
			t.Errorf("%s (file %v) whose setfacl failed: error %v, placed at its name %v, left %v", c.name, c.file, err, fileExists(entry), left)
		}
	}
}

// Review round 3 (opus3t), a bug: a door: with users and no space: refuses every project user's
// request with W0014 (DoorSettingsOf, since 600b89b), whose fix sends the admin to its
// --project-users, "which says what in the config does not read"; but --project-users reads the
// door through ServerDoor, which takes a missing space: as fine, and lists the users with no word
// of it, as --server-info shows no door at all (doorFacts, nil without a space) and no
// DoorUnread. internals/door.md says the deploy user's --project-users and --server-info say the
// same code with the error.
func TestProjectUsersListSaysADoorWithNoSpace(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  root: "+t.TempDir()+"\ndoor:\n  users:\n    devopsy-shop: {project: shop}\n", 0o644)
	out, code := runDevopsy(t, t.TempDir(), []string{"DEVOPSY_HOME=" + home, "PATH=" + fakeBin(t) + ":/usr/bin:/bin"}, "--project-users-step", "list")
	if code == 0 || !strings.Contains(out, report.DoorConfigUnread.Msg()) {
		t.Errorf("list of a door with no space: (%d), which refuses every project user with %s:\n%s", code, report.DoorConfigUnread.ID, out)
	}
}
