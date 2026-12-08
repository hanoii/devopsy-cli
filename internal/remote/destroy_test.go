package remote

import (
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

// Every script with a gate taking an ack ignores SIGPIPE from its operation's start to that gate
// (untilAckGate, undone by the gate), so a session gone while it waits for its locks is the
// gate's to find, cancelled, never a death at a line it writes: each such script is here, and a
// new caller of lockedGate with an ack fails until it is.
func TestAckGatesIgnorePipeUntilTheGate(t *testing.T) {
	t.Parallel()
	tg := &Target{Name: "prod", Host: "vm1", Path: "shop/prod"}
	scripts := map[string]string{
		"a destroy":             DestroyScript(tg, "shop-prod"),
		"a removal of releases": ReleasesRemoveScript(tg, "shop-prod", []string{"20261208120000"}, false),
	}
	callers := 0
	for _, f := range sources.Go(t, false) {
		callers += strings.Count(string(f.Data), "lockedGate(true,")
	}
	if callers != len(scripts) {
		t.Errorf("%d scripts call lockedGate with an ack, %d checked here", callers, len(scripts))
	}
	for name, s := range scripts {
		start, from, gate, back := strings.Index(s, "\nact_start"), strings.Index(s, untilAckGate), strings.Index(s, "lg_ack="), strings.Index(s, "trap - PIPE")
		if start < 0 || from < start || gate < from || back < gate {
			t.Errorf("%s: act_start at %d, SIGPIPE ignored at %d, its gate at %d, given back at %d", name, start, from, gate, back)
		}
	}
}
