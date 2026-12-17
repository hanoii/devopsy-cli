package testfile

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/sources"
)

// A fake's wait on its test ends once its file is there (waitFor) or gone (waitGone), or its
// process gone (waitPidGone), once its seconds went by, once its test's directory is gone (but
// waitPidGone's, which waits on none), or once the test binary is, and a wait for the test's end
// alone (waitEnd) with the last two: a wait its test never ends (the test failed,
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
		// proc: the end is the waited process's, killed and reaped.
		proc bool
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
		{name: "the process reaped", wait: "waitPidGone", proc: true},
		{name: "its seconds gone by, the process there", wait: "waitPidGone", seconds: "1"},
		{name: "the test binary killed, the process there", wait: "waitPidGone", end: killed},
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
			var waited *exec.Cmd
			switch c.wait {
			case "waitEnd":
				on = dir
			case "waitPidGone":
				waited = exec.Command("sleep", "60")
				if err := waited.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = waited.Process.Kill(); _ = waited.Wait() })
				on = strconv.Itoa(waited.Process.Pid)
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
			if c.proc {
				if err := waited.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				_ = waited.Wait()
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
				if waited != nil {
					want = "process " + on + "\n"
				}
			}
			if string(got) != want {
				t.Errorf("the bounds reached read %q, want %q", got, want)
			}
		})
	}
}

// A bound's timer ends with the fake waiting on it: a fake killed mid-wait (its group ended by a
// SIGKILL, no trap run) leaves no timer running out its seconds on its own, a process past its
// test that a setup's cleanup would wait for.
func TestWaitsTimerEndsWithItsFake(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	fake := filepath.Join(tmp, "fake")
	if err := Write(fake, []byte("#!/bin/sh\n"+waits(os.Getpid(), filepath.Join(tmp, "bounds"))+"waitFor \"$1\" 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(fake, filepath.Join(tmp, "go"))
	// A group of its own, so what it started is found by the group once it is gone.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	group := strconv.Itoa(cmd.Process.Pid)
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	// The group's processes still running, the fake's own aside.
	running := func() []string {
		out, err := exec.Command("ps", "-A", "-o", "pid=,pgid=,stat=,command=").Output()
		if err != nil {
			t.Fatal(err)
		}
		var in []string
		for _, line := range strings.Split(string(out), "\n") {
			f := strings.Fields(line)
			if len(f) > 3 && f[1] == group && f[0] != group && !strings.HasPrefix(f[2], "Z") {
				in = append(in, line)
			}
		}
		return in
	}
	// Its timer started: a sleep in its group.
	for start := time.Now(); !strings.Contains(strings.Join(running(), "\n"), "sleep"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > time.Minute {
			t.Fatal("the fake's timer never started")
		}
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	// A second of the timer's and a poll's fork: two and a half.
	var left []string
	for start := time.Now(); time.Since(start) < 2500*time.Millisecond; time.Sleep(100 * time.Millisecond) {
		if left = running(); len(left) == 0 {
			return
		}
	}
	t.Errorf("the fake killed, its group still runs:\n%s", strings.Join(left, "\n"))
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

// A test outside this package runs git through Git or GitOutput, never an exec of its own: one
// of its own runs under the developer's git config and a git hook's GIT_DIR, which sends it to
// the developer's own repository. Every call to exec.Command or exec.CommandContext naming "git"
// counts, however its arguments are written or split over lines.
func TestTestsRunGitThroughTestfile(t *testing.T) {
	t.Parallel()
	sample := "package p\n\nfunc f(t *testing.T) {\n\texec.Command(\"git\", \"init\")\n\texec.CommandContext(t.Context(), \"git\")\n\texec.Command(\n\t\t\"git\",\n\t\t\"status\")\n\texec.Command(\"gitk\")\n}\n"
	if got := gitExecs(t, "sample.go", []byte(sample)); !slices.Equal(got, []int{4, 5, 6}) {
		t.Errorf("git's execs found on lines %v of the sample, want 4, 5 and 6", got)
	}
	for _, f := range sources.Go(t, true) {
		if !f.Test() || strings.HasPrefix(f.Path, "internal/testfile/") {
			continue
		}
		for _, line := range gitExecs(t, f.Path, f.Data) {
			t.Errorf("%s:%d: git run outside testfile.Git", f.Path, line)
		}
	}
}

// gitExecs are the lines of src's calls to exec.Command or exec.CommandContext whose program is
// the literal "git".
func gitExecs(t *testing.T, path string, src []byte) []int {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var lines []int
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "exec" {
			return true
		}
		name := map[string]int{"Command": 0, "CommandContext": 1}
		i, ok := name[sel.Sel.Name]
		if !ok || len(call.Args) <= i {
			return true
		}
		if lit, ok := call.Args[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if v, err := strconv.Unquote(lit.Value); err == nil && v == "git" {
				lines = append(lines, fset.Position(call.Pos()).Line)
			}
		}
		return true
	})
	return lines
}
