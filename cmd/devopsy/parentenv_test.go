package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A child on another server gets nothing of its parent's server's instance and project .env:
// inherit: alone carries a value from another server, key by key. Neither a release, a sync
// nor a reload writes a shared/parent.env, and one an older devopsy wrote sets nothing.
func TestParentServerLevelsNotCopied(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	agent := []string{"DEVOPSY_SERVER_PROD=devopsy@one", "SSH_AUTH_SOCK=/tmp/agent.sock"}
	// Both fake servers share one release root: the project's .env is the parent's server's here.
	write(t, filepath.Join(s.root, "shop", ".env"), "PROJ=one\n", 0o600)
	copied := filepath.Join(s.root, "shop", "dev", "shared", "parent.env")
	for _, args := range [][]string{{"--release"}, {"--sync", "--yes"}, {"--release"}, {"--reload"}} {
		out, code := s.run(agent, append([]string{"@devopsy@two:dev"}, args...)...)
		if code != 0 || strings.Contains(out, "parent.env") {
			t.Fatalf("%s (%d):\n%s", strings.Join(args, " "), code, out)
		}
		if _, err := os.Stat(copied); err == nil {
			t.Fatalf("%s wrote a parent.env:\n%s", strings.Join(args, " "), readString(copied))
		}
	}
	// Left by an older devopsy, and linked into the release as it linked it.
	write(t, copied, "# devopsy: copied from devopsy@one:prod's instance and project .env\nLEFT=over\n", 0o600)
	if err := os.Symlink(copied, filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "parent.env")); err != nil {
		t.Fatal(err)
	}
	if out, code := s.run(agent, "@devopsy@two:dev", "--env"); code != 0 || strings.Contains(out, "LEFT") || !strings.Contains(out, "PROJ='one'") {
		t.Errorf("--env with a parent.env left (%d):\n%s", code, out)
	}
}

// --inherit into a child whose parent inherits nothing empties the child's shared/inherit.env;
// a write that fails on the server in its shell (its exit, no ssh error, no word of devopsy's
// there) is the operator's error, with the exit code, never one it does not have. Skipped as root, which writes into a read-only directory; the checks run
// as a plain user.
func TestInheritNothingFailureSaysItsExit(t *testing.T) {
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
	if code == 0 {
		t.Fatalf("--inherit went through with the child's shared/ read-only:\n%s", out)
	}
	if !strings.Contains(out, "devopsy: error: inherit: could not write @dev's inherited variables (") || strings.Contains(out, "%!") {
		t.Errorf("the failure says no exit code, or a formatting error of Go's (a nil error wrapped with %%w):\n%s", out)
	}
}
