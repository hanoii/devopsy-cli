package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/shutdown"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// --reboot opens again only the gate it closed, as it closed it: one found closed is a stop's or
// a start's, and one a stop closed since as its own is that shutdown's. A stop keeps a gate found
// marked as it is: closed since its record was written, no operation ran since.
func TestShutdownGateKeepsWhoClosedIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	link, gate := filepath.Join(dir, "boot.service"), filepath.Join(dir, "closed")
	write(t, link, "", 0o644)
	if closed, err := closeForReboot(gate, link); !closed || err != nil || !gateClosed(gate) {
		t.Fatalf("--reboot's close of an open gate: %v, %v", closed, err)
	}
	if marked, err := closeForStop(gate, link); marked || err != nil {
		t.Fatalf("the stop's close of --reboot's gate: marked %v, %v", marked, err)
	}
	if err := openRebootGate(gate); err != nil || !gateClosed(gate) {
		t.Errorf("--reboot opened a gate the stop closed since as its own (%v)", err)
	}
	if closed, err := closeForReboot(gate, link); closed || err != nil {
		t.Errorf("--reboot took a gate it found closed for its own: %v, %v", closed, err)
	}
	if err := markGate(gate); err != nil {
		t.Fatal(err)
	}
	if marked, err := closeForStop(gate, link); !marked || err != nil || !gateMarked(gate) {
		t.Errorf("the stop's close of a marked gate: marked %v, still marked %v, %v", marked, gateMarked(gate), err)
	}
}

// A start with no shutdown before it (a record left, Docker restarted or --server-setup run for
// it) finds the gate open: it closes it while it starts, so no change begins under its starts,
// and opens it as it ends.
func TestShutdownStartHoldsChangesOffWithNoShutdownBefore(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	for _, c := range f.cs {
		if c.ID == "e1" {
			c.Running = false
		}
	}
	if err := testfile.Write(s.record, shutdown.RecordText([]string{"e1"}), 0o600); err != nil {
		t.Fatal(err)
	}
	hung := make(chan struct{})
	f.mu.Lock()
	f.hold = map[string]chan struct{}{"compose -p whoami-prod start -- whoami": hung}
	f.mu.Unlock()
	done := make(chan struct{})
	go func() { s.start(context.Background()); close(done) }()
	started := awaitEvent(f, "begin compose -p whoami-prod start -- whoami", startWait)
	closed := gateClosed(s.gate)
	close(hung)
	<-done
	if !started || !closed || gateClosed(s.gate) {
		t.Errorf("whoami-prod's start began %v, the gate closed under it %v, closed after %v: want it closed while it starts, then open\n%s", started, closed, gateClosed(s.gate), out.String())
	}
}

// readFails is fakeShutdownDocker whose read of the record's containers fails, Docker having
// answered its info.
type readFails struct{ *fakeShutdownDocker }

func (f readFails) containers(ctx context.Context, ids []string) ([]shutdown.Container, error) {
	if ids != nil {
		return nil, errors.New("docker inspect: exit status 1")
	}
	return f.fakeShutdownDocker.containers(ctx, ids)
}

// A start with no shutdown before it (a record left, Docker restarted) whose read of the record's
// containers fails, not cut, keeps the record whole and leaves the gate open, as it found it: no
// shutdown's hold is there to keep.
//
// Here the record left keeps whoami-prod's container, and the gate is open.
func TestShutdownStartWhoseReadFailsLeavesAnOpenGateOpen(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	for _, c := range f.cs {
		if c.ID == "e1" {
			c.Running = false
		}
	}
	if err := testfile.Write(s.record, shutdown.RecordText([]string{"e1"}), 0o600); err != nil {
		t.Fatal(err)
	}
	s.docker = readFails{f}
	s.start(context.Background())
	data, _ := os.ReadFile(s.record)
	if !slices.Equal(shutdown.ParseRecord(data), []string{"e1"}) {
		t.Fatalf("the record after a failed read: %v, want it whole\n%s", shutdown.ParseRecord(data), out.String())
	}
	if gateClosed(s.gate) {
		t.Errorf("a start with no shutdown before it, whose read of the record failed, left the gate it found open closed: every change on the server waits, then fails, until --server-setup\n%s", out.String())
	}
}

// cutAtRead is fakeShutdownDocker whose read of the record's containers is ended by the cut
// that ends the start (cancel), as docker inspect is by its context.
type cutAtRead struct {
	*fakeShutdownDocker
	cancel context.CancelFunc
}

func (f cutAtRead) containers(ctx context.Context, ids []string) ([]shutdown.Container, error) {
	if ids != nil {
		f.cancel()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.fakeShutdownDocker.containers(ctx, ids)
}

// A start cut while it reads the record's containers (Docker's restart, or a shutdown, between its
// docker info and its inspect) keeps the record whole and the gate closed, as every other end that
// keeps the record whole does: the start after it (Docker's own, after its restart) still starts by
// id a deploy user's project where an operation was cut before the shutdown.
//
// Here whoami-prod runs with a cut from before the shutdown; the start after the boot is cut while
// it reads the record's containers, and the start after Docker's restart starts whoami-prod.
func TestShutdownStartCutAtItsReadKeepsTheGate(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{"app-prod": "", "traefik-prod": "", "whoami-prod": remote.SyncStartedFile})
	s.bases = func() (map[string]string, error) { return bases, nil }
	s.cutAs = func(context.Context, string, string) (string, error) { return "", nil }
	s.stop(context.Background())
	whole, _ := os.ReadFile(s.record)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.docker = cutAtRead{f, cancel}
	s.start(ctx)
	if after, _ := os.ReadFile(s.record); !bytes.Equal(after, whole) {
		t.Fatalf("the cut start: the record %q, want it whole, %q\n%s", after, whole, out.String())
	}
	if !gateClosed(s.gate) {
		t.Errorf("a start cut while it read the record's containers opened the gate over the record it left whole\n%s", out.String())
	}
	// Docker's next start runs the start anew.
	s.docker = f
	s.start(context.Background())
	if e1, _ := f.containers(context.Background(), []string{"e1"}); len(e1) != 1 || !e1[0].Running {
		data, _ := os.ReadFile(s.record)
		t.Errorf("whoami-prod, running before the shutdown, its cut from before it, is down after the start that followed a cut one, and out of the record: the record %v, %v\n%s", shutdown.ParseRecord(data), f.events, out.String())
	}
}

// The stop marks the gate only once it read every deploy user's environment, and waited for them: a
// sync into one not read, cut by the shutdown, has nothing started by id on its half copy at the
// start.
//
// Here app-prod is not read at the stop, a sync into it is cut during the shutdown, and the start
// reads every environment: ad, the database, does not start.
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

// noList is fakeShutdownDocker whose list of the running containers fails.
type noList struct{ *fakeShutdownDocker }

func (f noList) containers(ctx context.Context, ids []string) ([]shutdown.Container, error) {
	if ids == nil {
		return nil, errors.New("docker ps: exit status 1")
	}
	return f.fakeShutdownDocker.containers(ctx, ids)
}

// Only a gate its stop marked over its own record has the start take a cut for one from before the
// shutdown and start by id what the record holds there: a gate closed otherwise (a stop that
// refused once it closed it, --reboot) may stand over a record from before an operation since.
//
// Here a first start leaves app-prod's containers in the record and opens the gate; a sync into
// app-prod is then cut; the next shutdown's stop closes the gate and refuses, Docker's list
// failing; at the start after it, ad, the database, does not start by id.
func TestShutdownStartTrustsNoRecordFromBeforeTheGateClosed(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{"app-prod": "", "traefik-prod": ""})
	s.bases = func() (map[string]string, error) { return bases, nil }
	s.stop(context.Background())
	s.docker = newFailing(f, "compose -p app-prod start -- app database", "start a1 ad")
	s.start(context.Background())
	data, _ := os.ReadFile(s.record)
	if kept := shutdown.ParseRecord(data); !slices.Contains(kept, "ad") || gateClosed(s.gate) {
		t.Fatalf("the first start: the record %v, the gate closed %v: want ad kept and the gate open", kept, gateClosed(s.gate))
	}
	// A sync into app-prod, begun once the gate opened, is cut halfway.
	write(t, filepath.Join(bases["app-prod"], remote.SyncIncompleteFile), "2026-01-01T00:00:00Z\tcopy\tvm1:prod\n", 0o600)
	s.docker = noList{f}
	s.stop(context.Background())
	data, _ = os.ReadFile(s.record)
	if kept := shutdown.ParseRecord(data); !slices.Contains(kept, "ad") || !gateClosed(s.gate) {
		t.Fatalf("the stop that refused: the record %v, the gate closed %v: want the earlier record as it was and the gate closed", kept, gateClosed(s.gate))
	}
	s.docker = f
	f.events = nil
	s.start(context.Background())
	if slices.ContainsFunc(f.events, func(e string) bool {
		w := strings.Fields(e)
		return len(w) > 2 && w[0] == "begin" && w[1] == "start" && slices.Contains(w[2:], "ad")
	}) {
		t.Errorf("app-prod's database started by id on the half copy a sync cut left, from a record written before the gate closed: %v\n%s", f.events, out.String())
	}
}

// An earlier record's container the stop takes into its own is never started by id where an
// operation was cut in its deploy user's environment since the start that kept it opened the gate.
//
// Here the start after a first shutdown leaves app-prod down (compose and Docker both refuse it),
// so the record keeps a1 and ad and the gate opens; a sync into app-prod is then cut halfway; at
// the next shutdown and start, ad, the database, does not start.
func TestShutdownStartNeverStartsAnEarlierRecordsDatabaseOnAHalfCopy(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{"app-prod": "", "traefik-prod": ""})
	s.bases = func() (map[string]string, error) { return bases, nil }
	s.stop(context.Background())
	s.docker = newFailing(f, "compose -p app-prod start -- app database", "start a1 ad")
	s.start(context.Background())
	data, _ := os.ReadFile(s.record)
	if kept := shutdown.ParseRecord(data); !slices.Contains(kept, "ad") || gateClosed(s.gate) {
		t.Fatalf("the first start: the record %v, the gate closed %v: want ad kept and the gate open", kept, gateClosed(s.gate))
	}
	// A sync into app-prod, begun once the gate opened, is cut halfway.
	write(t, filepath.Join(bases["app-prod"], remote.SyncIncompleteFile), "2026-01-01T00:00:00Z\tcopy\tvm1:prod\n", 0o600)
	s.docker = f
	f.events = nil
	s.stop(context.Background())
	s.start(context.Background())
	if slices.ContainsFunc(f.events, func(e string) bool {
		w := strings.Fields(e)
		return len(w) > 2 && w[0] == "begin" && w[1] == "start" && slices.Contains(w[2:], "ad")
	}) {
		t.Errorf("app-prod's database started by id on the half copy a sync cut since the last start left: %v\n%s", f.events, out.String())
	}
}

// The stop keeps an earlier record's containers in an environment holding a cut while the gate is
// still marked from the stop before (a start cut before it opened it): no operation ran since, the
// cut is from before the first shutdown, and the start after this shutdown starts the project by
// id, as the cut start would have.
//
// Here app-prod holds a cut activation from before the first shutdown, and the start after it is
// cut while it starts app-prod by id.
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

// Of an earlier record's containers in an environment where an operation was cut, the stop says
// only those down are left out of its record: one running is recorded and stopped as any other, and
// said nothing of.
//
// Here the record a cut start left whole names e1, which that start had started by id,
// whoami-prod's cut being from before the first shutdown: the stop records e1.
func TestShutdownStopSaysNothingLeftOutOfWhatRuns(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{"app-prod": "", "traefik-prod": "", "whoami-prod": remote.SyncStartedFile})
	s.bases = func() (map[string]string, error) { return bases, nil }
	write(t, s.record, "e1\n", 0o600)
	s.stop(context.Background())
	data, _ := os.ReadFile(s.record)
	if !strings.Contains(string(data), "e1\n") {
		t.Fatalf("the stop's record %q: want e1, which ran\n%s", data, out.String())
	}
	if strings.Contains(out.String(), "whoami-prod: containers an earlier start left down are out of the shutdown's record") {
		t.Errorf("the stop says whoami-prod's containers are left out of its record and stay down, though e1 ran and is recorded:\n%s", out.String())
	}
}

// cutEnvs makes an environment's directory under root for each compose name, with what an
// operation cut there left (a file's name, "" for none), and gives them as a step's bases.
func cutEnvs(t *testing.T, root string, envs map[string]string) map[string]string {
	t.Helper()
	bases := map[string]string{}
	for name, leftover := range envs {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if leftover != "" {
			write(t, filepath.Join(dir, leftover), "2026-01-01T00:00:00Z\tcopy\tvm1:prod\n", 0o600)
		}
		bases[name] = dir
	}
	return bases
}

// The stop closes the gate before anything, then waits for the operations under way in the
// deploy user's environments, holding their locks while it stops: one still under way past its
// wait owns its environment, whose containers it leaves running, out of the record.
func TestShutdownStopWaitsForTheChangesUnderWay(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{"app-prod": "", "traefik-prod": ""})
	s.bases = func() (map[string]string, error) { return bases, nil }
	s.lockWait = 300 * time.Millisecond
	release, err := pathlock.Take(filepath.Join(bases["app-prod"], ".lock"), "app", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release.Close()
	var mu sync.Mutex
	free := false
	f.during = func(what string) {
		if strings.HasPrefix(what, "compose -p traefik-prod stop") && lockFree(t, bases["traefik-prod"]) {
			mu.Lock()
			free = true
			mu.Unlock()
		}
	}
	s.stop(context.Background())
	if !gateClosed(s.gate) {
		t.Errorf("the gate open after the stop")
	}
	if !strings.Contains(out.String(), "waiting for the releases and other changes under way") {
		t.Errorf("the wait not said:\n%s", out.String())
	}
	data, _ := os.ReadFile(s.record)
	got := shutdown.ParseRecord(data)
	if slices.Contains(got, "a1") || !slices.Contains(got, "7f") {
		t.Errorf("the record %v: want app-prod's left out, its release under way, and traefik-prod's in", got)
	}
	// Left running, Docker's policy brings it back: stopped, it would be stopped by hand,
	// with no record to start it.
	if f.at("begin compose -p app-prod stop") >= 0 {
		t.Errorf("app-prod stopped, its release under way: %v", f.events)
	}
	if !gateMarked(s.gate) {
		t.Errorf("the gate not marked once the record was written")
	}
	if free {
		t.Errorf("traefik-prod stopped without its release lock held")
	}
}

// lockFree says whether the release lock of the environment at base is free, taking it and
// letting it go when it is.
func lockFree(t *testing.T, base string) bool {
	t.Helper()
	busy := errors.New("busy")
	l, err := pathlock.Take(filepath.Join(base, ".lock"), base, syscall.LOCK_EX, func(_ string, try func() (bool, error)) error {
		if ok, err := try(); err != nil || ok {
			return err
		}
		return busy
	})
	if errors.Is(err, busy) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	return true
}

// An environment still busy past the stop's wait is left running whole: the stop leaves the
// containers devopsy runs for its operation (labelled devopsy.env with its compose name) as it
// leaves its compose project's, and stops the other containers of no project.
//
// Here a sync into app-prod holds its lock past the stop's wait, its copy running in devopsy's own
// container.
func TestShutdownStopLeavesABusyEnvironmentsOwnContainers(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	f.cs = append(f.cs, &shutdown.Container{ID: "c0", Restart: "no", Running: true, Labels: map[string]string{remote.EnvLabel: "app-prod", remote.TaskLabel: remote.SyncTask("1")}})
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{"app-prod": "", "traefik-prod": ""})
	s.bases = func() (map[string]string, error) { return bases, nil }
	s.lockWait = 100 * time.Millisecond
	sync, err := pathlock.Take(filepath.Join(bases["app-prod"], ".lock"), "app", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sync.Close()
	s.stop(context.Background())
	if f.at("begin compose -p app-prod stop") >= 0 || f.at("begin stop 1c") < 0 && f.at("begin stop 1c c0") < 0 {
		t.Fatalf("the stop: want app-prod left and the container of no project stopped: %v\n%s", f.events, out.String())
	}
	if slices.ContainsFunc(f.events, func(e string) bool {
		w := strings.Fields(e)
		return len(w) > 2 && w[0] == "begin" && w[1] == "stop" && slices.Contains(w[2:], "c0")
	}) {
		t.Errorf("the stop stopped the copy of the sync under way in app-prod, an environment it says it leaves running: %v\n%s", f.events, out.String())
	}
}

// An environment still busy past the stop's wait, whose operation changed nothing live (a release
// still uploading, before its switch), is never left down with nothing to start it again: after the
// start, its project's containers run or stay in the record.
func TestShutdownBusyEnvironmentNotLeftDownForGood(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{"app-prod": "", "traefik-prod": ""})
	s.bases = func() (map[string]string, error) { return bases, nil }
	s.lockWait = 100 * time.Millisecond
	// A release's upload holds app-prod's release lock past the stop's wait; the reboot cuts it.
	upload, err := pathlock.Take(filepath.Join(bases["app-prod"], ".lock"), "app", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.stop(context.Background())
	upload.Close()
	if kind, _ := cutKind(bases["app-prod"]); kind != "" {
		t.Fatalf("app-prod reads as cut (%q): the upload changed nothing live", kind)
	}
	s.start(context.Background())
	app, err := f.containers(context.Background(), []string{"a1"})
	if err != nil || len(app) != 1 {
		t.Fatalf("the app's container: %+v, %v", app, err)
	}
	data, _ := os.ReadFile(s.record)
	if !app[0].Running && !slices.Contains(shutdown.ParseRecord(data), "a1") {
		t.Errorf("app-prod's container a1, running before the shutdown, is down after the start with no record and no cut to bring it back: %v\n%s", f.events, out.String())
	}
}

// What a cut left, as --status reads it (remote.CutLines, run by sweepState): a sync's mark or
// files, a stop record's services, a cut activation's mark on the release current, never one
// cut before its switch.
func TestShutdownCutKind(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ file, text, want string }{
		{remote.SyncIncompleteFile, "2026-01-01T00:00:00Z\tcopy\tvm1:prod\n", cutSync},
		{remote.SyncStartedFile, "x\n", cutSync},
		{remote.SyncTakenFile, "x\n", cutSync},
		{remote.SyncStateFile, "stop db op1\n", cutStops},
		{remote.ActivatingFile, "r1\tx\n", cutRelease},
		// A sync's holder cut in its run step: the release current's run step may not have run.
		{remote.ActivatingFile, "r1\tsync\tvm1:prod\t\n", cutRelease},
		{remote.ActivatingFile, "r2\tx\n", ""},
		{"", "", ""},
	} {
		base := t.TempDir()
		if err := os.MkdirAll(filepath.Join(base, "releases", "r1", remote.CodeDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("releases", "r1", remote.CodeDir), filepath.Join(base, "current")); err != nil {
			t.Fatal(err)
		}
		if c.file != "" {
			write(t, filepath.Join(base, c.file), c.text, 0o600)
		}
		if got, err := cutKind(base); err != nil || got != c.want {
			t.Errorf("%s %q: %q, want %q", c.file, c.text, got, c.want)
		}
	}
}

// Where an operation was cut, a compose start would start what it stopped. At the start after a
// shutdown (the gate closed), a deploy user's project there starts container by container, the
// cut from before the shutdown; a project user's, whose operations the stop did not wait for,
// stays down and leaves the record, as does one whose cut nothing tells (kept in the record).
// Its words name the cut: shared-prod's, a sync's holder cut in its run step (its activating
// mark on the release current), is a sync's as much as a release's.
// At a later start (the gate open: a record left, an operation since), a cut keeps any project
// down and out of the record. The start opens the gate.
func TestShutdownStartWhereAnOperationWasCut(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{
		"app-prod": "", "traefik-prod": "", "whoami-prod": remote.SyncStartedFile, "shared-prod": "",
	})
	shared := bases["shared-prod"]
	if err := os.MkdirAll(filepath.Join(shared, "releases", "r1", remote.CodeDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("releases", "r1", remote.CodeDir), filepath.Join(shared, "current")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(shared, remote.ActivatingFile), "r1\tsync\tvm1:prod\t\n", 0o600)
	s.bases = func() (map[string]string, error) { return bases, nil }
	s.cutAs = func(_ context.Context, user, name string) (string, error) {
		if user == "devopsy-shop" && name == "shop-prod" {
			return cutSync, nil
		}
		return "", errors.New("no environment of " + user + "'s was found for " + name)
	}
	s.stop(context.Background())
	f.events = nil
	s.start(context.Background())
	if gateClosed(s.gate) {
		t.Errorf("the gate still closed after the start")
	}
	for _, e := range []string{"begin start e1", "begin start db", "begin compose -p traefik-prod start -- traefik", "begin compose -p app-prod start -- app database"} {
		if f.at(e) < 0 {
			t.Errorf("no %q: %v", e, f.events)
		}
	}
	for _, p := range []string{"whoami-prod", "shared-prod", "shop-prod", "blog-prod"} {
		if slices.ContainsFunc(f.events, func(e string) bool { return strings.HasPrefix(e, "begin compose -p "+p+" ") }) {
			t.Errorf("%s started through compose: %v", p, f.events)
		}
	}
	if f.at("begin start 5b") >= 0 || f.at("begin start b1") >= 0 {
		t.Errorf("a project user's project started where a cut was, or nothing told: %v", f.events)
	}
	if said := out.String(); !strings.Contains(said, "shared-prod: started container by container\ndevopsy: | a release, a rollback, a restore or a sync was cut there") {
		t.Errorf("the start of shared-prod, a sync's holder cut in its run step there, does not name the sync:\n%s", said)
	}
	data, _ := os.ReadFile(s.record)
	if got := shutdown.ParseRecord(data); !slices.Equal(got, []string{"b1"}) {
		t.Errorf("the record %v, want only blog-prod's, whose cut nothing told\n%s", got, out.String())
	}

	// A later start, the gate open: what the record keeps, its environment cut since, stays down.
	if err := testfile.Write(s.record, []byte("e1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.cs[6].Running = false
	f.events = nil
	s.start(context.Background())
	if len(f.events) != 0 {
		t.Errorf("a later start acted where a cut was: %v", f.events)
	}
	if _, err := os.Stat(s.record); !os.IsNotExist(err) {
		t.Errorf("the record kept whoami-prod, left to its cut's settling: %v", err)
	}
}

// The start through the binary, on a release root as a server has it: the step finds the deploy
// user's environments itself, by the compose names their containers carry, an instance's included,
// and at the start after a shutdown (the gate closed) starts by its container's id, never through
// compose, an environment a cut sync left its mark in. Everything started, the record goes and the
// gate opens. What docker prints on its stdout (docker start's ids) goes nowhere: every line the
// start writes to its unit's journal is devopsy's.
func TestShutdownStartFindsTheEnvironmentsOfTheReleaseRoot(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, config, bin, state := filepath.Join(tmp, "home"), filepath.Join(tmp, "config"), filepath.Join(tmp, "bin"), filepath.Join(tmp, "state")
	app, shop, blog := filepath.Join(home, "app", "prod"), filepath.Join(home, "shop", "prod"), filepath.Join(home, "blog", "eu", "prod")
	for _, d := range []string{config, state, filepath.Join(app, "releases"), filepath.Join(shop, "releases"), filepath.Join(blog, "releases")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(shop, remote.SyncIncompleteFile), "2026-01-01T00:00:00Z\tcopy\tvm1:prod\n", 0o644)
	record := setup.ShutdownRecordPath(filepath.Join(config, remote.ConfigFile))
	write(t, record, "a1\nb2\nc3\n", 0o600)
	log := filepath.Join(state, "docker.log")
	container := func(id, project, service string) string {
		return `{"id":"` + id + `","restart":"unless-stopped","running":false,"health":"","labels":{"com.docker.compose.project":"` + project + `","com.docker.compose.service":"` + service + `"}}`
	}
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+testfile.Waits+`echo "$*" >>`+log+`
case "$*" in
  'info --format {{json .}}') echo '{"Name":"'"$(hostname)"'","SecurityOptions":["name=seccomp,profile=builtin"]}' ;;
  'inspect --type container --format '*)
    for id in "$@"; do
      case "$id" in
        a1) echo '`+container("a1", "app-prod", "app")+`' ;;
        b2) echo '`+container("b2", "shop-prod", "web")+`' ;;
        c3) echo '`+container("c3", "blog-eu-prod", "web")+`' ;;
      esac
    done ;;
  'compose -p app-prod start -- app'|'compose -p blog-eu-prod start -- web') ;;
  'start b2') echo b2 ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
`, 0o755)
	gate := filepath.Join(tmp, "host", setup.ShutdownGate)
	write(t, gate, gateMark, 0o644)
	ctx, cancel := context.WithTimeout(context.Background(), 2*startWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, remote.ShutdownStepFlag, "start")
	cmd.WaitDelay = time.Second
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + home, remote.HostRootEnv + "=" + filepath.Join(tmp, "host"), "DEVOPSY_HOME=" + config}
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the start: %v\n%s", err, out.String())
	}
	calls := func() []string { return strings.Split(strings.TrimSpace(readString(log)), "\n") }
	got := calls()
	for _, want := range []string{"compose -p app-prod start -- app", "compose -p blog-eu-prod start -- web", "start b2"} {
		if !slices.Contains(got, want) {
			t.Errorf("no %q: %v\n%s", want, got, out.String())
		}
	}
	if slices.ContainsFunc(got, func(c string) bool { return strings.HasPrefix(c, "compose -p shop-prod ") }) {
		t.Errorf("shop-prod, which a cut sync left its mark in, started through compose: %v", got)
	}
	if fileExists(record) {
		t.Errorf("the record left after a start that started everything: %q\n%s", readString(record), out.String())
	}
	if gateClosed(gate) {
		t.Errorf("the gate still closed after the start\n%s", out.String())
	}
	for l := range strings.Lines(out.String()) {
		if !strings.HasPrefix(l, report.Prefix) {
			t.Errorf("a line not devopsy's in the start's output: %q\n%s", l, out.String())
		}
	}
}

// A project user's environments are <project>/[<instance>/]<environment>, the instance and the
// environment its own to name, so the user of project shop has shop/admin/prod, whose compose
// name, shop-admin-prod, is the one of the deploy user's project shop-admin's prod. What a cut
// left in the deploy user's environment decides how its project starts, whatever a project
// user's environments are named: a project user's answer decides only how its own project starts
// (internals/door.md).
func TestShutdownStartReadsADeployUsersCutWhateverAProjectUsersIsNamed(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, config, bin, state := filepath.Join(tmp, "home"), filepath.Join(tmp, "config"), filepath.Join(tmp, "bin"), filepath.Join(tmp, "state")
	// The deploy user's project shop-admin, and the project user's shop, its tree elsewhere,
	// with an instance admin: both prod environments are shop-admin-prod to compose.
	own, tree := filepath.Join(home, "shop-admin", "prod"), filepath.Join(tmp, "users", "shop")
	for _, d := range []string{config, state, filepath.Join(tmp, "space"), filepath.Join(own, "releases"), filepath.Join(tree, "admin", "prod", "releases"), filepath.Join(tree, "prod", "releases")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(config, remote.ConfigFile), "door:\n  space: "+filepath.Join(tmp, "space")+"\n  users:\n    devopsy-shop: {project: shop, tree: "+tree+"}\n", 0o644)
	record := setup.ShutdownRecordPath(filepath.Join(config, remote.ConfigFile))
	write(t, record, "a1\nb2\n", 0o600)
	log := filepath.Join(state, "docker.log")
	container := func(id, project, service, more string) string {
		return `{"id":"` + id + `","restart":"unless-stopped","running":false,"health":"","labels":{"com.docker.compose.project":"` + project + `","com.docker.compose.service":"` + service + `"` + more + `}}`
	}
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+testfile.Waits+`echo "$*" >>`+log+`
case "$*" in
  'info --format {{json .}}') echo '{"Name":"'"$(hostname)"'","SecurityOptions":["name=seccomp,profile=builtin"]}' ;;
  'inspect --type container --format '*)
    for id in "$@"; do
      case "$id" in
        a1) echo '`+container("a1", "shop-admin-prod", "app", "")+`' ;;
        b2) echo '`+container("b2", "shop-prod", "web", `,"devopsy.door":"devopsy-shop"`)+`' ;;
      esac
    done ;;
  'start a1'|'compose -p shop-prod start -- web') ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
`, 0o755)
	// The deploy user's shop-admin/prod has a sync's mark, the project user's shop/admin/prod none.
	write(t, filepath.Join(own, remote.SyncIncompleteFile), "2026-01-01T00:00:00Z\tcopy\tvm1:prod\n", 0o600)
	write(t, filepath.Join(tmp, "host", setup.ShutdownGate), gateMark, 0o644)
	// sudo -n -u <user> <devopsy> <flag> ...: the reads run as the test's own user, on the project
	// user's tree as it is.
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nshift 3\nexec \"$@\"\n", 0o755)

	ctx, cancel := context.WithTimeout(context.Background(), 2*startWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, remote.ShutdownStepFlag, "start")
	cmd.WaitDelay = time.Second
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + home, remote.HostRootEnv + "=" + filepath.Join(tmp, "host"), "DEVOPSY_HOME=" + config}
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the start: %v\n%s", err, out.String())
	}
	calls := readString(log)
	if strings.Contains(calls, "compose -p shop-admin-prod ") || !strings.Contains(calls, "start a1\n") {
		t.Errorf("shop-admin-prod, the deploy user's with a sync's mark, not started by its container's id: %s", calls)
	}
	if !strings.Contains(calls, "compose -p shop-prod start -- web\n") {
		t.Errorf("shop-prod, the project user's with no cut, not started through compose: %s", calls)
	}
}

// The start waits, bounded, for a release lock held when it reads an environment, rather than take
// whoever holds it then for an operation under way: a hold that ends (a setup's restart of Docker,
// which holds every deploy user's environment's lock to the end of its run) keeps no project down.
//
// Here the record a start left keeps app-prod's and whoami-prod's containers (W0017, the gate
// open), and a setup's hold of their locks, taken before Docker's restart, ends a second after the
// start began: both projects start.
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

// At a later start (the gate open, a record left), an operation under way in an environment (an
// export, its stop record written, its release lock held) is no cut: the start keeps that
// environment's recorded containers in the record, for a start once the operation ended.
//
// Here the record keeps whoami-prod's container, down, the gate open, and an export of whoami-prod
// runs.
func TestShutdownLaterStartKeepsWhatAnOperationUnderWayHolds(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{"whoami-prod": ""})
	s.bases = func() (map[string]string, error) { return bases, nil }
	if err := testfile.Write(s.record, []byte("e1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.cs[6].Running = false
	// The export: its hold of the release lock, shared, and the service it stopped to read.
	write(t, filepath.Join(bases["whoami-prod"], remote.SyncStateFile), "stop db op1\n", 0o600)
	export, err := pathlock.Take(filepath.Join(bases["whoami-prod"], ".lock"), "whoami", syscall.LOCK_SH, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer export.Close()
	s.start(context.Background())
	data, _ := os.ReadFile(s.record)
	if e1, _ := f.containers(context.Background(), []string{"e1"}); len(e1) != 1 || !e1[0].Running && !slices.Contains(shutdown.ParseRecord(data), "e1") {
		t.Errorf("whoami-prod's container is down and out of the record, an export under way there taken for a cut: the record %v, %v\n%s", shutdown.ParseRecord(data), f.events, out.String())
	}
}

// healthWait is fakeShutdownDocker whose compose start of what waits on a dependency's health
// until a change began in its environment (begun), then fails as compose does when that change
// stops the dependency; with none begun (kept), it starts as any other.
type healthWait struct {
	*fakeShutdownDocker
	what        string
	begun, kept <-chan struct{}
}

func (f healthWait) run(ctx context.Context, args ...string) error {
	if strings.Join(args, " ") != f.what {
		return f.fakeShutdownDocker.run(ctx, args...)
	}
	select {
	case <-f.begun:
		f.mu.Lock()
		f.events = append(f.events, "begin "+f.what, "failed "+f.what)
		f.mu.Unlock()
		return errors.New("dependency failed to start: container blog-prod-db-1 exited (0)")
	case <-f.kept:
		return f.fakeShutdownDocker.run(ctx, args...)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A project's containers are never started by id under a change begun in its environment while the
// start still starts that project.
//
// Here blog-prod's compose start waits on its database's health; a sync into blog-prod waits for
// the gate and its user's own hold, then takes blog-prod's lock and stops the database: bd does not
// start by id while that sync holds the lock.
func TestShutdownStartStartsNothingByIdUnderAChangeBegunSince(t *testing.T) {
	t.Parallel()
	f := &fakeShutdownDocker{cs: []*shutdown.Container{
		sc("e1", "whoami-prod", "whoami", "unless-stopped"),
		sc("b1", "blog-prod", "web", "unless-stopped", "devopsy.door=devopsy-blog"),
		sc("bd", "blog-prod", "db", "unless-stopped", "devopsy.door=devopsy-blog"),
	}}
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{"whoami-prod": ""})
	blog := cutEnvs(t, t.TempDir(), map[string]string{"blog-prod": ""})["blog-prod"]
	s.bases = func() (map[string]string, error) { return bases, nil }
	s.cutAs = func(context.Context, string, string) (string, error) { return envCut(blog) }
	s.stop(context.Background())
	// The sync into blog-prod: it waits for the gate and its user's own hold (releaseLock), then
	// holds blog-prod's lock while it copies;
	// a gate that stays closed while blog-prod starts lets that start go after two seconds.
	begun, kept, done, ended := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(done); <-ended })
	go func() {
		defer close(ended)
		for deadline := time.Now().Add(2 * time.Second); gateHolds(s.gate, "devopsy-blog"); {
			if time.Now().After(deadline) {
				close(kept)
				return
			}
			select {
			case <-done:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
		l, err := pathlock.Take(filepath.Join(blog, ".lock"), "blog", syscall.LOCK_EX, nil)
		if err != nil {
			close(kept)
			return
		}
		defer l.Close()
		close(begun)
		<-done
	}()
	f.mu.Lock()
	f.events = nil
	f.mu.Unlock()
	s.docker = healthWait{f, "compose -p blog-prod start -- db web", begun, kept}
	s.start(context.Background())
	f.mu.Lock()
	events := slices.Clone(f.events)
	f.mu.Unlock()
	if !slices.Contains(events, "begin compose -p blog-prod start -- db web") {
		t.Fatalf("the start: want blog-prod started through compose, its database first: %v\n%s", events, out.String())
	}
	if slices.ContainsFunc(events, func(e string) bool {
		w := strings.Fields(e)
		return len(w) > 2 && w[0] == "begin" && w[1] == "start" && slices.Contains(w[2:], "bd")
	}) {
		t.Errorf("blog-prod's database started by id under the sync that stopped it, begun once the gate opened while blog-prod still started: %v\n%s", events, out.String())
	}
}

// A project user's read of its environments runs as that user, its process that user's to trace
// and its tree that user's to fill: it delays that user's projects alone, never the deploy
// user's (the proxy among them). Here the project user's read hangs, and app-prod, the deploy
// user's, starts well before that read's bound.
func TestShutdownStartNotHeldByAProjectUsersRead(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, config, bin, state := filepath.Join(tmp, "home"), filepath.Join(tmp, "config"), filepath.Join(tmp, "bin"), filepath.Join(tmp, "state")
	tree := filepath.Join(tmp, "users", "shop")
	for _, d := range []string{config, state, filepath.Join(tmp, "space"), filepath.Join(home, "app", "prod", "releases"), filepath.Join(tree, "prod", "releases")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(config, "config.yaml"), "door:\n  space: "+filepath.Join(tmp, "space")+"\n  users:\n    devopsy-shop: {project: shop, tree: "+tree+"}\n", 0o644)
	record := setup.ShutdownRecordPath(filepath.Join(config, remote.ConfigFile))
	write(t, record, "a1\nb2\n", 0o600)
	log := filepath.Join(state, "docker.log")
	container := func(id, project, service, more string) string {
		return `{"id":"` + id + `","restart":"unless-stopped","running":false,"health":"","labels":{"com.docker.compose.project":"` + project + `","com.docker.compose.service":"` + service + `"` + more + `}}`
	}
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+`echo "$*" >>`+log+`
case "$*" in
  'info --format {{json .}}') echo '{"Name":"'"$(hostname)"'","SecurityOptions":["name=seccomp,profile=builtin"]}' ;;
  'inspect --type container --format '*)
    for id in "$@"; do
      case "$id" in
        a1) echo '`+container("a1", "app-prod", "app", "")+`' ;;
        b2) echo '`+container("b2", "shop-prod", "web", `,"devopsy.door":"devopsy-shop"`)+`' ;;
      esac
    done ;;
  'compose -p app-prod start -- app'|'start b2') ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
`, 0o755)
	// The project user's read of its environments hangs until the test lets it go.
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\n"+testfile.Waits+`echo "$*" >>`+filepath.Join(state, "sudo.log")+`
waitFor `+filepath.Join(state, "sudo.go")+` 60
exit 1
`, 0o755)
	ctx, cancel := context.WithTimeout(context.Background(), 2*startWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, remote.ShutdownStepFlag, "start")
	cmd.WaitDelay = time.Second
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + home, remote.HostRootEnv + "=" + filepath.Join(tmp, "host"), "DEVOPSY_HOME=" + config}
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	began := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	started := func() bool { return strings.Contains(readString(log), "compose -p app-prod start -- app\n") }
	for !started() && time.Since(began) < 10*time.Second {
		time.Sleep(50 * time.Millisecond)
	}
	if !started() {
		t.Errorf("app-prod, the deploy user's, not started 10 seconds into the start, a project user's read of its environments hanging (asked: %q)\n%s", readString(filepath.Join(state, "sudo.log")), out.String())
	}
	write(t, filepath.Join(state, "sudo.go"), "", 0o644)
	if err := <-ended; err != nil {
		t.Fatalf("the start: %v\n%s", err, out.String())
	}
	if !started() {
		t.Errorf("app-prod never started:\n%s", out.String())
	}
}

// A project user's change waiting for the gate begins only once that user's cuts were read: one
// begun before would hold its environment's lock at the read, and its project would stay down.
//
// Here blog-prod's cut is read once whoami-prod, the deploy user's project beside it, started, and
// blog-prod's release waits for the gate: blog-prod starts.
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

// The gate opens once the deploy user's projects and the loose containers started, never held by a
// project user's start given no priority, which no group waits for; that user's own hold (userGate)
// stays closed while its project starts, and opens once it ended.
//
// Here blog-prod's start, a project user's with no priority, hangs, and the gate opens within
// seconds.
func TestShutdownGateNotHeldByAProjectUsersStart(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	s.cutAs = func(context.Context, string, string) (string, error) { return "", nil }
	s.stop(context.Background())
	s.wait = 50 * time.Millisecond
	hung := make(chan struct{})
	f.mu.Lock()
	f.hold = map[string]chan struct{}{"compose -p blog-prod start -- web": hung}
	f.mu.Unlock()
	done := make(chan struct{})
	go func() { s.start(context.Background()); close(done) }()
	if !awaitEvent(f, "end start 1c", startWait) {
		close(hung)
		<-done
		t.Fatalf("the loose containers never started: %v\n%s", f.events, out.String())
	}
	opened := false
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if !gateClosed(s.gate) {
			opened = true
			break
		}
	}
	// That user's own changes wait while its project starts, and begin once it ended.
	held := gateHolds(s.gate, "devopsy-blog")
	close(hung)
	<-done
	if !opened {
		t.Errorf("the gate still closed 5 seconds after every deploy user's project started, a project user's start hanging: %v\n%s", f.events, out.String())
	}
	if !held || gateHolds(s.gate, "devopsy-blog") {
		t.Errorf("devopsy-blog's own hold: closed while its project started %v, closed after %v: want it closed, then open\n%s", held, gateHolds(s.gate, "devopsy-blog"), out.String())
	}
}

// A project user's own hold a cut start left opens with the gate at the next start, whatever that
// user has to start, never held by another project user's start, and no hold is left once that
// start ended.
//
// Here the start after a shutdown is cut once the gate opened, blog-prod's container up while its
// compose start still waits, shop-prod's start hung; the start after it (Docker's restart) has only
// shop-prod to start, which hangs again.
func TestShutdownHoldLeftByACutStartNotHeldByAnotherUsersStart(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	s.stop(context.Background())
	s.wait = 50 * time.Millisecond
	blogStart, shopStart := "compose -p blog-prod start -- web", "compose -p shop-prod start -- web"
	f.mu.Lock()
	// Ended by the cut alone.
	never := make(chan struct{})
	f.hold = map[string]chan struct{}{blogStart: never, shopStart: never}
	f.during = func(what string) {
		if what != blogStart {
			return
		}
		// Compose started blog-prod's container, and waits on.
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, c := range f.cs {
			if c.ID == "b1" {
				c.Running = true
			}
		}
	}
	f.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { s.start(ctx); close(done) }()
	began := awaitEvent(f, "begin "+blogStart, startWait)
	opened := false
	for deadline := time.Now().Add(startWait); began && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if opened = !gateClosed(s.gate); opened {
			break
		}
	}
	cancel()
	<-done
	if !began || !opened || !gateHolds(s.gate, "devopsy-blog") {
		t.Fatalf("the first start: blog-prod's start began %v, the gate opened %v, devopsy-blog's hold kept by the cut %v: %v\n%s", began, opened, gateHolds(s.gate, "devopsy-blog"), f.events, out.String())
	}

	// Docker's restart runs the start again: shop-prod alone is down, and its start hangs.
	hung := make(chan struct{})
	f.mu.Lock()
	f.during, f.events = nil, nil
	f.hold = map[string]chan struct{}{shopStart: hung}
	f.mu.Unlock()
	ended := make(chan struct{})
	go func() { s.start(context.Background()); close(ended) }()
	began = awaitEvent(f, "begin "+shopStart, startWait)
	opened = false
	for deadline := time.Now().Add(startWait); began && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if opened = !gateClosed(s.gate); opened {
			break
		}
	}
	held := gateHolds(s.gate, "devopsy-blog")
	close(hung)
	<-ended
	if !began || !opened {
		t.Fatalf("the second start: shop-prod's start began %v, the gate opened %v: %v\n%s", began, opened, f.events, out.String())
	}
	if held {
		t.Errorf("devopsy-blog, with nothing to start, kept from every change by its hold a cut start left, while devopsy-shop's start hangs: %v\n%s", f.events, out.String())
	}
	if left := userGates(s.gate); len(left) > 0 {
		t.Errorf("holds left after the start ended: %v", left)
	}
}

// A project user's hold, named after a container's devopsy.door label, is made only in the gate's
// directory, whatever the label holds (an image's own LABEL lands on a deploy user's containers
// unchecked).
//
// Here app-prod's container carries a label that leads out of the gate's directory.
func TestShutdownStartMakesNoHoldOutsideTheGatesDirectory(t *testing.T) {
	t.Parallel()
	f := &fakeShutdownDocker{cs: []*shutdown.Container{
		sc("a1", "app-prod", "app", "unless-stopped", "devopsy.door=x/../../made/hold"),
	}}
	f.cs[0].Running = false
	s, out, _ := shutdownSetup(t, f)
	// The gate in a directory of its own, as on a server, so what leads out of it stays in the
	// test's.
	dir := t.TempDir()
	s.gate = filepath.Join(dir, "shutdown", "closed")
	if err := os.MkdirAll(filepath.Dir(s.gate), 0o755); err != nil {
		t.Fatal(err)
	}
	s.cutAs = func(context.Context, string, string) (string, error) { return "", nil }
	if err := testfile.Write(s.record, shutdown.RecordText([]string{"a1"}), 0o600); err != nil {
		t.Fatal(err)
	}
	s.start(context.Background())
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"shutdown"}) {
		t.Errorf("beside the gate's directory after the start: %v, want it alone: a container's label made a directory outside it\n%s", names, out.String())
	}
}

// A script's wait for the shutdown's gate (ShutdownGateFlag), through the binary: said while the
// gate, or the hold beside it of the user it runs as (userGate), is closed, ended once it opens.
func TestShutdownGateWaitEndsWhenItOpens(t *testing.T) {
	t.Parallel()
	me, err := currentUser()
	if err != nil {
		t.Fatal(err)
	}
	for _, own := range []bool{false, true} {
		host := t.TempDir()
		gate := filepath.Join(host, setup.ShutdownGate)
		if own {
			gate = userGate(gate, me.Username)
		}
		write(t, gate, "", 0o644)
		gateWaitEnds(t, host, gate, me.Username)
	}
}

// gateWaitEnds runs the gate's wait on host for user, closed by gate, and checks it is said, then
// ends once gate opens.
func gateWaitEnds(t *testing.T, host, gate, user string) {
	t.Helper()
	cmd := exec.Command(binary, remote.ShutdownGateFlag, user)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + host, remote.HostRootEnv + "=" + host}
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	for deadline := time.Now().Add(startWait); !strings.Contains(out.String(), "waiting for this server's start after its shutdown"); {
		select {
		case err := <-ended:
			t.Fatalf("the wait ended (%v) with the gate closed:\n%s", err, out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the wait not said:\n%s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("the wait, the gate open: %v\n%s", err, out.String())
		}
	case <-time.After(startWait):
		cmd.Process.Kill()
		t.Errorf("the wait did not end once the gate opened:\n%s", out.String())
	}
}

// The gate's wait given up says W0017 as a code, a project user's too, the admin's detail in its
// place of the fix: its line goes through OnCode as every code's, asked of the door for a
// project user.
func TestGateLeftIsSaidAsACode(t *testing.T) {
	t.Parallel()
	for _, projectUser := range []bool{false, true} {
		var out strings.Builder
		var told []string
		l := report.New(&out, false, 0)
		l.OnCode = func(c report.Code) { told = append(told, c.ID) }
		sayGateLeft(l, projectUser, errors.New("waited a minute"))
		if !slices.Equal(told, []string{report.ShutdownLeft.ID}) || !strings.Contains(out.String(), report.ShutdownLeft.Msg()) ||
			strings.Contains(out.String(), report.ShutdownLeft.ForAdmin()) != projectUser {
			t.Errorf("a project user's %v: told %v:\n%s", projectUser, told, out.String())
		}
	}
}
