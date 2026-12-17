package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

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
