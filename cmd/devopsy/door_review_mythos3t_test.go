package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/door"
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
