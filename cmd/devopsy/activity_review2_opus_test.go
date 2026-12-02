package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// Review round 2 (Opus), a bug: flagKept judges whether the server keeps the append-only flag
// by lsattr on the log's directory, and takes a directory the deploy user may not read (a mode
// changed to 0711 or 0700, or 0751 in another user's group, as after a change of deploy user)
// for one whose filesystem keeps no flag. The facts then say the server keeps none, the root
// run gives the directory back and leaves the flag unset (lifting it first when it gives the
// log back too), and the check after it, reading the directory again, finds the log not
// append-only: the first --server-setup fails with "what was applied did not hold", the next
// one sets the flag. A directory devopsy gives back is one whose flag it sets in the same run.
func TestServerSetupSetsTheFlagInADirectoryItCannotRead(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	dir := filepath.Join(host, activity.Dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Root's (the test's user, under a host root), and not for its group or others to read:
	// here the owner's own read bit is off too, so the deploy user, the same user, reads no
	// flag on it.
	if err := os.Chmod(dir, 0o311); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root)
	if code != 0 || strings.Contains(out, "did not hold") || !fileExists(filepath.Join(host, "append-only")) || modeOf(dir) != os.ModeDir|0o751 {
		t.Errorf("a log directory the deploy user could not read, given back (%d), flag set %v:\n%s", code, fileExists(filepath.Join(host, "append-only")), out)
	}
}

// Review round 2 (Opus), security: a log directory that is root's but others may write (0777,
// by hand or another tool) is taken as one whose mode differs (DirWrong), never refused: the
// root run shuts it (0751) and keeps every name others put in it (a log of their own whose
// descriptor they hold open, rotated files with lines they wrote, which --activity shows as
// devopsy's), and it judges the log in it before it shuts the directory, so a name swapped in
// between leads its chown and chmod elsewhere. Only root's directory no other user may write
// is root's to take, as only root's is (another's "may hold names its owner put there"), and as
// the directories above it are judged (swappable, safe_path).
func TestServerSetupRefusesALogDirectoryOthersMayWrite(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	dir := filepath.Join(host, activity.Dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	// A name another user put there before devopsy took the directory.
	planted := filepath.Join(dir, "activity.log.1")
	write(t, planted, `{"t":"2026-12-01T00:00:00.000Z","kind":"server-setup","phase":"end","result":"ok","msg":"forged"}`+"\n", 0o644)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root)
	if code != 1 || modeOf(dir) != os.ModeDir|0o777 || fileExists(filepath.Join(host, activity.Path)) || fileExists(filepath.Join(host, setup.LogrotateFile)) {
		t.Errorf("a log directory others may write, taken (%d), now %v:\n%s", code, modeOf(dir), out)
	}
}
