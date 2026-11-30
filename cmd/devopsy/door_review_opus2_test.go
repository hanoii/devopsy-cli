package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/door"
)

// Review round 2 (opus2): each test here fails while its bug is there.

// Bug: an environment an older door made keeps its mnt and entries open to the door's group:
// the `mnt` request comes only while shared/mnt is missing (runMntReady), and each start's
// entries skips an entry there already (bindEntries), so neither closedDir nor acl runs on
// them again. Seen on a server: mnt (0755), mnt/shop-prod (ACL group::r-x) and its data entry
// (group::r-x, default:group::r-x) stayed so after a release by this branch's door.
//
// Not parallel: it sets PATH (doorFakes).
func TestReviewOpus2DoorTightensAnExistingMnt(t *testing.T) {
	acl, _ := doorFakes(t)
	space := t.TempDir()
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space}}
	mnt := side.policy.Mnt("shop-prod")
	entry := filepath.Join(mnt, "data")
	if err := os.MkdirAll(entry, 0o700); err != nil {
		t.Fatal(err)
	}
	for dir, mode := range map[string]fs.FileMode{filepath.Join(space, "mnt"): 0o755, mnt: 0o750, entry: 0o775} {
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	file := map[string]any{"name": "shop-prod", "services": map[string]any{"web": map[string]any{"volumes": []any{
		map[string]any{"type": "bind", "source": entry, "target": "/data"}}}}}
	if code := side.entries(file); code != 0 {
		t.Fatalf("entries: exit %d", code)
	}
	calls, _ := os.ReadFile(acl)
	for _, p := range []string{filepath.Join(space, "mnt"), mnt, entry} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		closed := fi.Mode().Perm()&0o070 == 0
		for _, line := range strings.Split(string(calls), "\n") {
			closed = closed || strings.Contains(line, "g::-") && strings.HasSuffix(line, " "+p)
		}
		if !closed {
			rel, _ := filepath.Rel(space, p)
			t.Errorf("%s stays open to the door's group: %v, setfacl calls:\n%s", rel, fi.Mode().Perm(), calls)
		}
	}
}
