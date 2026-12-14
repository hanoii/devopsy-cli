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
