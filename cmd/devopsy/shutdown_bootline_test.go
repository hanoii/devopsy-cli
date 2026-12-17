package main

import (
	"context"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/shutdown"
)

// Review round 2 (Opus), a bug: a start that read a record writes no boot line when Docker
// does not answer or when a shutdown cuts it, though docs/servers.md says each run writes one
// and internals/server-setup.md that a run ends on SIGTERM with its line written first. The
// activity log then shows a shutdown's line and nothing after it, the same as a server whose
// boot unit never ran, while the stop writes a refused line for each of its refusals.
//
// A start that found a record says how it ended in the activity log, whatever ended it.
func TestShutdownStartWritesItsLineHoweverItEnds(t *testing.T) {
	t.Parallel()
	t.Run("Docker not answering", func(t *testing.T) {
		t.Parallel()
		f := shutdownServer()
		s, _, lines := shutdownSetup(t, f)
		s.stop(context.Background())
		f.notHere = true
		s.start(context.Background())
		if len(*lines) != 2 || (*lines)[1].Kind != activity.KindBoot || (*lines)[1].Result == activity.ResultOK {
			t.Errorf("the start with Docker not answering wrote no boot line that says so: %+v", *lines)
		}
	})
	t.Run("cut", func(t *testing.T) {
		t.Parallel()
		f := shutdownServer()
		s, _, lines := shutdownSetup(t, f)
		s.stop(context.Background())
		hold := "compose -p app-prod start -- app database"
		f.mu.Lock()
		f.hold = map[string]chan struct{}{hold: make(chan struct{})}
		f.mu.Unlock()
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			awaitEvent(f, "begin "+hold, startWait)
			cancel()
		}()
		s.start(ctx)
		cancel()
		if len(*lines) != 2 || (*lines)[1].Kind != activity.KindBoot || (*lines)[1].Result == activity.ResultOK {
			t.Errorf("the start a shutdown cut wrote no boot line that says so: %+v", *lines)
		}
	})
}

// Review round 2 (Opus), a bug: the start passes a project's service names to compose after
// "start" with no "--", and compose takes a name as a flag: a service named --dry-run (a
// valid compose name, ^[a-zA-Z0-9._-]+$, and one the door lets a project user's file hold)
// makes "compose -p <name> start --dry-run web" a dry run, which exits 0 and starts nothing.
// Seen with Docker 29 and Compose 5.5: the project stays down, the fallback by ids never
// runs since compose said it went through, the record keeps its containers, and W0017 stays
// until the project starts by other means, every start in between (each start of Docker,
// --server-setup, --upgrade) a dry run again. --wait and --wait-timeout <n> are flags there too.
//
// A start hands compose its service names after "--", so none is read as a flag.
func TestShutdownStartServicesNeverFlags(t *testing.T) {
	t.Parallel()
	f := &fakeShutdownDocker{cs: []*shutdown.Container{
		sc("a1", "shop-prod", "--dry-run", "unless-stopped"),
		sc("a2", "shop-prod", "web", "unless-stopped"),
	}}
	s, _, _ := shutdownSetup(t, f)
	s.stop(context.Background())
	f.mu.Lock()
	f.events = nil
	f.mu.Unlock()
	s.start(context.Background())
	for _, e := range f.events {
		what, ok := strings.CutPrefix(e, "begin compose -p shop-prod start ")
		if !ok {
			continue
		}
		if args := strings.Fields(what); len(args) == 0 || args[0] != "--" {
			t.Errorf("the service names reach compose where it reads flags: %q", e)
		}
	}
}
