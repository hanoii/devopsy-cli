package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 2, bug: --activity without a server (in --shell-host) reads the log first and
// lists the open records after it (runActivity's local path), the order round 1 fixed in
// --activity-read only: an operation whose end is written between the two is in neither, and
// shows as "no end written" though its end is in the log. The deploy user's config is a fifo
// here, read first thing by openRecords (remote.ReleaseSettings), so the end is written at that
// moment: records listed before the log is read, the view shows the end.
func TestReview2LocalActivityListsRecordsAfterTheRead(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("--activity without a server reads a Linux server's log")
	}
	// The server's reader (records first: it shows the end), and the one without a server.
	for _, c := range []struct {
		args  []string
		shown *regexp.Regexp
	}{
		{[]string{remote.ActivityReadFlag, "1d"}, regexp.MustCompile(`"phase":"end","result":"ok"`)},
		{[]string{"--activity", "--no-borders"}, regexp.MustCompile(`shop/prod +release +ok `)},
	} {
		args, shown := c.args, c.shown
		host, home, root := t.TempDir(), t.TempDir(), t.TempDir()
		base := filepath.Join(root, "shop", "prod")
		if err := os.MkdirAll(filepath.Join(base, "releases"), 0o755); err != nil {
			t.Fatal(err)
		}
		gone := exec.Command("true")
		if err := gone.Run(); err != nil {
			t.Fatal(err)
		}
		dead := gone.Process.Pid
		start := `{"t":"` + activity.Time(time.Now().Add(-time.Minute)) + `","op":"1764597611.3fa2c1","kind":"release","phase":"start","release":"20261201140023","env":"shop/prod","pid":` + strconv.Itoa(dead) + `,"msg":"release 20261201140023 started"}` + "\n"
		logPath := filepath.Join(host, activity.Path)
		write(t, logPath, start, 0o640)
		record := filepath.Join(base, activity.RecordName(activity.KindRelease, dead))
		write(t, record, start, 0o600)
		settings := filepath.Join(home, remote.ConfigFile)
		if err := syscall.Mkfifo(settings, 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(binary, args...)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "DEVOPSY_HOME=" + home, remote.HostRootEnv + "=" + host}
		var out lockedBuffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		// The config's first read served once it comes, the operation ended first; every read after
		// it, a plain file put in the fifo's place.
		plain := filepath.Join(home, "server.yaml.plain")
		write(t, plain, "releases:\n  root: "+root+"\n", 0o600)
		for ended := false; !ended; {
			select {
			case <-done:
				t.Fatalf("the config was never read:\n%s", out.String())
			default:
			}
			f, err := os.OpenFile(settings, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if errors.Is(err, syscall.ENXIO) {
				time.Sleep(2 * time.Millisecond)
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			ended = activity.Log{Path: logPath}.End(record, time.Now(), func(l *activity.Line) { l.Result = activity.ResultOK })
			if err := os.Rename(plain, settings); err != nil {
				t.Fatal(err)
			}
			_, _ = f.WriteString(readString(settings))
			f.Close()
		}
		select {
		case <-done:
		case <-time.After(startWait):
			_ = cmd.Process.Kill()
			t.Fatalf("--activity still running:\n%s", out.String())
		}
		if !shown.MatchString(out.String()) {
			t.Errorf("%v: an end written while it read is not shown:\n%s", args, out.String())
		}
	}
}

// Review round 2, bug: --activity-read lists the open records before it reads the log (round 1's
// fix), so an operation that starts between the two has its start in the lines read and no
// record listed: the view shows it as "no end written" while it runs. The fix turned the race
// around rather than closing it (an end between the two was the round's bug, a start between
// them is now). Here the reader is held in a long rotated file, read after the records and
// before the live log, while an operation starts.
func TestReview2ActivityReadStartBetweenRecordsAndLog(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skip("no /proc: the reader's open files are watched there")
	}
	host, home, root := t.TempDir(), t.TempDir(), t.TempDir()
	base := filepath.Join(root, "shop", "prod")
	if err := os.MkdirAll(filepath.Join(base, "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(home, remote.ConfigFile), "releases:\n  root: "+root+"\n", 0o600)
	logPath := filepath.Join(host, activity.Path)
	write(t, logPath, "", 0o640)
	// The rotated file: lines older than the age read, parsed and left out, enough of them to
	// take the reader a while.
	old := `{"t":"2020-01-01T00:00:00.000Z","kind":"server-setup","phase":"end","result":"ok","msg":"the server's setup applied, nothing to change","pid":1}` + "\n"
	rotated := make([]byte, 0, len(old)*50000)
	for range 50000 {
		rotated = append(rotated, old...)
	}
	write(t, logPath+".1", string(rotated), 0o640)
	cmd := exec.Command(binary, remote.ActivityReadFlag, "1d")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "DEVOPSY_HOME=" + home, remote.HostRootEnv + "=" + host}
	var out lockedBuffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	// Once the reader holds the rotated file open, the records are listed: the operation starts,
	// its record made and locked, then its start written, as act_start does.
	reading := func() bool {
		fds, _ := filepath.Glob("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/fd/*")
		for _, fd := range fds {
			if l, _ := os.Readlink(fd); l == logPath+".1" {
				return true
			}
		}
		return false
	}
	for start := time.Now(); !reading(); time.Sleep(time.Millisecond) {
		select {
		case <-done:
			t.Fatalf("the reader ended before it read the rotated file:\n%s", out.String())
		default:
		}
		if time.Since(start) > startWait {
			t.Fatal("the reader never opened the rotated file")
		}
	}
	pid := os.Getpid()
	start := `{"t":"` + activity.Time(time.Now()) + `","op":"1764597611.3fa2c1","kind":"release","phase":"start","release":"20261201140023","env":"shop/prod","pid":` + strconv.Itoa(pid) + `,"msg":"release 20261201140023 started"}` + "\n"
	record := filepath.Join(base, activity.RecordName(activity.KindRelease, pid))
	write(t, record, start, 0o600)
	held, err := os.Open(record)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(start)
	f.Close()
	if !reading() {
		t.Skip("the reader was past the rotated file before the operation started: no race shown")
	}
	select {
	case <-done:
	case <-time.After(startWait):
		_ = cmd.Process.Kill()
		t.Fatalf("the reader still running:\n%s", out.String())
	}
	var got []string
	for _, op := range activityOps(activityEntries(out.String())) {
		if op.start != nil && op.start.Line.Kind == activity.KindRelease {
			got = append(got, op.cells(time.UTC)[3])
		}
	}
	if len(got) != 1 || got[0] != activity.OpenRunning {
		t.Errorf("a release that started while the reader read shows as %q, want running", got)
	}
}
