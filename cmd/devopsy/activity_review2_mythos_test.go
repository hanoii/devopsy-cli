package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Bug (review round 2): whether the server keeps the append-only flag is read by the deploy
// user's lsattr on the log's directory (flagKept), which looks above it only when the
// directory is missing: one that is there and that the deploy user may not read answers as a
// server that keeps no flag. The facts then ask the root run for no flag, the run lifts the
// log's flag to give the log back (no chown passes it) and never sets it again, and the check
// after the apply, which now reads the directory, fails on a log that is not append-only.
//
// The steps of --server-setup-howto deploy-user lead there: the directory stays in the old
// deploy user's group (0751, nothing for others to read) and the log the old user's. Tried on
// Ubuntu 26.04 with the real lsattr, chattr and root script: the new deploy user's facts read
// the flag as unsupported, the run left the log without it, and the facts after read unset.
//
// Here one user is root and the deploy user (a host root), so the directory loses its owner's
// read bit, and the log is no longer the deploy user's by its mode.
func TestServerSetupFlagsALogInADirectoryTheDeployUserCannotRead(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	dir, log := filepath.Join(host, activity.Dir), filepath.Join(host, activity.Path)
	if err := os.Chmod(log, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o311); err != nil {
		t.Fatal(err)
	}
	// The test's directory is removed whatever the run left of this one.
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 || modeOf(dir) != os.ModeDir|0o751 || modeOf(log) != 0o640 || !fileExists(filepath.Join(host, "append-only")) {
		t.Errorf("the log put back in a directory the deploy user could not read (%d), its directory %v, the log %v, append-only %v, chattr asked:\n%s\n%s",
			code, modeOf(dir), modeOf(log), fileExists(filepath.Join(host, "append-only")), readString(filepath.Join(host, "chattr.log")), out)
	}
}
