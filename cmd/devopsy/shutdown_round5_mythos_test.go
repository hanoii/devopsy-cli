package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/shutdown"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// noList is fakeShutdownDocker whose list of the running containers fails.
type noList struct{ *fakeShutdownDocker }

func (f noList) containers(ctx context.Context, ids []string) ([]shutdown.Container, error) {
	if ids == nil {
		return nil, errors.New("docker ps: exit status 1")
	}
	return f.fakeShutdownDocker.containers(ctx, ids)
}

// Review round 5 (Mythos), a bug: the start takes a closed gate for proof that the record it
// finds is that shutdown's own, written with every operation ended, and starts by id what it
// holds of a deploy user's environment where a cut is. A gate can be closed over a record no
// stop wrote under it: the stop closes the gate before it reads Docker and refuses after
// (Docker's list failing, the record not written), leaving a record an earlier start kept as it
// is; --reboot closes it before a shutdown that runs no stop (the stop's unit not active, a
// reset once the reboot was asked). The record is then from a time the gate was open, and an
// operation since (a sync into the environment, cut halfway) left its database down on half a
// copy: the start starts it by id. The same cause as the merge's
// (TestShutdownStartNeverStartsAnEarlierRecordsDatabaseOnAHalfCopy), on a path with no merge: a
// fix of the merge alone leaves it.
//
// Here a first start leaves app-prod's containers in the record and opens the gate; a sync into
// app-prod is then cut; the next shutdown's stop closes the gate and refuses, Docker's list
// failing; at the start after it, ad, the database, must not start.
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

// Review round 5 (Mythos), a bug: at a later start (the gate open, a record left: Docker
// restarted, or --server-setup run for W0017), the start reads what an operation under way
// wrote as what a cut left, since it reads the environment whoever holds its lock, and takes no
// lock itself. An export or a snapshot's take running there (its stop record written, the
// release lock held) reads as a cut: the project's recorded containers stay down, the line says
// an operation was cut there, and they leave the record, "to the cut's own settling". No cut
// is there to settle: the operation ends well and starts what it stopped itself, the recorded
// containers stay down, and with the record gone W0017 goes and no start tries them again.
//
// Here the record keeps whoami-prod's container, down, the gate open, and an export of
// whoami-prod runs: the start must keep the container in the record, for a start once the
// export ended.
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

// Review round 5 (Mythos), a bug: the gate's directory gone, or not the deploy user's with its
// mode, is a state of the ordered shutdown's item the apply puts right (setup.ShutdownFact's
// GateDir, StepShutdown changing), but no line says it: --server-info shows nothing wrong while
// no shutdown closes its gate there (the stop only warns in the journal, --reboot keeps its
// hold instead), and --server-setup asks to apply changes it lists none of.
func TestServerInfoSaysTheShutdownGatesDirectoryGone(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 {
		t.Fatalf("the setup (%d):\n%s", code, out)
	}
	dir := filepath.Join(host, setup.ShutdownGateDir)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the setup made no gate's directory: %v", err)
	}
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); strings.Contains(out, setup.ShutdownGateDir) {
		t.Fatalf("the gate's directory named with nothing wrong:\n%s", out)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); !strings.Contains(out, setup.ShutdownGateDir) {
		t.Errorf("the gate's directory gone, and --server-info names it nowhere:\n%s", out)
	}
	// The apply does put it right: the state is known, only not said.
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 {
		t.Fatalf("the setup again (%d):\n%s", code, out)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("the setup did not make the gate's directory again: %v", err)
	}
}
