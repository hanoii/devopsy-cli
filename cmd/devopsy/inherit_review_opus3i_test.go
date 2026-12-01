package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Review round 3 (opus3i), bug: a child's first release that syncs says the firewall's W0001
// twice, since its inherit write and its upload each run --server-ready, which says the one
// word on the setup a release says (warnReleaseFirewall). Once is the release's word.
func TestReviewOpus3iFirstReleaseThatSyncsSaysTheFirewallOnce(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	firewallLoaded(t, host, false)
	// Loaded, then wiped (TestServerReadyWarnsOfAWipedFirewall): every release says W0001.
	if err := os.Remove(filepath.Join(host, "fw.iptables.jumps")); err != nil {
		t.Fatal(err)
	}
	s.releaseProd(nil)
	out, code := s.run(nil, "@dev", "--release")
	if n := strings.Count(out, "W0001"); code != 0 || n != 1 {
		t.Errorf("a child's first release that syncs (%d) said W0001 %d times, want once:\n%s", code, n, out)
	}
}

// Review round 3 (opus3i), bug: a write of what a child inherits that fails in its shell (here
// shared/ read-only, a full disk alike), not by a refusal devopsy said, ends with no error line:
// the command fails (exit 1) and its one word of devopsy's is info (saidAbove), as if a
// --say error had come above. Main's TestInheritNothingFailureSaysItsExit checked for
// "devopsy: error: could not empty"; the branch's version checks the words alone.
func TestReviewOpus3iInheritWriteShellFailureSaysAnError(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	s.logs()
	shared := filepath.Join(s.root, "shop", "dev", "shared")
	if err := os.Chmod(shared, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shared, 0o755) })
	out, code := s.run(nil, "@dev", "--inherit")
	if code == 0 || !strings.Contains(out, "devopsy: error: ") {
		t.Errorf("--inherit failed in the write's shell (%d) with no error of devopsy's:\n%s", code, out)
	}
}
