package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 3 (opus3), bug: liveSession's new catch (sessionEnd.failed) takes
// remote.InterruptedExit, the 130 a steered session returns when its ssh ended of the
// operator's own interrupt (an ssh that does not keep the ignores: the operator's own
// ControlPath, a ProxyJump through a shared hop, a Go program as DEVOPSY_SSH_COMMAND), for a
// failure no error said: past the switch, once told the release goes on by itself, the operator
// is then told it failed (130) with no error of devopsy's. TestReleaseInterrupt's last case
// wants 130 and no error, and checks only the code.
func TestReviewOpus3InterruptedPastSwitchSaysNoFailure(t *testing.T) {
	t.Parallel()
	if exec.Command("/bin/sh", "-c", "PATH=/usr/bin:/bin tail --version").Run() != nil {
		t.Skip("the switch is known from the server log's marker, which needs GNU tail")
	}
	s := newSyncSetup(t)
	started := filepath.Join(t.TempDir(), "started")
	wrapper := filepath.Join(t.TempDir(), "ssh")
	fake := remote.Quote(strings.TrimPrefix(s.env[0], "DEVOPSY_SSH_COMMAND="))
	write(t, wrapper, "#!/bin/sh\n[ \"$1\" != -G ] || exec "+fake+" \"$@\"\nexec "+fake+" -o ControlPath="+remote.Quote(filepath.Join(t.TempDir(), "cm"))+" \"$@\"\n", 0o755)
	outFile, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "@slow", "--release", "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_SSH_MUX=1", "DEVOPSY_SSH_COMMAND="+wrapper, "FAKE_SLOW_RUN="+started)
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = outFile, outFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); !fileExists(started); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			_ = cmd.Process.Kill()
			t.Fatalf("never started:\n%s", readString(outFile.Name()))
		}
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP)
	_ = cmd.Wait()
	out := readString(outFile.Name())
	if code := cmd.ProcessState.ExitCode(); code != 130 || strings.Contains(out, "devopsy: error: ") {
		t.Errorf("interrupted during the run step, its ssh ending of the interrupt (%d), want 130 and no error:\n%s", code, out)
	}
	// The step goes on by itself there: it ends before the test's directories go.
	for start := time.Now(); time.Since(start) < startWait; time.Sleep(50 * time.Millisecond) {
		logs, _ := filepath.Glob(filepath.Join(s.root, "shop", "slow", "releases", "*", remote.ServerLogFile))
		if len(logs) > 0 && strings.Contains(readString(logs[0]), "deployed slowly") {
			break
		}
	}
}

// Review round 3 (opus3), bug: the catch c95e086 added (a session that fails with no error of
// devopsy's is said failed by the operator's devopsy) is liveSession's alone; a release that
// syncs runs its activation through runSyncSession, which has none, so the same failure (a
// plain command under the script's set -e, here a link on a disk with no free inode) still
// ends on the tool's words alone, the operator never told whether anything went live.
func TestReviewOpus3SyncReleaseFailedWithNoErrorSaid(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "ln"), "#!/bin/sh\ncase \"$*\" in *-sfn*"+remote.InheritFile+"*) echo \"ln: failed to create symbolic link: No space left on device\" >&2; exit 1 ;; esac\nexec /bin/ln \"$@\"\n", 0o755)
	var path string
	for _, kv := range s.env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = p
		}
	}
	out, code := s.run([]string{"PATH=" + bin + ":" + path}, "@dev", "--release")
	if code == 0 || s.current("dev") != "" || strings.Count(out, "devopsy: error: ") != 1 {
		t.Errorf("a release that syncs whose script failed with no error of devopsy's (%d), current %q:\n%s", code, s.current("dev"), out)
	}
}
