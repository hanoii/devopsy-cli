package main

import (
	"bufio"
	"bytes"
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
	"github.com/hanoii/devopsy-cli/internal/shutdown"
)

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

// Review round 6 (Mythos), a bug: a start that fails to read the record's containers ends with
// the record whole and opens the gate, though it started nothing: every other end that keeps the
// record whole (Docker not answering, a cut) keeps the gate closed, for the start that takes the
// record. A cut is among what fails that read: Docker's restart (the boot unit's PartOf=) or a
// shutdown, in the instant between the start's docker info and its inspect, ends the inspect by
// the start's context, and the start takes it for a failed read. The gate then stands open over
// a record no start took: the releases it held off begin with nothing started, and the next
// start (Docker's own, after its restart) finds no marked gate, so a deploy user's project where
// an operation was cut before the shutdown, which starts by id at every boot, stays down and
// leaves the record, with no W0017 and nothing to start it again.
//
// Here whoami-prod runs with a cut from before the shutdown; the start after the boot is cut
// while it reads the record's containers; the gate must stay closed, and the start after
// Docker's restart must start whoami-prod.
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

// Review round 6 (Mythos), a bug: the act reopens a gate it closed where no reboot follows, but
// says the failure first, and a write to a session that is gone ends it there: Go ends a program
// on SIGPIPE when a write to its stdout or stderr finds the pipe broken, and the act takes that
// signal for none of those it reopens the gate on (SIGHUP, SIGINT, SIGTERM). A reboot logind
// refuses (a block inhibitor taken since the check) whose session dropped while it asked, before
// the watcher's signal reaches the act, leaves the gate closed with no shutdown to follow: every
// release and sync waits 15 minutes and fails with W0017, until --server-setup.
func TestRebootNotAskedOpensTheGateWithItsSessionGone(t *testing.T) {
	t.Parallel()
	s, gate := rebootWithGate(t, true)
	s.set("runfail")
	cmd := s.cmd(remote.RebootStepFlag, "act", "1")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The session's stderr gone: nothing reads what the act says.
	w.Close()
	r.Close()
	_ = cmd.Wait()
	if s.rebooted() == "" || !strings.HasPrefix(stdout.String(), remote.RebootBoot+" ") {
		t.Fatalf("the act ended before it asked the reboot: %q, the root run %q", stdout.String(), s.rebooted())
	}
	if gateClosed(gate) {
		t.Errorf("the shutdown's gate left closed by a reboot not asked, the act ended by its write to a session gone: %q", stdout.String())
	}
}

// Review round 6 (Mythos), a bug: the stop says of every project an earlier record names, in an
// environment where an operation was cut, that its containers "an earlier start left down are
// out of the shutdown's record" and "stay down after the boot until the cut is settled",
// whether or not any of them is down (settledEarlier reads the cut of each earlier container's
// project, running or not). A record a cut start left whole names containers that start already
// started: they run, the stop records and stops them as any other, and the start after the boot
// starts them by id, so the warning in the shutdown's journal says the opposite of what happens.
//
// Here the record a cut start left whole names e1, which that start had started by id,
// whoami-prod's cut being from before the first shutdown: the stop records e1, and must say
// nothing of it left out.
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

// Review round 6 (Mythos), a bug: an environment still busy after the stop's wait is left
// running, the stop says, "the system kills their containers at the end of the shutdown, which
// cuts the change under way in each". The stop leaves out the containers of the environment's
// compose project alone (without), and then stops, among the containers of no project, the ones
// devopsy itself runs for that environment's operation (a sync's copy, an export's or a
// snapshot's read, an owners' step, labelled devopsy.env with its compose name): the change under
// way is cut by the stop, not by the system, and fails on its own path while the shutdown goes
// on, where the stop says, and docs/servers.md with it, that it is left to run.
//
// Here a sync into app-prod holds its lock past the stop's wait, its copy running in devopsy's
// own container: the stop must leave that container as it leaves app-prod's.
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

// Review round 6 (Mythos), a bug: the act opens again a gate it closed "where no shutdown
// follows", and takes the reboot asked for a shutdown that follows: from the ask on it handles
// no signal, so one ends it with the gate closed. Its own next lines know a reboot asked that
// does not come (the server still up past its bound, where it opens the gate): a session ended
// inside that bound (the operator's Ctrl-C on a reboot that seems stuck, a connection lost)
// ends the act by the watcher's signal before it gets there, and the gate stays closed on a
// server that stays up: every release and sync waits 15 minutes and fails with W0017, until
// --server-setup. Opening it wrongly costs nothing, the shutdown's stop closing it itself.
//
// Here the reboot is asked and never comes, and the act's session ends inside its bound: the
// gate must be open once the act is gone.
func TestRebootAskedAndCutOpensTheGateOnAServerStillUp(t *testing.T) {
	t.Parallel()
	s, gate := rebootWithGate(t, true)
	cmd := s.cmd(remote.RebootStepFlag, "act", "5")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	asked := false
	for sc := bufio.NewScanner(out); sc.Scan(); {
		if sc.Text() == remote.RebootAsked {
			asked = true
			break
		}
	}
	if !asked || !gateClosed(gate) {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("the act: asked %v, the gate closed %v: want the reboot asked under a closed gate", asked, gateClosed(gate))
	}
	// The session ends: the watcher's signal.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, out)
	_ = cmd.Wait()
	if gateClosed(gate) {
		t.Errorf("the shutdown's gate left closed by a reboot asked that did not come, its act ended by a signal on a server still up")
	}
}
