package main

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/shutdown"
)

// failingShutdownDocker is fakeShutdownDocker with docker commands that fail.
type failingShutdownDocker struct {
	*fakeShutdownDocker
	fails []string
}

func newFailing(f *fakeShutdownDocker, fails ...string) failingShutdownDocker {
	return failingShutdownDocker{f, fails}
}

func (f failingShutdownDocker) run(ctx context.Context, args ...string) error {
	if slices.Contains(f.fails, strings.Join(args, " ")) {
		return errors.New("exit status 1")
	}
	return f.fakeShutdownDocker.run(ctx, args...)
}

// awaitEvent polls f's events for event for at most bound, and says whether it came.
func awaitEvent(f *fakeShutdownDocker, event string, bound time.Duration) bool {
	deadline := time.Now().Add(bound)
	for f.at(event) < 0 {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

// Review round 1, a bug: a stop with nothing to record (no container running, or only those
// whose policy is no) writes an empty record, which the start then leaves (it returns at "no
// ids" before its removal), so --server-info says W0017 for good and --server-setup never reads
// in sync, starting a boot unit that does nothing each time.
func TestShutdownStartRemovesAnEmptyRecord(t *testing.T) {
	t.Parallel()
	f := &fakeShutdownDocker{cs: []*shutdown.Container{sc("a0", "app-prod", "cron", "no")}}
	s, _, _ := shutdownSetup(t, f)
	s.stop(context.Background())
	s.start(context.Background())
	if _, err := os.Stat(s.record); !os.IsNotExist(err) {
		t.Errorf("a record of nothing left after the start (%v): W0017 for good", err)
	}
}

// Review round 1, a bug: a project's stop that fails is said as "did not start" (each's one
// warning for both ways).
func TestShutdownStopSaysAStopFailed(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	s.docker = newFailing(f, "compose -p app-prod stop")
	s.stop(context.Background())
	if !strings.Contains(out.String(), "app-prod did not stop") {
		t.Errorf("a failed stop not said as one:\n%s", out.String())
	}
}

// Review round 1, a bug: the containers of no project and the one-offs (the deploy user's
// among them) wait for the stop, and the start, of a project user's project given no priority,
// which each says is never waited for: a project user's stop_grace_period, or a start held on
// its healthchecks, holds them to the step's bound, past which they are not stopped, or not
// started and the record removed.
func TestShutdownLooseNotHeldByAProjectUser(t *testing.T) {
	t.Parallel()
	t.Run("stop", func(t *testing.T) {
		t.Parallel()
		f := shutdownServer()
		release := make(chan struct{})
		f.hold = map[string]chan struct{}{"compose -p blog-prod stop": release}
		s, _, _ := shutdownSetup(t, f)
		done := make(chan struct{})
		go func() { s.stop(context.Background()); close(done) }()
		began := awaitEvent(f, "begin stop 1c e0", 3*time.Second)
		close(release)
		<-done
		if !began {
			t.Errorf("the loose containers' stop waited for the blog's: %v", f.events)
		}
	})
	t.Run("start", func(t *testing.T) {
		t.Parallel()
		f := shutdownServer()
		s, _, lines := shutdownSetup(t, f)
		s.stop(context.Background())
		release := make(chan struct{})
		f.mu.Lock()
		f.events, f.hold = nil, map[string]chan struct{}{"compose -p blog-prod start -- web": release}
		f.mu.Unlock()
		done := make(chan struct{})
		go func() { s.start(context.Background()); close(done) }()
		began := awaitEvent(f, "begin start 1c", 3*time.Second)
		close(release)
		<-done
		if !began {
			t.Errorf("the loose containers' start waited for the blog's: %v", f.events)
		}
		if len(*lines) != 2 || (*lines)[1].Kind != activity.KindBoot {
			t.Errorf("the start's line: %+v", *lines)
		}
	})
}

// Review round 1, a bug: a start takes a project's priority from its containers that do not
// run alone, so a project whose labelled service came back with Docker (restart: always) starts
// at 0, among the apps, rather than after them as it stopped before them.
func TestShutdownStartTakesARunningContainersPriority(t *testing.T) {
	t.Parallel()
	f := &fakeShutdownDocker{cs: []*shutdown.Container{
		sc("b0", "proxy-prod", "proxy", "always", shutdown.PriorityLabel+"=100"),
		sc("b1", "proxy-prod", "sidecar", "unless-stopped"),
		sc("a1", "app-prod", "app", "unless-stopped"),
	}}
	s, _, _ := shutdownSetup(t, f)
	s.stop(context.Background())
	release := make(chan struct{})
	f.mu.Lock()
	f.cs[0].Running = true // Docker brings back an always container at its start
	f.events, f.hold = nil, map[string]chan struct{}{"compose -p app-prod start -- app": release}
	f.mu.Unlock()
	done := make(chan struct{})
	go func() { s.start(context.Background()); close(done) }()
	awaitEvent(f, "begin compose -p proxy-prod start -- sidecar", time.Second)
	close(release)
	<-done
	if ia, ip := f.at("end compose -p app-prod start -- app"), f.at("begin compose -p proxy-prod start -- sidecar"); ia < 0 || ip < 0 || ip < ia {
		t.Errorf("the proxy's project started before the apps it stopped after: %v", f.events)
	}
}

// Review round 1, a bug: a boot line with nothing started and nothing down (every recorded
// container back with Docker, or gone) ends with an empty list: "started again after the
// server's shutdown: ".
func TestShutdownBootLineWithNothingStarted(t *testing.T) {
	t.Parallel()
	k, _ := activity.KindOf(activity.KindBoot)
	if w := k.Words(activity.Line{Kind: activity.KindBoot}); strings.HasSuffix(w, ": ") {
		t.Errorf("an empty list: %q", w)
	}
}
