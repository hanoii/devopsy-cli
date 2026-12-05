package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// A process group devopsy ends (a vet's, a data hook's leftovers, an import a killed devopsy
// left) gets SIGTERM first, its traps run, and the ending returns as soon as it is gone; one
// that ignores SIGTERM is killed once the grace passed, said; a zombie, which nothing may reap,
// counts as ended where /proc tells; and a process its caller says is no longer its own is
// never waited for.
func TestEnding(t *testing.T) {
	t.Parallel()
	start := func(script string) *exec.Cmd {
		t.Helper()
		c := exec.Command("sh", "-c", script)
		c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL) })
		return c
	}
	// started waits for the group's script to say it set its traps.
	started := func(file string) {
		t.Helper()
		for deadline := time.Now().Add(startWait); ; time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(file); err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s never written", file)
			}
		}
	}
	dir := t.TempDir()

	trapped, ready := filepath.Join(dir, "trapped"), filepath.Join(dir, "ready")
	// Short sleeps: a SIGTERM landing in a child between its fork and its exec is lost (dash's
	// trap handler takes it, the exec drops it), and a long one would then run out its time.
	c := start(testfile.Waits + "trap 'echo >" + trapped + "; exit 0' TERM; echo >" + ready + "; waitEnd " + dir)
	reaped := make(chan struct{})
	go func() { _ = c.Wait(); close(reaped) }()
	started(ready)
	kills := 0
	begin := time.Now()
	ending{group: true, grace: time.Minute, killed: func(int) { kills++ }}.end([]int{c.Process.Pid})
	if took := time.Since(begin); took > 10*time.Second || kills != 0 {
		t.Errorf("a group that ends on SIGTERM: %s, %d kills", took, kills)
	}
	if _, err := os.Stat(trapped); err != nil {
		t.Errorf("its trap never ran: %v", err)
	}
	<-reaped

	ignoring := filepath.Join(dir, "ignoring")
	c = start(testfile.Waits + "trap '' TERM; echo >" + ignoring + "; waitEnd " + dir)
	go func() { _ = c.Wait() }()
	started(ignoring)
	begin = time.Now()
	ending{group: true, grace: 300 * time.Millisecond, killed: func(int) { kills++ }}.end([]int{c.Process.Pid})
	if took := time.Since(begin); took < 300*time.Millisecond || kills != 1 {
		t.Errorf("a group that ignores SIGTERM: ended after %s, %d kills", took, kills)
	}
	for deadline := time.Now().Add(10 * time.Second); groupAlive(c.Process.Pid); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a group killed still runs")
		}
	}

	// Never waited for: a zombie once it ends.
	if runtime.GOOS == "linux" {
		c = start("sleep 30")
		kills = 0
		begin = time.Now()
		ending{group: true, grace: time.Minute, killed: func(int) { kills++ }}.end([]int{c.Process.Pid})
		if took := time.Since(begin); took > 10*time.Second || kills != 0 {
			t.Errorf("a zombie: %s, %d kills", took, kills)
		}
		_ = c.Wait()
	}

	c = start("sleep 30")
	go func() { _ = c.Wait() }()
	begin = time.Now()
	ending{grace: time.Minute, alive: func(int) bool { return false }}.end([]int{c.Process.Pid})
	if took := time.Since(begin); took > 10*time.Second {
		t.Errorf("a process no longer its caller's waited for %s", took)
	}
}
