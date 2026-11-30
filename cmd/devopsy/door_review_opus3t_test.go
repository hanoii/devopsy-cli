package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/door"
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
