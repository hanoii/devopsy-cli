package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// A refusal on a mark (markRefusal, a release's, a rollback's and a reload's partialGuard) and a
// reload's refusal of a cut activation (cutRefusal) set the activity's result before they say
// why: a say that fails (its session gone) ends the script under set -e refused all the same.
func TestRefusalsSetTheirResultBeforeTheySay(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock: the record's lock")
	}
	tg := &Target{Name: "prod", Host: "vm1", Path: "shop/prod"}
	for name, c := range map[string]struct {
		file, text, refusal string
	}{
		"mark": {SyncIncompleteFile, IncompleteLine("2026-12-01 14:02:11", "vm1:prod", IncompleteCopy, "the sync was cut"),
			markRefusal(tg, "nothing reloaded", syncFixes(tg), activity.ResultRefused, "exit 1")},
		"cut": {ActivatingFile, "r2\trelease\tr1\t\n", cutRefusal(tg)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			base := filepath.Join(dir, "base")
			if err := os.MkdirAll(base, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := testfile.Write(filepath.Join(base, c.file), []byte(c.text), 0o600); err != nil {
				t.Fatal(err)
			}
			// The server's devopsy: its writer's calls logged, every --say failing as on a session
			// gone.
			calls := filepath.Join(dir, "calls")
			fake := "#!/bin/sh\ncase \"$1\" in\n--say) exit 1 ;;\n" + ActivityWriteFlag + ") shift; printf '%s\\n' \"$*\" >>" + Quote(calls) + " ;;\nesac\nexit 0\n"
			if err := os.Mkdir(filepath.Join(dir, "bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := testfile.Write(filepath.Join(dir, "bin", "devopsy"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			script := "set -eu\nbase=" + Quote(base) + "\n" + readMark + NoExit255 + activityHelpers(activity.KindReload, tg.Path) + "act_start\n" + c.refusal + "echo went on\n"
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":/usr/bin:/bin")
			out, _ := cmd.CombinedOutput()
			var end string
			for _, l := range strings.Split(readFile(calls), "\n") {
				if strings.HasPrefix(l, "end ") {
					end = l
				}
			}
			if !strings.Contains(end, "--result "+activity.ResultRefused) {
				t.Errorf("a refusal whose say failed ended as %q, want refused:\n%s", end, out)
			}
		})
	}
}

// A release with release snapshots on a server that keeps one release is refused before anything
// changed (releaseSnapshotSetup), its result set before it says why, as every refusal's.
func TestKeepRefusalSetsItsResultBeforeItSays(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock: the record's lock")
	}
	on := &Target{Name: "prod", Host: "h", Path: "app/prod", Mode: ModeImage, SnapshotsRelease: SnapshotSetting{Enabled: true, Keep: 1}}
	dir := t.TempDir()
	base, bin, calls := filepath.Join(dir, "base"), filepath.Join(dir, "bin"), filepath.Join(dir, "calls")
	rel := filepath.Join(base, "releases", "2")
	for _, d := range []string{rel, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The server's devopsy: what the script's writer is asked, and an error's --say failing, as
	// a write to a session gone does.
	fake := "#!/bin/sh\ncase \"$1\" in\n" + SayFlag + ") [ \"$2\" != error ] || exit 1 ;;\n" + ActivityWriteFlag + ") shift; printf '%s\\n' \"$*\" >>" + Quote(calls) + " ;;\nesac\nexit 0\n"
	if err := testfile.Write(filepath.Join(bin, "devopsy"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "set -eu\nroot=" + Quote(dir) + " base=" + Quote(base) + " rel=" + Quote(rel) + " snaps=" + Quote(filepath.Join(base, "snapshots")) + " id=2 prev=releases/1 keep=1 max_keep=5\n" +
		NoExit255 + activityHelpers(activity.KindRelease, on.Path) + "act_start --release 2\nact_ph=images\n" + NotLive + releaseSnapshotSetup(on, "app-prod", false) + "echo went on\n"
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, _ := cmd.CombinedOutput()
	end := ""
	for _, l := range strings.Split(readFile(calls), "\n") {
		if strings.HasPrefix(l, "end ") {
			end = l
		}
	}
	if code := cmd.ProcessState.ExitCode(); code == 0 || strings.Contains(string(out), "went on") {
		t.Fatalf("a server keeping one release was not refused (%d):\n%s", code, out)
	}
	if !strings.Contains(end, "--result "+activity.ResultRefused) {
		t.Errorf("the keep refusal whose say failed ended as %q, want refused:\n%s", end, out)
	}
}

// An operation's record is made 0600 whatever the session's umask (act_start): it holds what the
// log keeps from other users, the session's claims (by, from, run), its op and login.
func TestRecordKeptFromOthers(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock: the record's lock")
	}
	dir := t.TempDir()
	base := filepath.Join(dir, "base")
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(base, 0o755); err != nil {
		t.Fatal(err)
	}
	// The writer's start as the real one ends it: the new name renamed to the record's.
	fake := "#!/bin/sh\n[ \"$1 $2\" != \"" + ActivityWriteFlag + " start\" ] || mv \"$5" + activity.NewSuffix + "\" \"$5\"\nexit 0\n"
	if err := testfile.Write(filepath.Join(dir, "bin", "devopsy"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "umask 022\nset -eu\nbase=" + Quote(base) + "\n" + activityHelpers(activity.KindRelease, "shop/prod") + "act_start --release 1\n[ -n \"$act_started\" ] && echo \"$act_rec\"\n"
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":/usr/bin:/bin")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	fi, err := os.Stat(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("no record: %v\n%s", err, out)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		t.Errorf("the record is %v: others read the session's claims", fi.Mode().Perm())
	}
}
