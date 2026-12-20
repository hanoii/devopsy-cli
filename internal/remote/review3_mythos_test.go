package remote

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// A project user's command waits for the door to write each of its claims, and says so once the
// wait goes on: its devopsy passes the door's wait on to its own stderr as it comes (cmd/devopsy's
// doorAsked, askActivity). An operation's start, notes and end are its script's claims, written
// by the script's writer (act_start, act_note, act_end), so what that writer says while its door
// waits reaches the session, as every wait's line does.
//
// Found in review 3 (a bug, kept failing until fixed): round 2's "an ask's wait is announced"
// reaches the lines devopsy writes in Go alone. Every script's call of the writer sends its
// stderr to /dev/null and gives it no token (activityWrite, so that a gone session's full buffers
// never hold it), so the wait of each claim of an operation's script, about 7 seconds a claim at
// most, is said to nobody, where docs/activity.md says the command says that it is waiting. The
// writer here is a fake that says the wait's line as a project user's devopsy does
// (cmd/devopsy's TestProjectUserAsksTheDoorForALine holds that it does).
func TestReview3MythosAScriptsClaimSaysItsWait(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock: the record's lock")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	const notice = "devopsy: waiting for another request's write to the server's activity log, up to 3 seconds"
	// The server's devopsy: its writer says its door's wait on its stderr, as it comes.
	fake := "#!/bin/sh\ncase \"$1\" in\n" + ActivityWriteFlag + ") echo " + Quote(notice) + " >&2 ;;\nesac\nexit 0\n"
	if err := testfile.Write(filepath.Join(bin, "devopsy"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, calls := range map[string]string{
		"start": "act_start --release 20261201120000\n",
		"note":  "act_note " + activity.KindSwitch + " --release 20261201120000\n",
		"end":   "act_started=1\nact_result " + activity.ResultOK + "\nact_end 0\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := filepath.Join(dir, name)
			if err := os.Mkdir(base, 0o755); err != nil {
				t.Fatal(err)
			}
			script := "set -eu\nbase=" + Quote(base) + "\n" + activityHelpers(activity.KindRelease, "shop/prod") + calls
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
			var said bytes.Buffer
			cmd.Stderr = &said
			if err := cmd.Run(); err != nil {
				t.Fatalf("the script: %v\n%s", err, said.String())
			}
			if !strings.Contains(said.String(), notice) {
				t.Errorf("a script's %s whose door waits said nothing in its session: %q", name, said.String())
			}
		})
	}
}
