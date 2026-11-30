package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/door"
)

// BUG (review, mythos3): what an older door made with its group's bits is closed at each
// request that reaches it, and no request of a release reaches an environment's mnt once it is
// there: its client asks the door for mnt only while shared/mnt is missing (runMntReady), and
// entries closes mnt/<compose name> only before making an entry that is missing (bindEntries).
// An environment released before the fix keeps its mnt/<compose name> as the older door made
// it, 0750 with group::r-x in its ACL (the directory another project read through with the
// door's group), and <space>/mnt its 0755, release after release. Seen on a server: a door
// made by main's devopsy, then a docker ps and a whole release through this branch's left both
// as they were, while sealed/ and its copies were closed.
//
// Not parallel: it sets PATH (doorFakes).
func TestReviewMythos3DoorClosesAnEnvironmentsMntAlreadyThere(t *testing.T) {
	doorFakes(t)
	root := t.TempDir()
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(root, "space"), Tree: filepath.Join(root, "tree")}}
	mnt := side.policy.Mnt("shop-prod")
	entry := filepath.Join(mnt, "data")
	if err := os.MkdirAll(entry, 0o755); err != nil {
		t.Fatal(err)
	}
	// As an older door left them.
	for dir, mode := range map[string]os.FileMode{filepath.Dir(mnt): 0o755, mnt: 0o750} {
		defer os.Chmod(dir, 0o700)
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	// What a release asks of the door for its binds, the environment's shared/mnt linked
	// already and its entry there.
	if code := side.entries(map[string]any{
		"name": "shop-prod",
		"services": map[string]any{"store": map[string]any{"volumes": []any{
			map[string]any{"type": "bind", "source": entry, "target": "/data"},
		}}},
	}); code != 0 {
		t.Fatalf("entries: exit %d", code)
	}
	for _, dir := range []string{filepath.Dir(mnt), mnt} {
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm()&0o072 != 0 {
			rel, _ := filepath.Rel(side.policy.Space, dir)
			t.Errorf("%s stays %v (%v)", rel, fi.Mode().Perm(), err)
		}
	}
}
