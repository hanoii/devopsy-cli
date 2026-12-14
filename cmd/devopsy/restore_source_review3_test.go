package main

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Bug (review round 3, open): a restore says a snapshot taken of another target by both
// resolved addresses, and an address names no project. A snapshot of another project's
// environment of the same name on the same server (a project renamed, its snapshot exported
// and imported into the new name's environment) is another target, so the line is said, and
// it names one address twice: "snapshot <id> was taken of @vm1:prod, not of @vm1:prod".
func TestRestoreSaysAnotherProjectsSnapshotApart(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	// The snapshot as one of project store's prod would be, imported here.
	file := filepath.Join(s.root, "shop", "prod", "snapshots", m[1], remote.TargetEnvFile)
	text := readString(file)
	if !strings.Contains(text, "DEVOPSY_PROJECT='shop'\n") {
		t.Fatalf("the snapshot's %s names no project:\n%s", remote.TargetEnvFile, text)
	}
	write(t, file, strings.Replace(text, "DEVOPSY_PROJECT='shop'\n", "DEVOPSY_PROJECT='store'\n", 1), 0o644)
	out, _ = s.run(nil, "@prod", "--snapshots", "restore", m[1])
	said := regexp.MustCompile(`snapshot ` + m[1] + ` was taken of (.*), not of (.*)\n`).FindStringSubmatch(out)
	if said == nil {
		t.Fatalf("another project's snapshot, its source not said:\n%s", out)
	}
	if said[1] == said[2] {
		t.Errorf("another project's snapshot, its source said as the target restoring it, %s:\n%s", said[1], out)
	}
}

// Bug (review round 3, open): a full restore names the keys of inherit.env that differ, of
// those the release it makes takes (envDiffers), by the environment the snapshot's own
// devopsy-target.env names (remote.ReleaseInherits on the snapshot's code), never by the
// target restoring it, whose release the restore makes (its DEVOPSY_ENVIRONMENT is the current
// release's, and its loader reads inherit: for that one). A snapshot of solo, which has no
// parent and takes nothing, restored into dev, which takes PW from prod, says nothing of PW,
// though the restored dev reads its own inherited PW over data made without it.
func TestRestoreAcrossTargetsSaysInheritedDiffersByTheTargetRestoring(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [PW]}\n  dev: {parent: prod}\n  solo: {}\n", 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "PW=old\n", 0o600)
	for _, env := range []string{"@dev", "@solo"} {
		if out, code := s.run(nil, env, "--release"); code != 0 {
			t.Fatalf("%s (%d):\n%s", env, code, out)
		}
	}
	if got := readString(filepath.Join(s.root, "shop", "dev", "shared", remote.InheritFile)); got != "PW='old'\n" {
		t.Fatalf("dev's inherit.env: %q", got)
	}
	out, code := s.run(nil, "@solo", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	exported, errs, code := s.runIO(nil, nil, "@solo", "--snapshots", "export", m[1])
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	_, errs, code = s.runIO(nil, exported, "@dev", "--snapshots", "import")
	im := regexp.MustCompile(`imported snapshot ` + m[1] + ` as ([0-9]{14})`).FindStringSubmatch(errs)
	if code != 0 || im == nil {
		t.Fatalf("import into dev (%d):\n%s", code, errs)
	}
	out, _ = s.run(nil, "@dev", "--snapshots", "restore", im[1])
	if !strings.Contains(out, "devopsy: warning: the snapshot's shared/inherit.env differs from the environment's in PW: kept as it is\n") {
		t.Errorf("a restore into dev of solo's snapshot, dev's inherited PW not said to differ:\n%s", out)
	}
}
