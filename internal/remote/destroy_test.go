package remote

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/sources"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// What a cut destroy left moved aside is noted before its removal is said: a say that fails (its
// session gone, as a Ctrl-C at the operator leaves it) still leaves the note of a directory that
// went.
func TestMovedAsideRemovalNotedBeforeItIsSaid(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock: the record's lock")
	}
	dir := t.TempDir()
	base, records, bin, calls := filepath.Join(dir, "base"), filepath.Join(dir, "records"), filepath.Join(dir, "bin"), filepath.Join(dir, "calls")
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	moved := base + ".rm." + strconv.Itoa(gone.Process.Pid)
	for _, d := range []string{filepath.Join(moved, "shared"), records, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The server's devopsy: what the script's writer is asked, every --say failing as a write to
	// a session gone does.
	fake := "#!/bin/sh\ncase \"$1\" in\n" + SayFlag + ") exit 1 ;;\n" + ActivityWriteFlag + ") shift; printf '%s\\n' \"$*\" >>" + Quote(calls) + " ;;\nesac\nexit 0\n"
	if err := testfile.Write(filepath.Join(bin, "devopsy"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "set -eu\nbase=" + Quote(base) + " act_dir=" + Quote(records) + "\n" + NoExit255 +
		activityHelpersIn(activity.KindDestroy, "shop/prod", `"$act_dir"`) + "act_start\n" + removeMoved
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, _ := cmd.CombinedOutput()
	if _, err := os.Stat(moved); !os.IsNotExist(err) {
		t.Fatalf("what a cut destroy left moved aside stayed (%v):\n%s", err, out)
	}
	if !strings.Contains(readFile(calls), "note "+activity.KindMovedRemoved) {
		t.Errorf("%s removed with no %s note, its say failing; the writer was asked:\n%s", moved, activity.KindMovedRemoved, readFile(calls))
	}
}

// Every script that calls lockedGate with an ack is one TestActivityOfAGateWithItsSessionGone (in
// cmd/devopsy) runs with its session gone, ending cancelled through untilAckGate: a new caller
// fails here until it is added there.
func TestAckGatesEachRunWithTheirSessionGone(t *testing.T) {
	t.Parallel()
	callers := map[string]bool{}
	for _, f := range sources.Go(t, false) {
		if strings.Contains(string(f.Data), "lockedGate(true,") {
			callers[filepath.Base(f.Path)] = true
		}
	}
	if want := map[string]bool{"destroy.go": true, "releases.go": true}; !maps.Equal(callers, want) {
		t.Errorf("the files calling lockedGate with an ack: %v, the session-gone test runs %v", callers, want)
	}
}
