package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// Review round 3 (Opus), a failing test that proves a bug: a vet that runs past the door's quiet
// time for it (vetQuiet, two seconds) has its wait said on the caller's pipe as it goes on
// (runSaid, boundedWait.wait), before its verdict, and so before the verdict's record; a vet
// killed at its bound always has it said, at the bound. A caller that closed the door's stderr
// then ends the door at that line, a broken pipe, and the vet's refusal is never recorded,
// neither in the activity log nor in the refusals' log: what round 2 held back for the vet's
// own words still reaches the caller first as the door's. The control: with its stderr read,
// the refusal is recorded, and the wait's line comes before the vet's words.
func TestReview3OpusASlowVetsRefusalIsRecordedWithItsStderrClosed(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, closed bool) (string, string, string, []activity.Line) {
		dir := t.TempDir()
		doorImageFake(t, dir)
		write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
		private := "registry.example.com/blog/private"
		fakeManifest(t, dir, plainManifest("private"), private+":1")
		vet := filepath.Join(dir, "vet")
		// Past the door's quiet time for it, then a refusal of the project's.
		write(t, vet, "#!/bin/sh\ncat >/dev/null\nsleep 2.5\necho 'vetted.x: not on this server' >&2\nexit 1\n", 0o755)
		file := `{"name":"shop-prod","services":{"web":{"image":"` + private + `:1","user":"10001:10001","security_opt":["no-new-privileges"],"labels":{"vetted.x":"1"}}}}`
		log, kept := filepath.Join(dir, "activity.log"), filepath.Join(dir, "refused.log")
		write(t, log, "", 0o600)
		write(t, kept, "", 0o600)
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+kept,
			"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "DEVOPSY_TEST_DOOR_VERB=up -d", "DEVOPSY_TEST_DOOR_ASKED=up",
			"DEVOPSY_TEST_DOOR_FILE="+file, "DEVOPSY_TEST_DOOR_VET="+vet, "DEVOPSY_TEST_DOOR_GENERATIONS="+filepath.Join(dir, "door"))
		var said bytes.Buffer
		if closed {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			r.Close()
			defer w.Close()
			c.Stderr = w
		} else {
			c.Stderr = &said
		}
		_ = c.Run()
		return c.ProcessState.String(), said.String(), readString(kept), activityLinesAt(t, log)
	}
	refused := func(ls []activity.Line) bool {
		return slices.ContainsFunc(ls, func(l activity.Line) bool {
			return l.Kind == activity.KindDoorRefused && l.What == activity.DoorRefusedVet
		})
	}
	t.Run("read", func(t *testing.T) {
		t.Parallel()
		state, said, kept, ls := run(t, false)
		wait, words := strings.Index(said, "waiting for this server's check"), strings.Index(said, "vetted.x: not on this server")
		if !refused(ls) || kept == "" || wait < 0 || words < wait {
			t.Fatalf("the control (%s): lines %+v, refusals' log %q, said:\n%s", state, ls, kept, said)
		}
	})
	t.Run("closed", func(t *testing.T) {
		t.Parallel()
		if state, _, kept, ls := run(t, true); !refused(ls) || kept == "" {
			var kinds []string
			for _, l := range ls {
				kinds = append(kinds, l.Kind)
			}
			t.Errorf("a slow vet's refusal with the door's stderr closed (the door: %s): the activity log's lines %v, the refusals' log %q", state, kinds, kept)
		}
	})
}

// Review round 3 (Opus), a failing test that proves a bug: a vet's wait is bounded (vetWait) by
// the loop that also says it (boundedWait.wait), and at the bound the loop says the wait before
// it ends the vet's group (runSaid's stopGroup), on the caller's pipe as it goes. A caller that
// leaves the door's stderr full and unread stops the door in that line: the vet, past its bound,
// is never ended, and goes on for as long as the caller leaves the pipe unread, the door with it,
// holding the start locks and the generation. With the pipe read, it is ended within its bound.
func TestReview3OpusAVetPastItsBoundEndsWithTheDoorsStderrUnread(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	vet, child, tmp := filepath.Join(dir, "vet"), filepath.Join(dir, "child"), filepath.Join(dir, "tmp")
	write(t, vet, trappedVet(tmp, child), 0o755)
	// The door's stderr, a pipe its caller never reads, full.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	fd := int(w.Fd())
	if err := syscall.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	for buf := make([]byte, 4096); ; {
		if _, err := syscall.Write(fd, buf); err != nil {
			break
		}
	}
	if err := syscall.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}
	side := &doorSide{policy: vetSide(t, &bytes.Buffer{}).policy, log: report.New(w, false, 0), vetWait: time.Second}
	code := make(chan int, 1)
	go func() { code <- side.vet(remote.DoorVet{Label: "vetted.*", Command: vet}, nil) }()
	var pid int
	for deadline := time.Now().Add(startWait); pid <= 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the vet's child never started")
		}
		pid, _ = strconv.Atoi(strings.TrimSpace(readString(child)))
	}
	// Its bound a second, its group ended within a few past it.
	ended := false
	for deadline := time.Now().Add(5 * time.Second); !ended && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		ended = syscall.Kill(pid, 0) != nil
	}
	if !ended {
		t.Errorf("the vet's child outlived its bound of a second by 5 seconds, the door's stderr unread")
	}
	// The pipe read at last: the door goes on, and the vet's group ends.
	go func() { _, _ = io.Copy(io.Discard, r) }()
	select {
	case <-code:
	case <-time.After(startWait):
		t.Error("the door never ended once its stderr was read")
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

// Review round 3 (Opus), a failing test that proves a bug: a vet's words are held to be said
// with its verdict, a first run's with its rerun's (vet), but a first run that asked to be run
// again, its user asked again before the rerun (stillAsked) and refused, has its words dropped:
// said with no verdict, never said at all, though the vet ran and said them.
func TestReview3OpusAFirstRunsWordsAreSaidWhenItsRerunIsRefused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys")
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g op@laptop"
	write(t, keys, key+"\n", 0o600)
	at, err := os.Stat(keys)
	if err != nil {
		t.Fatal(err)
	}
	// The first run says why it asks again; a key is added meanwhile, which renews the keys file.
	vet := filepath.Join(dir, "vet")
	write(t, vet, "#!/bin/sh\ncat >/dev/null\necho 'vetted.x: the registry is still copying' >&2\nprintf '%s\\n' '"+key+"' >>"+keys+"\necho again\nexit 0\n", 0o755)
	var said bytes.Buffer
	side := vetSide(t, &said)
	side.keysFile, side.keysAt = keys, at
	if code := side.vet(remote.DoorVet{Label: "vetted.*", Command: vet}, nil); code == 0 {
		t.Fatalf("the rerun was not refused: said:\n%s", said.String())
	}
	if !strings.Contains(said.String(), "vetted.x: the registry is still copying") {
		t.Errorf("the vet's words of its first run, its rerun refused before it ran, never said:\n%s", said.String())
	}
}

// Review round 3 (Opus), a failing test that proves a bug: a vet's words are said as they came,
// then the door's verdict (vetVerdict): words that do not end in a newline put the door's line on
// their last row, where it no longer starts a line of its own, so it no longer reads as the
// door's (each line starting with devopsy's prefix, Conventions' Output).
func TestReview3OpusAVetsWordsWithNoNewlineLeaveTheDoorsLineItsOwn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	vet := filepath.Join(dir, "vet")
	write(t, vet, "#!/bin/sh\ncat >/dev/null\nprintf 'vetted.x: not on this server' >&2\nexit 1\n", 0o755)
	var said bytes.Buffer
	side := vetSide(t, &said)
	if code := side.vet(remote.DoorVet{Label: "vetted.*", Command: vet}, nil); code == 0 {
		t.Fatalf("the vet's refusal allowed: said:\n%s", said.String())
	}
	lines := strings.Split(strings.TrimSuffix(said.String(), "\n"), "\n")
	if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "devopsy: error: refused by ") }) {
		t.Errorf("the door's verdict starts no line of its own:\n%s", said.String())
	}
}
