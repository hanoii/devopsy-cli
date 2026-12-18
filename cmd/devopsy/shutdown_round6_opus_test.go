package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/shutdown"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Review round 6 (Opus), a bug: the start reads each environment's release lock once, never
// waiting (envCut), and takes whoever holds it at that instant for an operation under way: the
// project stays down and in the record until the next start of Docker or --server-setup.
// --server-setup restarting Docker holds every deploy-user environment's lock (holdServer) from
// before the restart to the end of its run, and the boot unit runs at that restart (WantedBy=,
// PartOf=): with a record there (W0017, whose fix is that setup), every deploy-user project it
// holds stays down again, the apply's own queued start merging into the one under way. Under a
// closed gate no operation begins at all, so a hold found there is never one: a release's
// script checking the gate (releaseLock), a --status or pre-upload probe (LockBusy), the hold
// of --reboot or of a setup's restart.
//
// Here the record a start left keeps app-prod's and whoami-prod's containers (W0017, the gate
// open), and a setup's hold of their locks, taken before Docker's restart, ends a second after
// the start began: both projects must start, not stay down.
func TestShutdownStartNotKeptDownByAHoldThatEnds(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{"app-prod": "", "whoami-prod": ""})
	s.bases = func() (map[string]string, error) { return bases, nil }
	down := []string{"a1", "ad", "e1"}
	for _, c := range f.cs {
		if slices.Contains(down, c.ID) {
			c.Running = false
		}
	}
	if err := testfile.Write(s.record, shutdown.RecordText(down), 0o600); err != nil {
		t.Fatal(err)
	}
	var held []*pathlock.Lock
	for _, name := range []string{"app-prod", "whoami-prod"} {
		l, err := pathlock.Take(filepath.Join(bases[name], ".lock"), name, syscall.LOCK_EX, nil)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, l)
	}
	var once sync.Once
	letGo := func() {
		once.Do(func() {
			for _, l := range held {
				l.Close()
			}
		})
	}
	// The setup's run ends: its hold goes.
	timer := time.AfterFunc(time.Second, letGo)
	defer func() { timer.Stop(); letGo() }()
	s.start(context.Background())
	for _, id := range down {
		if c, _ := f.containers(context.Background(), []string{id}); len(c) != 1 || !c[0].Running {
			data, _ := os.ReadFile(s.record)
			t.Errorf("%s still down after the start, a hold that ended a second in taken for an operation under way: the record %v, %v\n%s", id, shutdown.ParseRecord(data), f.events, out.String())
		}
	}
}

// Review round 6 (Opus), a bug: the stop drops from an earlier record what belongs to a deploy
// user's environment holding a cut (settledEarlier), on the ground that a start kept it and
// opened the gate, and an operation run there since left it for its settling. A start cut
// before it opened the gate (a reboot, a power cut, Docker's restart while it starts) leaves the
// record whole and the gate closed and marked all along: no operation ran since, the cut is the
// one from before the first shutdown, and that start would have started the project by id. The
// stop of the shutdown that cut it drops the project's containers all the same, so after the
// boot the project stays down, out of the record, with no W0017 and no line of the start, though
// it ran before both shutdowns: an environment with a cut activation, which starts by id at
// every boot, stays down for good after one boot cut short.
//
// Here app-prod holds a cut activation from before the first shutdown; the start after it is
// cut while it starts app-prod; at the start after the next shutdown, app-prod must start by id
// as that first start would have.
func TestShutdownStopKeepsAnEarlierRecordTheGateHeld(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{"app-prod": "", "traefik-prod": ""})
	app := bases["app-prod"]
	if err := os.MkdirAll(filepath.Join(app, "releases", "r1", remote.CodeDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("releases", "r1", remote.CodeDir), filepath.Join(app, "current")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(app, remote.ActivatingFile), "r1\tx\n", 0o600)
	if kind, err := cutKind(app); err != nil || kind != cutRelease {
		t.Fatalf("app-prod's cut: %q, %v", kind, err)
	}
	s.bases = func() (map[string]string, error) { return bases, nil }
	s.stop(context.Background())
	if !gateMarked(s.gate) {
		t.Fatalf("the first stop left the gate unmarked\n%s", out.String())
	}
	// The start after the boot, cut while it starts app-prod by id.
	hung := make(chan struct{})
	defer close(hung)
	f.mu.Lock()
	f.hold = map[string]chan struct{}{"start a1 ad": hung}
	f.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		awaitEvent(f, "begin start a1 ad", startWait)
		cancel()
	}()
	s.start(ctx)
	data, _ := os.ReadFile(s.record)
	if kept := shutdown.ParseRecord(data); !slices.Contains(kept, "a1") || !gateMarked(s.gate) {
		t.Fatalf("the cut start: the record %v, the gate marked %v: want the record whole and the gate as the stop left it\n%s", kept, gateMarked(s.gate), out.String())
	}
	f.mu.Lock()
	f.hold, f.events = nil, nil
	f.mu.Unlock()
	// The shutdown that cut it, and the start after its boot.
	s.stop(context.Background())
	s.start(context.Background())
	if f.at("begin start a1 ad") < 0 {
		data, _ := os.ReadFile(s.record)
		t.Errorf("app-prod, running before both shutdowns, its cut from before the first, never started: the record %v, %v\n%s", shutdown.ParseRecord(data), f.events, out.String())
	}
}

// Review round 6 (Opus), a bug: the stop marks the gate (markGate) whenever it closed it, the
// mark saying its record holds only what ran with every operation ended, though it waits only
// for the environments it read: where the deploy user's environments were not all read (a
// directory that does not read, a disk not mounted), it says one not read is not waited for,
// and marks the gate all the same. An operation under way there (a sync into it, waiting on its
// push before it stops the database) is cut by the shutdown after the record took its database
// as running; at the start, the environments read whole, the marked gate takes that cut for one
// from before the shutdown and starts the database by id on half a copy.
//
// Here app-prod is not read at the stop, a sync into it is cut during the shutdown, and the
// start reads every environment: ad, the database, must not start.
func TestShutdownGateNotMarkedOverEnvironmentsNotRead(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{"app-prod": "", "traefik-prod": ""})
	s.bases = func() (map[string]string, error) {
		return map[string]string{"traefik-prod": bases["traefik-prod"]}, errors.New(bases["app-prod"] + ": permission denied")
	}
	s.stop(context.Background())
	// The sync into app-prod, under way and not waited for, is cut by the shutdown.
	write(t, filepath.Join(bases["app-prod"], remote.SyncIncompleteFile), "2026-01-01T00:00:00Z\tcopy\tvm1:prod\n", 0o600)
	s.bases = func() (map[string]string, error) { return bases, nil }
	f.events = nil
	s.start(context.Background())
	if slices.ContainsFunc(f.events, func(e string) bool {
		w := strings.Fields(e)
		return len(w) > 2 && w[0] == "begin" && w[1] == "start" && slices.Contains(w[2:], "ad")
	}) {
		t.Errorf("app-prod's database started by id on the half copy of a sync the stop did not wait for, the gate marked: %v\n%s", f.events, out.String())
	}
}

// Review round 6 (Opus), a bug: the start opens the gate once the deploy user's projects
// started, though a project user's cut may not be read yet: its read (the user's tree listed,
// then --door-read cut, each through sudo) runs beside the deploy user's starts, and nothing
// orders it before the gate. That user's release waiting for the gate then takes its lock, the
// read finds it held (envCut) and the project stays down and in the record: W0017 with no start
// under way, the project down unless the change under way starts it. TestShutdownGateE2E has
// this race (the project user's release waits for the gate while its project's cut is read).
//
// Here blog-prod's cut is read once whoami-prod, the deploy user's project beside it, started,
// and blog-prod's release waits for the gate: blog-prod must start.
func TestShutdownGateOpensAfterTheProjectUsersReads(t *testing.T) {
	t.Parallel()
	f := &fakeShutdownDocker{cs: []*shutdown.Container{
		sc("e1", "whoami-prod", "whoami", "unless-stopped"),
		sc("b1", "blog-prod", "web", "unless-stopped", "devopsy.door=devopsy-blog"),
	}}
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{"whoami-prod": ""})
	blog := cutEnvs(t, t.TempDir(), map[string]string{"blog-prod": ""})["blog-prod"]
	s.bases = func() (map[string]string, error) { return bases, nil }
	s.stop(context.Background())
	// The release of blog-prod, begun during the shutdown, waits for the gate and its user's own
	// hold (releaseLock), then holds its lock while it runs.
	held, done, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(done); <-ended })
	go func() {
		defer close(ended)
		for gateHolds(s.gate, "devopsy-blog") {
			select {
			case <-done:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
		l, err := pathlock.Take(filepath.Join(blog, ".lock"), "blog", syscall.LOCK_EX, nil)
		if err != nil {
			return
		}
		defer l.Close()
		close(held)
		<-done
	}()
	// The read as devopsy-blog, through sudo, slower than whoami-prod's start; a gate that stays
	// closed lets it go after two seconds.
	s.cutAs = func(context.Context, string, string) (string, error) {
		awaitEvent(f, "end compose -p whoami-prod start -- whoami", startWait)
		select {
		case <-held:
		case <-time.After(2 * time.Second):
		}
		return envCut(blog)
	}
	f.events = nil
	s.start(context.Background())
	if c, _ := f.containers(context.Background(), []string{"b1"}); len(c) != 1 || !c[0].Running {
		data, _ := os.ReadFile(s.record)
		t.Errorf("blog-prod down after the start, its own release let in by the gate before its cut was read: the record %v, %v\n%s", shutdown.ParseRecord(data), f.events, out.String())
	}
}
