package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Bug (review round 2, mythos2i): a full restore brings the snapshot's code back, so what the
// loader takes of inherit.env after it is what the snapshot's release takes, not the current
// one's. envDiffers names only the keys the current release takes, so a key the snapshot's
// release takes and the current one does not goes unsaid, though the restored release will
// read the environment's value of it over data made under the snapshot's. Before the keys
// were limited, the difference was said.
func TestFullRestoreSaysInheritedDiffersByTheCodeItBringsBack(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	config := filepath.Join(s.dot, "config.yaml")
	takes := "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [PW]}\n  dev: {parent: prod}\n"
	write(t, config, takes, 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "PW=old\n", 0o600)
	inherited := filepath.Join(s.root, "shop", "dev", "shared", remote.InheritFile)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 || readString(inherited) != "PW='old'\n" {
		t.Fatalf("dev (%d): %q\n%s", code, readString(inherited), out)
	}
	out, code := s.run(nil, "@dev", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	// dev's next release takes nothing from its parent; the snapshot's still takes PW.
	write(t, config, strings.Replace(takes, "{inherit: [PW]}", "{}", 1), 0o644)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev's second release (%d):\n%s", code, out)
	}
	write(t, inherited, "PW='new'\n", 0o600)
	// A full restore, refused at its question: the difference is said before it.
	out, _ = s.run(nil, "@dev", "--snapshots", "restore", m[1])
	if !strings.Contains(out, "the snapshot's shared/inherit.env differs from the environment's in PW") {
		t.Errorf("a full restore whose code takes PW again, its value another now, says nothing of it:\n%s", out)
	}
}
