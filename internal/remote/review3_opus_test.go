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

// A project user's devopsy asks the door for each of its lines, and the command says the door's
// wait for the project's turn as it waits (cmd/devopsy's doorAsked): "Once the door has waited
// more than 2 seconds for its turn behind another request's line, the command says that it is
// waiting" (docs/activity.md). A release's, a rollback's, a restore's, a reload's and a sync's
// lines (their start, notes and end) are asked by their script, through --activity-write
// (activityHelpers), which then passes the door's words on on its stderr.
//
// Found in review 3 (kept failing until fixed): every script's call of the writer sends its
// stderr to /dev/null, with no token (activityWrite), so the asks a project user's operations
// make most, each waiting up to about 7 seconds, say nothing of their wait: the announced wait
// reaches only the asks a Go operation makes.
func TestReview3OpusAScriptsClaimSaysItsWait(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock: the record's lock")
	}
	dir := t.TempDir()
	bin, base := filepath.Join(dir, "bin"), filepath.Join(dir, "base")
	for _, d := range []string{bin, base} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const notice = "devopsy: waiting for another request's write to the server's activity log, up to 3 seconds"
	// The writer as a project user's runs: the door's wait for the project's turn passed on on its
	// stderr (doorAsked), a start then renaming its record as the real one does.
	fake := "#!/bin/sh\necho '" + notice + "' >&2\n[ \"$1 $2\" != \"" + ActivityWriteFlag + " start\" ] || mv \"$5" + activity.NewSuffix + "\" \"$5\"\nexit 0\n"
	if err := testfile.Write(filepath.Join(bin, "devopsy"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "set -eu\nbase=" + Quote(base) + "\n" + activityHelpers(activity.KindRelease, "shop/prod") +
		"act_start --release 1\nact_note " + activity.KindSwitch + " --release 1\nact_result ok\nact_end 0\n"
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if out, err := cmd.Output(); err != nil {
		t.Fatalf("%v:\n%s%s", err, out, stderr.String())
	}
	if n := strings.Count(stderr.String(), notice); n != 3 {
		t.Errorf("the start's, the note's and the end's waits said %d times, want 3:\n%s", n, stderr.String())
	}
}
