package main

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/shutdown"
)

// Review round 1 (Mythos), a bug: a project whose compose start fails in the start is said and
// counted as left, and the record is removed all the same. Its containers are ones the step
// stopped, which Docker's policy no longer brings back, so they stay down for good, with no
// W0017 and nothing that tries again, where a boot before the ordered shutdown started them
// whatever compose would say. Seen with Docker by hand: a dependency unhealthy at boot fails
// "compose -p <name> start <services>" (dependency failed to start, exit 1) and leaves the
// service that depends on it exited. The removal as the start ends was agreed, so the fix is a
// choice: the record kept with what is still down, or the containers started themselves when
// compose refuses.
//
// A container the stop stopped is never left down with nothing to start it again: after a
// start whose compose command failed for its project, it runs or the record still names it.
func TestShutdownStartLeavesNoneDownForGood(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, _, _ := shutdownSetup(t, f)
	s.stop(context.Background())
	s.docker = failingShutdownDocker{f, "compose -p app-prod start app database"}
	s.start(context.Background())
	record, _ := os.ReadFile(s.record)
	kept := shutdown.ParseRecord(record)
	// The app's own container, unless-stopped: its database, always, Docker starts itself.
	app, err := f.containers([]string{"a1"})
	if err != nil || len(app) != 1 {
		t.Fatalf("the app's container: %+v, %v", app, err)
	}
	if !app[0].Running && !slices.Contains(kept, "a1") {
		t.Errorf("the app's container is down after the start and no record names it (%v): nothing starts it again", kept)
	}
}
