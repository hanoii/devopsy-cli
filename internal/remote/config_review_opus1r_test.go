package remote

import (
	"path/filepath"
	"slices"
	"testing"
)

// Review round 1 (opus1r), bug: fd25f90 dropped origins' snapshots.manual.enabled and
// snapshots.manual.keep as entries nothing reads, but KeepsOff reads them by a key it builds
// ("snapshots." + "manual" + ".keep"): an environment whose own config sets a manual keep while
// defaults: turn manual snapshots off is no longer one of KeepsOff, which its doc says lists
// manual first.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv).
func TestReviewOpus1rKeepsOffManual(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	dir := t.TempDir()
	write(t, filepath.Join(dir, ConfigFile), `
project: app
defaults:
  snapshots:
    manual: false
environments:
  prod:
    snapshots:
      manual: {keep: 5}
`)
	tg, err := LoadTarget(dir, "vm1:prod", nil)
	if err != nil {
		t.Fatal(err)
	}
	if tg.SnapshotsManual.Enabled {
		t.Fatalf("manual snapshots on: %+v", tg.SnapshotsManual)
	}
	if !slices.Contains(tg.KeepsOff(), KeepOff{"manual", 5}) {
		t.Errorf("KeepsOff %+v, want manual's keep 5 among them (origins: %v)", tg.KeepsOff(), tg.From)
	}
}
