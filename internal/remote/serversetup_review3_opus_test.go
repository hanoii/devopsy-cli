package remote

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Review round 3 (Opus), bug: a failure inside the log's step of ActivityRootScript (here its
// directory not made) calls refuse, which exits the whole run at once, so the rotation, an
// independent step (setup.StepRotation needs no StepActivity), is never put, said or judged,
// though the script's comment says it exits RootSaid "after the rest" and internals/activity.md
// says "a step that failed is not judged again, the other one is". The door's run, the same
// pattern, leaves the rest of the failed step and goes on to the next one.
func TestActivityRootScriptPutsTheRotationAfterTheLogFailed(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root makes a directory whatever its parent's mode")
	}
	// The path as it is, no link in it (macOS's /var), so safe_path takes it.
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	host, bin := filepath.Join(tmp, "host"), filepath.Join(tmp, "bin")
	lib := filepath.Join(host, "var", "lib")
	for _, d := range []string{lib, filepath.Join(host, "etc"), bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// /var/lib takes no new name (a read-only filesystem, a full disk): the log's directory is
	// not made.
	if err := os.Chmod(lib, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lib, 0o755) })
	if err := testfile.Write(filepath.Join(bin, "logrotate"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	owner := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	rotate := setup.LogrotateText("deploy", "adm", 10<<20, 366)
	c := exec.Command("sh", "-c", ActivityRootScript, "sh", host, owner, "deploy", "", rotate, "dir log")
	c.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH")+":/usr/sbin:/sbin")
	out, err := c.Output()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != RootSaid || !hasOutLine(string(out), ActivityLogFailed) {
		t.Fatalf("the log's step did not fail as the test means it to (%v):\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(host, activity.Dir)); err == nil {
		t.Fatal("the log's directory was made")
	}
	if !hasOutLine(string(out), ActivityPutRotate) {
		t.Errorf("the rotation, an independent step, was not put after the log's step failed:\n%s", out)
	}
	if b, err := os.ReadFile(filepath.Join(host, setup.LogrotateFile)); err != nil || string(b) != rotate {
		t.Errorf("%s: %v", setup.LogrotateFile, err)
	}
}

// hasOutLine says whether out has line as one of its lines.
func hasOutLine(out, line string) bool {
	for _, l := range strings.Split(out, "\n") {
		if l == line {
			return true
		}
	}
	return false
}
