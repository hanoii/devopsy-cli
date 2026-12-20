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
)

// The door records each of its runs for a project user by its pid and its start, the records of
// runs no longer there removed (recordDoorRun), and the user's end ends every run still the same
// process, with what runs under it (a compose's plugin), then removes the records (endDoorRuns):
// a record whose pid is now another process (its start not the one recorded) ends nothing, and a
// file of another form is none.
func TestTheDoorsRunsEndWithTheirUser(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("a run's start is read from /proc")
	}
	dir := filepath.Join(t.TempDir(), "runs", "devopsy-shop")
	// A run with a child of its own, which tells its pid.
	run := exec.Command("sh", "-c", "sleep 60 & echo $!; wait")
	out, err := run.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan struct{})
	defer func() {
		_ = run.Process.Kill()
		<-waited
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
		_ = run.Wait()
		close(waited)
	}()
	// Another live process, recorded with a start not its own, as a pid taken again would be:
	// this test's own, which must outlive the end.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, strconv.Itoa(os.Getpid()))
	write(t, other, "1\n", 0o600)
	if _, err := recordDoorRun(dir, run.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(other); err == nil {
		t.Errorf("a record of another process' start stays once a run is recorded")
	}
	st, _ := procStat(strconv.Itoa(run.Process.Pid))
	if got := readString(filepath.Join(dir, strconv.Itoa(run.Process.Pid))); strings.TrimSpace(got) != st.start {
		t.Fatalf("the run recorded %q, want its start %q", got, st.start)
	}
	// Recorded again under a start not its own, and a link named as a pid: neither is a run.
	write(t, other, "1\n", 0o600)
	if err := os.Symlink(filepath.Join(dir, strconv.Itoa(run.Process.Pid)), filepath.Join(dir, "1")); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := endDoorRuns(dir); err != nil {
		t.Fatal(err)
	}
	select {
	case <-waited:
	case <-time.After(startWait):
		t.Fatal("the recorded run did not end")
	}
	for !(syscall.Kill(child, 0) != nil || !processAlive(child)) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("the run's child outlived its end by 5 seconds")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Errorf("the runs' records stay once their user's end ended them")
	}
}
