package main

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Review round 1 (opus1), a nit: a sealed copy is extracted under umask 070 (untar), which keeps
// the others' bits as the project user's tar has them, write included: a file of the release
// made 0666, or a directory 0777, lands writable by others in <space>/sealed, where the walk of
// TestDoorSpaceIsClosedToOthers allows others to read only. GNU tar, as the door runs it.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorSealedCopyGivesOthersNoWrite(t *testing.T) {
	if out, err := exec.Command("tar", "--version").Output(); err != nil || !strings.Contains(string(out), "GNU tar") {
		t.Skip("no GNU tar")
	}
	doorFakes(t)
	root := t.TempDir()
	tree := filepath.Join(root, "tree")
	conf := filepath.Join(tree, "prod", "conf")
	if err := os.MkdirAll(filepath.Join(conf, "open"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testfile.Write(filepath.Join(conf, "app.ini"), []byte("a=b\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	for p, m := range map[string]fs.FileMode{filepath.Join(conf, "app.ini"): 0o666, filepath.Join(conf, "open"): 0o777} {
		if err := os.Chmod(p, m); err != nil {
			t.Fatal(err)
		}
	}
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(root, "space"), Tree: tree}}
	sealed, err := side.Seal(conf)
	if err != nil {
		t.Fatal(err)
	}
	_ = filepath.WalkDir(sealed, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if fi, err := d.Info(); err == nil && fi.Mode().Perm()&0o022 != 0 {
			rel, _ := filepath.Rel(sealed, p)
			t.Errorf("the sealed copy's %q is %v: writable by others or the door's group", rel, fi.Mode().Perm())
		}
		return nil
	})
}
