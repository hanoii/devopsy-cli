package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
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
