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

// Review round 2, bug: a refusal on a mark (markRefusal: a release's, a rollback's and a
// reload's partialGuard) and a reload's refusal of a cut activation (cutRefusal) say their error
// first and set the activity's result after it, so a say that fails (its session gone, as a
// write to a gone session fails) ends the script under set -e with no result set: its end is
// failed, never refused. Internals' rule: a result is set before what the script says of it.
func TestReview2RefusalsSetTheirResultBeforeTheySay(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock: the record's lock")
	}
	tg := &Target{Name: "prod", Host: "vm1", Path: "shop/prod"}
	for name, c := range map[string]struct {
		file, text, refusal string
	}{
		"mark": {SyncIncompleteFile, IncompleteLine("2026-12-01 14:02:11", "vm1:prod", IncompleteCopy, "the sync was cut"),
			markRefusal(tg, "nothing reloaded", syncFixes(tg), actRefused("exit 1"))},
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

// Review round 2, bug: an operation's record is made with the session's umask (act_start's
// `: >>`), 0644 under sshd's usual 022, while it holds what the log keeps to the deploy user
// and adm (the log 0640, a project user's --activity refused): the session's claims (by, from,
// run), its op and login, readable by any user who can reach the environment's directory. The
// server's log of a release is made 077 for the same reason.
func TestReview2RecordKeptFromOthers(t *testing.T) {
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
