package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// Review round 4 (Opus), bug: under --upgrade, whose apply says its failures as warnings and
// exits 0, the metadata firewall's root run (remote.FirewallInstall, which --upgrade runs to
// load again the kind loaded) says its own failure as an error: its unit's failed load (an
// echoLine at ErrorLevel), and hostPut's failLine, which reads no $fail_level there. Round 3
// put SetupRootScript's and ActivityRootScript's failures at the apply's level, the rule
// naming every root run ("A root run says its failures at the apply's level"), but not this
// one. Here the loader's mode is lost, so --upgrade loads it again, and iptables-restore fails.
func TestUpgradeSaysTheFirewallsFailureAsAWarning(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	write(t, filepath.Join(filepath.Dir(s.root), "home", "server.yaml"), "devopsy: 0.1.0\n", 0o600)
	firewallLoaded(t, host, false)
	if err := os.Chmod(filepath.Join(host, remote.FirewallScript), 0o644); err != nil {
		t.Fatal(err)
	}
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "iptables-restore"), "#!/bin/sh\nexit 1\n")
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || !strings.Contains(out, "did not load devopsy's firewall") {
		t.Fatalf("the firewall's failed load not said (%d):\n%s", code, out)
	}
	if strings.Contains(out, "devopsy: error: ") {
		t.Errorf("an error said by an --upgrade that exits %d:\n%s", code, out)
	}
}

// Review round 4 (Opus), bug: an apply run as W0016's fix whose own line the log does not take
// either warns that W0016 stands with one fix, to free the disk that holds /var/lib/devopsy,
// whatever kept the line out. Where the apply refused the log's path (here a pipe at the log),
// that refusal, said above with its own fix, is why: the disk has nothing to do with it, and
// the warning sends the admin to the wrong place. Docker down since the restart (the log's
// step not applied) and a failure of the log's own step say the same.
func TestServerSetupW0016FixFollowsWhatKeptTheLineOut(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	write(t, filepath.Join(filepath.Dir(s.root), "home", activityUnwritten), "xx", 0o600)
	if err := os.Remove(filepath.Join(host, setup.SysctlFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(host, activity.Path)); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(host, activity.Path), 0o640); err != nil {
		t.Fatal(err)
	}
	out, _ := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if !strings.Contains(out, "is no file of its own") || !strings.Contains(out, "this apply's line was not taken either") {
		t.Fatalf("the control: the log's path refused, W0016 said again:\n%s", out)
	}
	if strings.Contains(out, "free the disk") {
		t.Errorf("W0016's fix sends to the disk while the log's path was refused:\n%s", out)
	}
}

// Review round 4 (Opus), bug: the mark's run, made after Docker's restart was not confirmed,
// is said after that failure only by its stdout lines (rootSetupRun with no line writer, its
// lines said once report.Fail said the failure); its stderr goes to the terminal as the run
// prints it (quietQueued, nothing queued), so what the mark's run says of its own failure (here
// the shell's line on reboot-required.pkgs, a directory) shows before the failure it follows
// from, against round 3's rule that such a run is said after it.
func TestServerSetupMarkRunSaidAfterTheRestartFailed(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if err := os.MkdirAll(filepath.Join(host, remote.RebootRequired+".pkgs"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code := s.run([]string{"FAKE_RESTART_STUCK=1", remote.RestartWaitEnv + "=1"}, "@devopsy@one:", "--server-setup", "--yes")
	failed, mark := strings.Index(out, "Docker's restart did not end in a second"), strings.Index(out, remote.RebootRequired+".pkgs")
	if code != 1 || failed < 0 || mark < 0 {
		t.Fatalf("the control: the restart not confirmed, the mark's run failing on its own words (%d):\n%s", code, out)
	}
	if mark < failed {
		t.Errorf("the mark's run said before the failure it follows from:\n%s", out)
	}
}
