package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// A session devopsy ends itself (remote.Call's NoInterrupt) whose ssh asks at the terminal
// without echo (a key's passphrase, a password) leaves the terminal echoing once devopsy is
// interrupted there: the operator's shell gets back the terminal devopsy was given.
//
// BUG (review round 3): the cancel is SIGKILL, which gives ssh no turn to put the terminal
// back, as its prompt does on every signal it can take (readpassphrase), so a Ctrl-C at a
// passphrase prompt of a forward, a gated session or an upload leaves the operator's shell
// with echo off. Seen on OpenSSH 10.0p2: echo stays off after the SIGKILL, and comes back
// after main's SIGTERM. Fails until devopsy puts the terminal back itself.
//
// The ssh here is one at such a prompt: echo off on its terminal, then waiting, and nothing
// of its own runs at a SIGKILL. The terminal is script(1)'s.
func TestInterruptAtSSHPromptLeavesTheTerminalEchoing(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("script"); err != nil {
		t.Skip("no script(1) for a terminal")
	}
	s := newSyncSetup(t)
	s.releaseProd(nil)
	dir := t.TempDir()
	prompted, before, after := filepath.Join(dir, "prompted"), filepath.Join(dir, "before"), filepath.Join(dir, "after")
	// The forward's session alone asks; devopsy is its parent (ssh runs through exec).
	wrapper := filepath.Join(dir, "ssh")
	fake := remote.Quote(strings.TrimPrefix(s.env[0], "DEVOPSY_SSH_COMMAND="))
	write(t, wrapper, "#!/bin/sh\ncase \"$*\" in *"+remote.ForwardServeFlag+"*)\n"+
		"  stty -echo </dev/tty\n  echo $PPID >"+remote.Quote(prompted+".tmp")+" && mv "+remote.Quote(prompted+".tmp")+" "+remote.Quote(prompted)+"\n"+
		"  exec sleep 3600 ;;\nesac\nexec "+fake+" \"$@\"\n", 0o755)
	run := "stty -a >" + remote.Quote(before) + "; " + remote.Quote(binary) + " @prod " + ForwardFlag + " 0:app:80; echo $? >" + remote.Quote(after+".code") +
		"; stty -a >" + remote.Quote(after+".tmp") + "; mv " + remote.Quote(after+".tmp") + " " + remote.Quote(after)
	cmd := exec.Command("script", "-qfec", run, "/dev/null")
	if runtime.GOOS == "darwin" {
		cmd = exec.Command("script", "-q", "/dev/null", "sh", "-c", run)
	}
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "DEVOPSY_SSH_COMMAND="+wrapper, "FAKE_FORWARD_IDS=ctr1")
	// A stdin that never ends: script would pass its end on to the terminal.
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.CreateTemp(dir, "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() { _ = cmd.Wait(); close(ended) }()
	defer func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if pid, err := strconv.Atoi(strings.TrimSpace(readString(prompted))); err == nil {
			_ = exec.Command("pkill", "-KILL", "-P", strconv.Itoa(pid)).Run()
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		<-ended
	}()
	said := func() string { return readString(out.Name()) }
	for start := time.Now(); !fileExists(prompted); time.Sleep(20 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the forward's ssh never asked:\n%s", said())
		}
	}
	pid, err := strconv.Atoi(strings.TrimSpace(readString(prompted)))
	if err != nil {
		t.Fatal(err)
	}
	// The interrupt, to devopsy alone: its ssh ignores it either way.
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); !fileExists(after); time.Sleep(20 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("devopsy never ended on its interrupt:\n%s", said())
		}
	}
	echoes := func(file string) bool { return slices.Contains(strings.Fields(readString(file)), "echo") }
	if !echoes(before) {
		t.Fatalf("the terminal did not echo to begin with:\n%s", readString(before))
	}
	if code := strings.TrimSpace(readString(after + ".code")); code != "130" {
		t.Errorf("interrupted at its ssh's prompt: exit %s\n%s", code, said())
	}
	if !echoes(after) {
		t.Errorf("interrupted at its ssh's prompt, devopsy left the terminal with echo off:\n%s", readString(after))
	}
}
