package main

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/shutdown"
)

// endingShutdownDocker is fakeShutdownDocker where the containers of ends stop running once
// the command after went through: what its start started ends on its own (a job done, exit 0),
// or is stopped by hand while the start goes on.
type endingShutdownDocker struct {
	*fakeShutdownDocker
	after string
	ends  []string
}

func (f endingShutdownDocker) run(ctx context.Context, args ...string) error {
	err := f.fakeShutdownDocker.run(ctx, args...)
	if err == nil && strings.Join(args, " ") == f.after {
		f.mu.Lock()
		for _, c := range f.cs {
			if slices.Contains(f.ends, c.ID) {
				c.Running = false
			}
		}
		f.mu.Unlock()
	}
	return err
}

// Review round 2 (Mythos), a bug: once every start was tried, the start keeps in the record
// whatever does not run at that moment, and takes it for what it could not start. A container
// it did start and that ended since is kept all the same: one whose policy is on-failure and
// that ended on its own (exit 0, or its retries used up), which Docker's policy would not start
// again either, or a service someone stopped by hand while the start went on. The line then
// says it did not start, --server-info says W0017 (what the last shutdown stopped was not
// started again) though it was, and every start of Docker and every --server-setup, W0017's
// fix, starts it once more: a job that is done runs again each time and ends again, so the
// record never goes, and a service stopped by hand comes back. Seen with Docker 29.8.2 by
// hand: a container run with --restart on-failure that exits 0 stays exited, not running.
//
// What the start started leaves the record, whatever it does next: the record is for what the
// shutdown stopped and no start brought back.
func TestShutdownStartKeepsOnlyWhatDidNotStart(t *testing.T) {
	t.Parallel()
	f := &fakeShutdownDocker{cs: []*shutdown.Container{
		sc("a1", "app-prod", "app", "unless-stopped"),
		sc("b1", "job-prod", "job", "on-failure"),
	}}
	s, _, lines := shutdownSetup(t, f)
	s.stop(context.Background())
	// A writer the step's goroutines may write at once.
	s.log = report.New(&lockedBuffer{}, false, 0)
	s.docker = endingShutdownDocker{f, "compose -p job-prod start -- job", []string{"b1"}}
	s.start(context.Background())
	if !slices.Contains(f.events, "end compose -p job-prod start -- job") {
		t.Fatalf("the job's start did not go through: %v", f.events)
	}
	if data, err := os.ReadFile(s.record); err == nil {
		t.Errorf("the record keeps %v, started and ended since: W0017 until the container is removed, and started again at every start of Docker", shutdown.ParseRecord(data))
	}
	if boot := (*lines)[len(*lines)-1]; boot.Kind != activity.KindBoot || boot.Result != activity.ResultOK || len(boot.Down) != 0 {
		t.Errorf("the boot line: %+v, want ok with nothing down", boot)
	}
}

// Review round 2 (Mythos), a bug: the stop records the running containers once, before its
// first stop, and each project's stop comes later, after the groups above it (the tunnel's and
// the proxy's graces, a minute and more): a container of a later project that starts in between
// (a release's up or a start whose call was already on its way to Docker as the shutdown
// began) is stopped by that project's "compose stop", so Docker takes it for stopped by hand,
// and is in no record. With unless-stopped it stays down after the boot for good, with no
// W0017 and nothing to start it, where the system's kill alone would have let Docker bring it
// back.
//
// Whatever the step's own stops stop and Docker would have brought back is in the record.
func TestShutdownStopRecordsWhatStartsBeforeItsProjectsStop(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	release := make(chan struct{})
	f.hold = map[string]chan struct{}{"compose -p traefik-prod stop": release}
	s, _, _ := shutdownSetup(t, f)
	// A writer the step's goroutines, one a project, may write at once.
	s.log = report.New(&lockedBuffer{}, false, 0)
	done := make(chan struct{})
	go func() { s.stop(context.Background()); close(done) }()
	began := awaitEvent(f, "begin compose -p traefik-prod stop", startWait)
	// The proxy still stops, the apps' group not begun: a container of an app starts.
	f.mu.Lock()
	f.cs = append(f.cs, sc("a9", "app-prod", "app", "unless-stopped"))
	f.mu.Unlock()
	close(release)
	<-done
	if !began {
		t.Fatalf("the proxy's stop never began: %v", f.events)
	}
	late, err := f.containers(context.Background(), []string{"a9"})
	if err != nil || len(late) != 1 {
		t.Fatalf("the late container: %+v, %v", late, err)
	}
	data, _ := os.ReadFile(s.record)
	if kept := shutdown.ParseRecord(data); !late[0].Running && !slices.Contains(kept, "a9") {
		t.Errorf("a9 was stopped by its project's stop and is not in the record %v: nothing starts it after the boot", kept)
	}
}

// Review round 2 (Mythos), a bug: the start's wait for a group says its bound as Go writes a
// duration to the nanosecond, at every boot: "waiting for shared-prod to start, up to
// 1m59.999990417s", and at its end "did not end in 1m59.999990417s". Its bound is what is left
// of the group's two minutes when the wait begins (settle), a few microseconds short of them,
// which boundWords says in words only for whole seconds; the waits that share a bound round
// theirs to the second for their line (sharedBound.within), and this one computes its own.
//
// A wait's line says its bound in words, as every other wait's does.
func TestShutdownStartSaysItsWaitInWords(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, _, _ := shutdownSetup(t, f)
	s.stop(context.Background())
	// A writer the test reads while the step's goroutines write it.
	var out lockedBuffer
	s.log = report.New(&out, false, 0)
	release := make(chan struct{})
	f.mu.Lock()
	f.hold = map[string]chan struct{}{"compose -p shared-prod start -- db": release}
	f.mu.Unlock()
	done := make(chan struct{})
	go func() { s.start(context.Background()); close(done) }()
	for deadline := time.Now().Add(startWait); !strings.Contains(out.String(), "waiting for the start of shared-prod") && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	<-done
	words := regexp.MustCompile(`waiting for the start of shared-prod, up to (a minute|a second|[0-9]+ (minutes|seconds))\n`)
	if said := out.String(); !words.MatchString(said) {
		t.Errorf("the wait's bound, a minute here, is not said in words:\n%s", said)
	}
}

// Review round 2 (Mythos), a bug: the shutdown's and the boot's lines list in Down every
// project and container left, with no cap, where Changed keeps the first activity.MaxList and
// counts the rest: on a server of many projects a stop cut early (SIGTERM, its bound), or a
// start whose last read of Docker fails (every recorded container then counted as down), makes
// a line over activity.MaxLine, which the log refuses once its words and Changed are cut. The
// line is lost, and the count of lines not taken raises W0016 (the activity log does not take
// devopsy's lines) on a log that works.
//
// A stop's line fits the log however many projects it left.
func TestShutdownLineFitsTheLogWhateverItLeft(t *testing.T) {
	t.Parallel()
	f := &fakeShutdownDocker{}
	for i := range 300 {
		f.cs = append(f.cs, sc(fmt.Sprintf("%012x", i), fmt.Sprintf("project-%03d-prod", i), "web", "unless-stopped"))
	}
	s, _, lines := shutdownSetup(t, f)
	// A writer the step's goroutines, one a project, may write at once.
	s.log = report.New(&lockedBuffer{}, false, 0)
	s.docker = endedShutdownDocker{f}
	// Cut as it begins: every project is left for the system to kill.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.stop(ctx)
	if len(*lines) != 1 || len((*lines)[0].Down)+(*lines)[0].DownMore+len((*lines)[0].Changed)+(*lines)[0].More != 300 {
		t.Fatalf("the stop's line: %+v, want the 300 projects left", *lines)
	}
	if _, err := activity.Encode((*lines)[0], time.Now(), activity.MaxLine); err != nil {
		t.Errorf("the log refuses the stop's line: %v", err)
	}
}
