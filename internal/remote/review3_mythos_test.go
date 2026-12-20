package remote

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// A line a server script asks for (an operation's start, notes and end, through act_start,
// act_note and act_end) waits for the door in silence: the script's call of the writer sends its
// stderr to /dev/null with no token (activityWrite), so a gone session's full buffers never hold
// it, and whatever the writer says of its wait reaches no session. Its wait is bounded by the
// writer's ask itself (cmd/devopsy's doorAsked, TestAnAskEndsWithinItsBound), about 7 seconds;
// the lines devopsy writes itself announce theirs.
//
// Found in review 3: the docs said every claim's wait was announced; script asks staying silent
// was decided, and the docs now say so.
func TestReview3MythosAScriptsClaimWaitsInSilence(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock: the record's lock")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	const notice = "devopsy: waiting for the server's activity log, up to 7 seconds"
	// The server's devopsy: its writer says its wait on its stderr, as a project user's
	// devopsy's says it past its quiet time.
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
			if said.Len() != 0 {
				t.Errorf("a script's %s whose door waits said in its session: %q", name, said.String())
			}
		})
	}
}
