package main

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A run recorded while its user's end runs keeps its record, or is ended by that end: the next
// end of the user's finds it.
//
// The bug this proves: endDoorRuns lists the records once, ends those runs, then removes the
// whole directory (os.RemoveAll), so a run recorded between the listing and the removal, which
// that end did not end, loses its record and no later end of its user ends it. The window is the
// end's grace (a second) whenever a recorded run does not end at its SIGTERM, as a compose
// stalled on its own pipe does not.
func TestARunRecordedDuringItsUsersEndStaysRecorded(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("a run's start is read from /proc")
	}
	base := t.TempDir()
	dir := filepath.Join(base, "runs", "devopsy-shop")
	termed := filepath.Join(base, "termed")
	// A run that says when the end's SIGTERM reached it and outlives it, so the end waits its
	// grace: its child tells its pid, and the run goes on as a sleep under the same pid.
	first := exec.Command("sh", "-c", `trap 'echo >"$0"' TERM; sleep 60 & echo $!; wait; exec sleep 60`, termed)
	out, err := first.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	firstDone := make(chan struct{})
	defer func() {
		_ = first.Process.Kill()
		<-firstDone
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(child, syscall.SIGKILL) }()
	go func() {
		_ = first.Wait()
		close(firstDone)
	}()
	if _, err := recordDoorRun(dir, first.Process.Pid); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- endDoorRuns(dir) }()
	// The end listed its runs: its SIGTERM reached the first.
	for start := time.Now(); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(termed); err == nil {
			break
		}
		if time.Since(start) > startWait {
			t.Fatal("the end's SIGTERM did not reach the recorded run")
		}
	}
	// A second run starts while the end waits for the first, and records itself as the door does.
	second := exec.Command("sleep", "60")
	if err := second.Start(); err != nil {
		t.Fatal(err)
	}
	secondDone := make(chan struct{})
	go func() {
		_ = second.Wait()
		close(secondDone)
	}()
	defer func() {
		_ = second.Process.Kill()
		<-secondDone
	}()
	if _, err := recordDoorRun(dir, second.Process.Pid); err != nil {
		t.Fatalf("a run that starts while its user's end runs is not recorded: %v", err)
	}
	select {
	case err := <-ended:
		t.Fatalf("the end returned (%v) before the second run was recorded: nothing was checked", err)
	default:
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(startWait):
		t.Fatal("the end did not return")
	}
	if !processAlive(second.Process.Pid) {
		// Ended by that end: nothing is left to find.
		return
	}
	if start, ok := doorRuns(dir)[second.Process.Pid]; !ok || !sameProcess(second.Process.Pid, start) {
		t.Errorf("a run recorded while its user's end ran still runs and is recorded no more (%q, recorded %v): no later end of the user's ends it", start, ok)
	}
}

// The door records its run in the deploy user's own directory, never in one its caller's
// environment names, as it reads its config (TestDoorIsAnsweredBeforeAnyProject).
//
// The bug this proves: runDoor records its run (recordDoorRun, under remote.DoorDir) before it
// leaves its caller's environment (doorEnvironment), so where the door's sudo keeps
// DEVOPSY_HOME, XDG_CONFIG_HOME or HOME, the record is made as the deploy user wherever the
// caller says (its directories made, files named as pids removed there), and never where the
// user's end looks: the run is not ended with its user.
func TestTheDoorRecordsItsRunNowhereItsCallerNames(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("a run is recorded by its start, read from /proc")
	}
	const who = "devopsy-grant"
	devopsyHome, xdg, home := t.TempDir(), t.TempDir(), t.TempDir()
	for _, c := range []struct {
		env  []string
		runs string
	}{
		{[]string{"DEVOPSY_HOME=" + devopsyHome}, filepath.Join(devopsyHome, "door", "runs")},
		{[]string{"DEVOPSY_HOME=", "XDG_CONFIG_HOME=" + xdg}, filepath.Join(xdg, "devopsy", "door", "runs")},
		{[]string{"DEVOPSY_HOME=", "XDG_CONFIG_HOME=", "HOME=" + home}, filepath.Join(home, ".config", "devopsy", "door", "runs")},
	} {
		out, _ := runDevopsy(t, t.TempDir(), append(c.env, "SUDO_USER="+who), doorFlag, "request", "/nonexistent", "ps")
		if !strings.Contains(out, "refused: "+who+" is not a project user here") {
			t.Fatalf("the control: the door answers past its record, for a user the deploy user's config does not name (%s):\n%s", c.env[len(c.env)-1], out)
		}
		if _, err := os.Stat(c.runs); err == nil {
			t.Errorf("the door recorded its run under %s, which its caller's environment named (%s)", c.runs, c.env[len(c.env)-1])
		}
	}
}

// The door refuses to run under a CPU time limit of its caller's that it cannot lift, as under
// a file size limit (doorLimits), in a helper process whose limit is set for good
// (openFilesHelper).
//
// The bug this proves: sudo hands the door its caller's limits, and doorLimits looks at the
// file size and the open files alone. Under a hard CPU limit the kernel kills (SIGKILL) the
// door's process, which is the compose it execs, once it used that time, and never at once the
// compose's own child, whose time starts at zero: a compose stalled on its caller's pipe then
// holds its start locks and its project's generation with no run recorded for it (its record
// names a process that is gone), and its user's end does not end it (endDoorRuns).
func TestDoorRefusesACPULimitItCannotLift(t *testing.T) {
	t.Parallel()
	var now unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_CPU, &now); err != nil {
		t.Fatal(err)
	}
	if now.Max != unix.RLIM_INFINITY {
		t.Skip("this process runs under a hard CPU limit")
	}
	run := func(script string) ([]byte, error) {
		cmd := exec.Command("/bin/sh", "-c", script, "sh", os.Args[0])
		cmd.Env = append(os.Environ(), "DEVOPSY_TEST_OPEN_FILES="+filepath.Join(t.TempDir(), "refused.log"))
		return cmd.CombinedOutput()
	}
	if out, err := run(`exec "$1"`); err != nil {
		t.Fatalf("the control: the door's limits with no CPU limit (%v):\n%s", err, out)
	}
	if out, err := run(`ulimit -t 3600 && exec "$1"`); err == nil {
		t.Errorf("the door runs under a hard CPU limit of its caller's, an hour here:\n%s", out)
	}
}
