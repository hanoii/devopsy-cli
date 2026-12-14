package main

import "testing"

// Bug (review round 4): a restore across targets says the snapshot's source by the address
// its devopsy-target.env carries, while it tells another target by that file's project,
// instance and environment. An imported snapshot's file is anyone's (and a config's env: may
// set DEVOPSY_TARGET itself), so an address that does not name the file's own environment
// makes the line contradict itself: "snapshot 7 was taken of @vm1:prod, not of @vm1:prod",
// the same words the round 3 fix took away for another project.
func TestSnapshotSourceSaidNeverTheSameOnBothSides(t *testing.T) {
	t.Parallel()
	place := func(env, target string) string {
		return "DEVOPSY_PROJECT='shop'\nDEVOPSY_INSTANCE=''\nDEVOPSY_ENVIRONMENT='" + env + "'\nDEVOPSY_TARGET='" + target + "'\n"
	}
	from := snapshotSource(place("staging", "vm1:prod"), place("prod", "vm1:prod"))
	if !from.other {
		t.Fatalf("a snapshot of staging restored into prod: not told as another target")
	}
	source, here := placeSaid(from.source), placeSaid(from.here)
	if source == here {
		t.Errorf("the source and the target said alike: %q", from.said("7"))
	}
}
