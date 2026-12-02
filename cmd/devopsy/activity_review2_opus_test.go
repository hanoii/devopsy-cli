package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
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

// Review round 2 (Opus), a nit: a restart that leaves Docker down names what was not applied,
// the firewall and the activity log, but never the activity log's rotation, which is not
// applied either: the guard asks the log's facts (ActivityFact.Changes, which counts W0016's
// lines too, a change no root run makes) rather than what the log's run would do
// (activityActions and the rotation's text, as applyActivity decides), so the rotation goes
// unsaid and a count alone is said as a step not applied.
func TestServerSetupNamesTheRotationNotAppliedWithDockerDown(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	out, code := s.run([]string{"FAKE_RESTART_DOWN=1", remote.RestartWaitEnv + "=1"}, "@devopsy@one:", "--server-setup", "--yes")
	named := false
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "not applied") && strings.Contains(l, setup.ItemRotation) {
			named = true
		}
	}
	if code != 1 || !named {
		t.Errorf("the rotation not applied, unsaid (%d):\n%s", code, out)
	}
}

// Review round 2 (Opus), a nit: the log's root run marks its exit failed (ActivityFailed, "a
// step of the log failed, said: none of it is judged again") for the rotation's put too, so a
// rotation its check refuses leaves the log unjudged after the apply: here a chattr +a that
// exits 0 and sets nothing, which the check after the apply finds on its own, goes unsaid
// beside the rotation's failure. The rotation's failure is no step of the log's.
func TestServerSetupJudgesTheLogBesideARotationRefused(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "chattr"), "#!/bin/sh\nexit 0\n")
	out, code := s.run([]string{"FAKE_BAD_ROTATE=1"}, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root)
	if code != 1 || fileExists(filepath.Join(host, "append-only")) || !strings.Contains(out, "did not hold") {
		t.Errorf("a flag that did not hold, unjudged beside the rotation's failure (%d):\n%s", code, out)
	}
}

// Review round 2 (Opus), a nit: the apply's usage is written twice, in parseApply and in
// runServerSetupStep's refusal of a word it does not know, and the branch added
// --upgraded-from to the first only: the two drifted at their first change. One usage, used
// by both, names every word the apply takes.
func TestServerSetupStepUsageNamesEveryApplyWord(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	out, code := s.run(nil, remote.ServerSetupFlag, "bogus")
	if code != 2 || !strings.Contains(out, "--upgraded-from") {
		t.Errorf("(%d):\n%s", code, out)
	}
}
