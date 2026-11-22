package main

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// leaderExitEnv makes the test binary a process whose main thread has exited while its other
// threads run on (TestGroupAliveCountsAnExitedMainThread): it ignores SIGTERM, writes the file
// the variable names, and ends by itself after a minute.
const leaderExitEnv = "DEVOPSY_TEST_LEADER_EXIT"

func init() {
	ready := os.Getenv(leaderExitEnv)
	if ready == "" {
		return
	}
	signal.Ignore(syscall.SIGTERM)
	go func() {
		// Once the main thread is gone: /proc shows it a zombie from then.
		for {
			if stat, err := os.ReadFile("/proc/self/stat"); err == nil && statState(string(stat)) == "Z" {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		_ = os.WriteFile(ready, nil, 0o600)
		time.Sleep(time.Minute)
		os.Exit(0)
	}()
	// An init runs on the main thread: exit, the thread's own, never the process's.
	_, _, _ = syscall.RawSyscall(syscall.SYS_EXIT, 0, 0, 0)
}

// statState is the state field of a /proc/<pid>/stat.
func statState(stat string) string {
	for i := len(stat) - 1; i >= 0; i-- {
		if stat[i] == ')' && i+3 <= len(stat) {
			return stat[i+2 : i+3]
		}
	}
	return ""
}

// A process whose main thread exited while others run on (pthread_exit in main) still runs,
// and writes: its group is alive, and an ending kills it once it ignored the SIGTERM.
//
// BUG (review of 403bc70): /proc/<pid>/stat says Z for such a process, its threads running,
// so groupAlive takes it for a zombie, the group for ended, and `ending` returns at once
// without its SIGKILL. Before 403bc70 kill(-pgid, 0) counted it.
func TestGroupAliveCountsAnExitedMainThread(t *testing.T) {
	t.Parallel()
	ready := filepath.Join(t.TempDir(), "ready")
	c := exec.Command(os.Args[0])
	c.Env = append(os.Environ(), leaderExitEnv+"="+ready)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = c.Wait() }()
	t.Cleanup(func() { _ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL) })
	for deadline := time.Now().Add(startWait); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the process never said its main thread is gone")
		}
	}
	if tasks, err := os.ReadDir("/proc/" + strconv.Itoa(c.Process.Pid) + "/task"); err != nil || len(tasks) < 2 {
		t.Fatalf("the process has no thread left running: %v, %v", tasks, err)
	}
	if !groupAlive(c.Process.Pid) {
		t.Errorf("a group whose one process runs on without its main thread is taken for ended")
	}
	kills := 0
	ending{group: true, grace: 200 * time.Millisecond, killed: func(int) { kills++ }}.end([]int{c.Process.Pid})
	if kills != 1 {
		t.Errorf("a process ignoring SIGTERM, its main thread gone: %d kills, 1 wanted", kills)
	}
}
