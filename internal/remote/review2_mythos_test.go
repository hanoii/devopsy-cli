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

// Review round 2 (Mythos), bug: a release with release snapshots on a server that keeps one
// release is refused before anything changed (releaseSnapshotSetup), its error said first and
// its result set after it, by not_live: a say that fails (its session gone as it is written)
// ends the script under set -e before the result is set, and the end is written as failed in
// its images step, never refused. One more site of the rule a mark's and a cut's refusals
// break: a result is set before what the script says of it.
func TestReview2KeepRefusalSetsItsResultBeforeItSays(t *testing.T) {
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
