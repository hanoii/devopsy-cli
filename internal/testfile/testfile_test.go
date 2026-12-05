package testfile

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/sources"
)

// A fake's wait on its test ends once its file is there (waitFor) or gone (waitGone), once its
// seconds went by, once its test's directory is gone, or once the test binary is, and a wait for
// the test's end alone (waitEnd) with the last two: a wait its test never ends (the test failed,
// or its binary was killed or timed out) never holds the fake, and whatever waits on it, past
// the test and its run. Without any of them it waits. Its seconds gone by first, and only then,
// it writes what it waited on where the test binary's TestMain reads it (BoundsReached).
func TestWaitsEndWithTheirTest(t *testing.T) {
	t.Parallel()
	gone := func(t *testing.T, dir string, _ *exec.Cmd) {
		if err := os.Remove(filepath.Join(dir, "go")); err != nil {
			t.Fatal(err)
		}
	}
	killed := func(t *testing.T, _ string, binary *exec.Cmd) {
		if err := binary.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = binary.Wait()
	}
	for _, c := range []struct {
		name, wait, seconds string
		end                 func(t *testing.T, dir string, binary *exec.Cmd)
	}{
		{name: "the file made", wait: "waitFor", end: func(t *testing.T, dir string, _ *exec.Cmd) {
			if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "its seconds gone by", wait: "waitFor", seconds: "1"},
		{name: "the test's directory removed", wait: "waitFor", end: func(t *testing.T, dir string, _ *exec.Cmd) {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "the test binary killed", wait: "waitFor", end: killed},
		{name: "the file removed", wait: "waitGone", end: gone},
		{name: "its seconds gone by, the file there", wait: "waitGone", seconds: "1"},
		{name: "the test binary killed, the file there", wait: "waitGone", end: killed},
		{name: "the test's directory removed, waiting for its end", wait: "waitEnd", end: func(t *testing.T, dir string, _ *exec.Cmd) {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "the test binary killed, waiting for its end", wait: "waitEnd", end: killed},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			dir := filepath.Join(tmp, "test")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if c.wait == "waitGone" {
				if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			// The test binary, a process this test owns and may kill.
			binary := exec.Command("sleep", "60")
			if err := binary.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = binary.Process.Kill(); _ = binary.Wait() })
			fake := filepath.Join(tmp, "fake")
			reached := filepath.Join(tmp, "bounds")
			if err := Write(fake, []byte("#!/bin/sh\n"+waits(binary.Process.Pid, reached)+c.wait+" \"$1\" $2\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			on := filepath.Join(dir, "go")
			if c.wait == "waitEnd" {
				on = dir
			}
			cmd := exec.Command(fake, on, c.seconds)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			ended := make(chan struct{})
			go func() { _ = cmd.Wait(); close(ended) }()
			t.Cleanup(func() { _ = cmd.Process.Kill(); <-ended })
			// Waiting until something ends it: half a second, more than a poll's tenfold.
			select {
			case <-ended:
				t.Fatal("the wait ended with nothing to end it")
			case <-time.After(500 * time.Millisecond):
			}
			if c.end != nil {
				c.end(t, dir, binary)
			}
			// A poll, a fork's time and the bound's second: two seconds.
			select {
			case <-ended:
			case <-time.After(2 * time.Second):
				t.Fatal("the wait went on")
			}
			got, err := os.ReadFile(reached)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			want := ""
			if c.seconds != "" {
				want = on + "\n"
			}
			if string(got) != want {
				t.Errorf("the bounds reached read %q, want %q", got, want)
			}
		})
	}
}

// A fake's wait that only its test ends goes through Waits: an endless loop of sleeps, a wait on
// a file with no bound of its own, or a sleep of minutes outlives a test that failed, or a test
// binary killed or timed out, holding whatever waits on it.
func TestFakesWaitThroughWaits(t *testing.T) {
	t.Parallel()
	own := regexp.MustCompile(`while :; do sleep|while \[ (! )?-e \S+ \]; do|sleep [0-9]{3,}`)
	for _, f := range sources.Go(t, true) {
		if !f.Test() || f.Path == "internal/testfile/testfile_test.go" {
			continue
		}
		for i, line := range strings.Split(string(f.Data), "\n") {
			if own.MatchString(line) {
				t.Errorf("%s:%d: a wait only its test ends, not through testfile.Waits: %s", f.Path, i+1, strings.TrimSpace(line))
			}
		}
	}
}
