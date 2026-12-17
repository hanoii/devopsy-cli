package main

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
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
// A container the stop stopped is never left down with nothing to start it again: a project
// compose refuses to start is started container by container, as Docker's policy would have,
// and what still does not start stays in the record (W0017), the line failed naming its project.
func TestShutdownStartLeavesNoneDownForGood(t *testing.T) {
	t.Parallel()
	for name, fails := range map[string][]string{
		"compose refuses":      {"compose -p app-prod start -- app database"},
		"each container fails": {"compose -p app-prod start -- app database", "start a1 ad"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := shutdownServer()
			s, _, lines := shutdownSetup(t, f)
			s.stop(context.Background())
			s.docker = newFailing(f, fails...)
			s.start(context.Background())
			record, _ := os.ReadFile(s.record)
			kept := shutdown.ParseRecord(record)
			app, err := f.containers(context.Background(), []string{"a1"})
			if err != nil || len(app) != 1 {
				t.Fatalf("the app's container: %+v, %v", app, err)
			}
			if app[0].Running == slices.Contains(kept, "a1") {
				t.Errorf("the app's container running %v, the record %v: want it running or kept", app[0].Running, kept)
			}
			boot := (*lines)[len(*lines)-1]
			if !app[0].Running && (boot.Result != activity.ResultFailed || !slices.Contains(boot.Down, "app-prod")) {
				t.Errorf("the boot line: %+v, want failed naming app-prod", boot)
			}
		})
	}
}

// endedShutdownDocker is fakeShutdownDocker refusing a command whose context has ended, as
// exec.CommandContext does: the fake alone runs one all the same.
type endedShutdownDocker struct{ *fakeShutdownDocker }

func (f endedShutdownDocker) run(ctx context.Context, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return f.fakeShutdownDocker.run(ctx, args...)
}

// Review round 1 (Mythos), a bug: the wait between groups is bounded (settle, two minutes),
// but a group's own compose commands are not, and "compose -p <name> start <services>" waits
// itself on a dependency's health for as long as it stays starting (seen with Docker by hand: a
// healthcheck failing inside a long start_period). One project of the deploy user whose start
// waits so holds its group to the step's bound, the groups after it (the proxy, which starts
// last) are then never started, and the record is removed: every site stays down after the
// boot for one project's database, where Docker's policy alone started each whatever the
// others did.
//
// One project whose start hangs never keeps the groups after it from starting: the proxy runs
// once the start ended. The hung start is let go as soon as the proxy's began.
func TestShutdownStartNotHeldByOneProject(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, _, _ := shutdownSetup(t, f)
	s.stop(context.Background())
	hung := make(chan struct{})
	f.hold = map[string]chan struct{}{"compose -p app-prod start -- app database": hung}
	s.docker = endedShutdownDocker{f}
	s.wait, s.bound = 20*time.Millisecond, 2*time.Second
	ended := make(chan struct{})
	go func() {
		defer close(hung)
		for f.at("begin compose -p traefik-prod start -- traefik") < 0 {
			select {
			case <-ended:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	s.start(context.Background())
	close(ended)
	proxy, err := f.containers(context.Background(), []string{"7f"})
	if err != nil || len(proxy) != 1 {
		t.Fatalf("the proxy's container: %+v, %v", proxy, err)
	}
	if !proxy[0].Running {
		t.Errorf("the proxy is down after a start in which another project's start hung to the bound: %v", f.events)
	}
}
