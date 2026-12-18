package main

import (
	"bufio"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/shutdown"
)

// Review round 5 (Opus), a bug: the stop stops the projects of an environment still busy past
// its wait, and leaves their containers out of the record, so no start brings them back. An
// operation under way that changed nothing live, a release still uploading or building before
// its switch, or a sync whose push the gate itself holds off while its holder holds the
// child's lock, leaves no cut there: after the boot the project stays down, with no W0017, no
// cut in --status, and no line of the start saying why, where a crash, or the shutdown before
// the ordered one, brought it back by Docker's policy. A container the stop stopped is never
// left down with nothing to start it again (internals/server-setup.md, Shutdown).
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

// Review round 5 (Opus), a bug: a deploy user's project where a cut is starts by its recorded
// containers' ids at the start that opens a closed gate, on the ground that the stop waited for
// what ran, so the cut is from before the shutdown and the record holds what ran then. The stop
// also merges an earlier record's containers that do not run, and those may be kept from a
// start that opened the gate since: an operation run on that environment after that start (a
// sync into it, cut halfway) leaves its database down on half a copy, the stop records it again
// from the earlier record, and the next start starts it by id. The record forgets why a
// container was kept, round 4's finding, through the merge.
//
// Here the start after a first shutdown leaves app-prod down (compose and Docker both refuse
// it), so the record keeps a1 and ad and the gate opens; a sync into app-prod is then cut
// halfway; at the next shutdown and start, ad, the database, must not start.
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

// Review round 5 (Opus), a bug: the start opens the gate only once every project's start ended,
// a project user's given no priority included, which no group waits for. A project user's
// compose start that waits on a dependency's health for as long as it stays starting (a
// healthcheck failing inside a long start_period) holds the gate closed to the start's bound,
// 14 minutes: every release, sync and other change of the deploy user's waits on that project
// user after each boot, though all the deploy user's projects started long before. No project
// user may hold the server.
//
// Here blog-prod's start, a project user's with no priority, hangs; once the deploy user's
// projects and the loose containers started, the gate opens within seconds (the group's wait is
// short here, so a fix that bounds a project user's start by it passes too).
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

// rebootWithGate is a server for --reboot whose ordered shutdown made its gate's directory, and,
// with boot, enabled its boot unit.
func rebootWithGate(t *testing.T, boot bool) (*rebootServer, string) {
	t.Helper()
	s := newRebootServer(t)
	if err := os.MkdirAll(filepath.Join(s.host, setup.ShutdownGateDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if boot {
		write(t, filepath.Join(s.host, setup.BootUnitLink), "", 0o644)
	}
	return s, filepath.Join(s.host, setup.ShutdownGate)
}

// Review round 5 (Opus), a bug: --reboot closes the gate wherever its directory is, and only the
// boot unit opens it. Where the boot unit is not enabled (disabled by hand, its units removed),
// the stop refuses ("nothing would start the containers again") and leaves the gate as it is,
// and nothing opens it after the boot: every release and sync then waits 15 minutes and fails
// with W0017, until --server-setup. A gate is never closed where no start opens it.
func TestRebootClosesNoGateWithoutABootUnit(t *testing.T) {
	t.Parallel()
	s, gate := rebootWithGate(t, false)
	s.set("shutdown")
	s.step("act", "3")
	if gateClosed(gate) {
		t.Errorf("the reboot closed the shutdown's gate on a server whose boot unit is not enabled: nothing opens it after the boot")
	}
}

// Review round 5 (Opus), a bug: a reboot asked that does not come (the server still up past the
// act's bound) fails, saying so, and leaves the gate it closed closed, though no shutdown, and
// so no start, follows: every release and sync waits 15 minutes and fails with W0017 until
// --server-setup. Before the gate, the act's hold ended with it.
func TestRebootNotDownOpensTheGate(t *testing.T) {
	t.Parallel()
	s, gate := rebootWithGate(t, true)
	out, errs, code := s.step("act", "1")
	if code != 1 || !strings.HasSuffix(out, remote.RebootAsked+"\n"+remote.RebootFailed+"\n") {
		t.Fatalf("act (%d): %q\n%s", code, out, errs)
	}
	if gateClosed(gate) {
		t.Errorf("the shutdown's gate left closed by a reboot that did not come:\n%s", errs)
	}
}

// Review round 5 (Opus), a bug: a reboot not asked opens the gate whether or not the act closed
// it. Run while the start after a boot still runs, the gate closed since the shutdown before,
// a reboot logind refuses (a block inhibitor taken since the check) opens the gate under that
// start: a release or a sync waiting for it begins while the start starts what the record
// holds, and a sync cut before the start reaches its environment has that environment's
// database started by id, the start taking the cut for one from before the shutdown.
func TestRebootNotAskedKeepsAGateItFoundClosed(t *testing.T) {
	t.Parallel()
	s, gate := rebootWithGate(t, true)
	write(t, gate, "", 0o644)
	s.set("runfail")
	if out, errs, code := s.step("act", "1"); code != 1 || !strings.HasSuffix(out, remote.RebootFailed+"\n") {
		t.Fatalf("act (%d): %q\n%s", code, out, errs)
	}
	if !gateClosed(gate) {
		t.Errorf("a reboot not asked opened the shutdown's gate it found closed, the start after a shutdown still under way")
	}
}

// Review round 5 (Opus), a bug: where the gate's directory is, the act lets go of its whole hold
// before it asks the reboot, the setup's apply lock with the environments' locks, though the
// stop waits only for the environments': an apply started once the reboot was asked runs into
// the shutdown (TestRebootActHoldsTheSetupWithNoRecord keeps it waiting where no gate is).
func TestRebootActHoldsTheSetupWithTheGate(t *testing.T) {
	t.Parallel()
	s, _ := rebootWithGate(t, true)
	cmd := s.cmd(remote.RebootStepFlag, "act", "3")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	sc := bufio.NewScanner(out)
	for sc.Scan() && sc.Text() != remote.RebootAsked {
	}
	record := setup.RecordPath(filepath.Join(s.config, remote.ConfigFile))
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := os.OpenFile(setup.LockPath(record), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if ok, _ := tryFlock(l, syscall.LOCK_EX); ok {
		t.Error("a setup took its lock while the reboot's act, its gate closed, held the server")
	}
	_, _ = io.Copy(io.Discard, out)
}
