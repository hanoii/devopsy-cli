package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// Review opus3r, bug: goneSnapshots' refusal of a release that does not stat carries why in
// Failure.Err since 875c1a5 (on main, its one detail), and pruneGone still says it by hand
// with report.Warn(f.Msg, f.Details...), so the warning lost its reason (the Lstat error):
// "whether its release ... is gone does not read" with nothing under it.
//
// Not parallel: it sets report's default logger.
func TestPruneGoneSaysWhyAReleaseDoesNotRead(t *testing.T) {
	old := report.Default()
	defer report.SetDefault(old)
	var said strings.Builder
	report.SetDefault(report.New(&said, false, 0))
	base := t.TempDir()
	p := snapshotPaths{base: base, snaps: filepath.Join(base, "snapshots"), mirror: filepath.Join(base, "snapshots", remote.SnapshotMirror)}
	write(t, filepath.Join(p.snaps, "20261025000001", remote.SnapshotManifest), "format\t1\nkind\trelease\nrelease\t20261024000001\n", 0o600)
	// releases is a file: its entries' Lstat fails with ENOTDIR, which is not "not there".
	if err := os.WriteFile(filepath.Join(base, "releases"), []byte("not a directory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if pruneGone(p, func(id, why string) bool { return true }) {
		t.Fatal("pruned with the releases not read")
	}
	if !strings.Contains(said.String(), "not a directory") {
		t.Errorf("the warning says no reason:\n%s", said.String())
	}
}
