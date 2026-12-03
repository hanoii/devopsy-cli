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
