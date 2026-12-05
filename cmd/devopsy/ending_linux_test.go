package main

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"syscall"
	"testing"
	"time"
	"unsafe"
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
	// The runtime never learns the main thread is gone, which holds its scheduler's share for
	// good: a collection would wait for it, and a timer or a goroutine parked there would never
	// run. So there is no collection, and the goroutine never waits through the runtime, only
	// in raw system calls.
	debug.SetGCPercent(-1)
	running := make(chan struct{})
	go func() {
		close(running)
		// Once the main thread is gone: /proc shows it a zombie from then.
		for !mainThreadGone() {
			rawSleep(5 * time.Millisecond)
		}
		if fd, err := rawOpen(ready, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_CLOEXEC); err == nil {
			_, _, _ = syscall.RawSyscall(syscall.SYS_CLOSE, uintptr(fd), 0, 0)
		}
		rawSleep(time.Minute)
		_, _, _ = syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 0, 0, 0)
	}()
	// An init runs on the main thread, locked to it: the goroutine runs on another thread, and
	// only once it does is the main thread's exit its own, never the process's.
	<-running
	_, _, _ = syscall.RawSyscall(syscall.SYS_EXIT, 0, 0, 0)
}

// mainThreadGone says whether /proc/self/stat shows this process a zombie, read through raw
// system calls only.
func mainThreadGone() bool {
	fd, err := rawOpen("/proc/self/stat", syscall.O_RDONLY|syscall.O_CLOEXEC)
	if err != nil {
		return false
	}
	var buf [1024]byte
	n, _, errno := syscall.RawSyscall(syscall.SYS_READ, uintptr(fd), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	_, _, _ = syscall.RawSyscall(syscall.SYS_CLOSE, uintptr(fd), 0, 0)
	return errno == 0 && statState(string(buf[:n])) == "Z"
}

// rawOpen opens path with a raw openat.
func rawOpen(path string, flags int) (int, error) {
	p, err := syscall.BytePtrFromString(path)
	if err != nil {
		return -1, err
	}
	fd, _, errno := syscall.RawSyscall6(syscall.SYS_OPENAT, atFDCWD, uintptr(unsafe.Pointer(p)), uintptr(flags), 0o600, 0, 0)
	if errno != 0 {
		return -1, errno
	}
	return int(fd), nil
}

// atFDCWD is openat's AT_FDCWD (-100), its directory for a path relative to the working
// directory.
var atFDCWD = ^uintptr(99)

// rawSleep sleeps d with a raw nanosleep, no timer of the runtime's, going on after a signal
// (the runtime's preemption) cut it with what was left.
func rawSleep(d time.Duration) {
	ts := syscall.NsecToTimespec(int64(d))
	for {
		_, _, errno := syscall.RawSyscall(syscall.SYS_NANOSLEEP, uintptr(unsafe.Pointer(&ts)), uintptr(unsafe.Pointer(&ts)), 0)
		if errno != syscall.EINTR {
			return
		}
	}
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
