package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Review 2 (Opus), a bug: --server-info says nothing for W0016 where the door's turns' directory
// was never made, while every start of a project user is refused with W0016 for want of it. On a
// server whose doors never took a turn (or whose project users are all new), a disk with no block
// or inode left keeps take's MkdirAll of door/activity/<id> from going through: the fact is a
// lineUnwritten (a start refused, decided 104), its sign never made (its directory is missing
// too), and doorTurnsRead returns at once on the missing directory, before DoorTakesFiles' probe.
// The admin told W0016 finds nothing under it in --server-info. Here the door's directory takes
// no file by its mode, as a full disk would refuse it. The fix at the cause: probe the nearest
// directory there is (the door's own) when the turns' directory is missing.
func TestReview2OpusServerInfoSaysW0016BeforeAnyTurn(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root writes past a directory's mode")
	}
	doorDir := filepath.Join(t.TempDir(), "door")
	if err := os.MkdirAll(doorDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(doorDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(doorDir, 0o700) })
	log := filepath.Join(t.TempDir(), "activity.log")
	write(t, log, "", 0o600)
	w := newDoorLines(activity.Log{Path: log, Unwritten: log + ".unwritten", Max: activity.MaxDoorLine}, "devopsy-shop", "shop", testProjectID, testOp, "up",
		doorTurns{dir: filepath.Join(doorDir, "activity", testProjectID), caps: activity.DoorCapsOf(0)})
	_, err := w.fact(activity.Line{Kind: activity.KindCompose, Phase: activity.PhaseExec, Env: "shop/prod", Verb: "up"})
	if !errors.As(err, new(lineUnwritten)) {
		t.Fatalf("the door's fact with no turns' directory to make: %v, want a line unwritten (a start refused with W0016)", err)
	}
	if _, _, refused := doorTurnsRead(nil, doorDir); refused == "" {
		t.Error("--server-info says nothing of the directory that refused the door's line")
	}
}
