package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// vetSide is a door side for running vets alone, saying what it says into said.
func vetSide(t *testing.T, said *bytes.Buffer) *doorSide {
	t.Helper()
	return &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(t.TempDir(), "space")}, log: report.New(said, false, 0)}
}

// A vet's exit says its verdict: 0 allows; 1 is the project's refusal, which the door ends with
// a line of its own built from the vet's prefix, its count when the vet printed a problems
// line; 2, any other status and a vet that does not start are the admin's, said by W0011 for
// the project user to pass on. Its stdout holds only whole lines of its own forms, at most one
// problems line, within what the door reads: anything else is a broken vet, the admin's.
func TestDoorVetVerdicts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	refusal := "devopsy: error: refused by this server's check of the project's vetted.* labels"
	failed := "devopsy: error: " + report.VetFailed.Msg() + "\ndevopsy: | " + report.VetFailed.ForAdmin() + "\n"
	for name, c := range map[string]struct {
		script string // the vet's, after reading stdin; "" for none there
		code   int
		said   string // what the door says, whole
	}{
		"allows":                {"exit 0", 0, ""},
		"allows, a count":       {"echo 'problems 0'; exit 0", 0, ""},
		"the project's":         {"echo 'bad label' >&2; exit 1", 2, refusal + ", for what it says above, so nothing started\n"},
		"the project's, counts": {"echo 'problems 2'; exit 1", 2, refusal + ": 2 problems, above, so nothing started\n"},
		"the project's, one":    {"echo 'problems 1'; exit 1", 2, refusal + ": 1 problem, above, so nothing started\n"},
		"the admin's":           {"echo 'no jq' >&2; exit 2", 2, failed},
		"another status":        {"exit 3", 2, failed},
		"killed by a signal":    {"kill -9 $$", 2, failed},
		"not there":             {"", 2, failed},
		"another line":          {"echo hello; exit 0", 2, failed},
		"a part of a line":      {"printf 'problems 2'; exit 1", 2, failed},
		"two counts":            {"echo 'problems 1'; echo 'problems 1'; exit 1", 2, failed},
		"a count of no form":    {"echo 'problems 02'; exit 1", 2, failed},
		"an empty line":         {"echo; exit 0", 2, failed},
		"past what is read":     {"head -c 70000 /dev/zero | tr '\\0' x; echo; exit 0", 2, failed},
	} {
		vet := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		if c.script != "" {
			write(t, vet, "#!/bin/sh\ncat >/dev/null\n"+c.script+"\n", 0o755)
		}
		var said bytes.Buffer
		if code := vetSide(t, &said).vet(remote.DoorVet{Prefix: "vetted.", Command: vet}, []byte(`{"name":"shop-prod"}`)); code != c.code || said.String() != c.said {
			t.Errorf("%s: exit %d, said:\n%s\nwant exit %d, said:\n%s", name, code, said.String(), c.code, c.said)
		}
	}
}

// A vet runs bounded: past its bound, the door kills its process group, what it started
// included, and refuses the start as the admin's, by W0012, the wait said.
func TestDoorVetEndsAtItsBound(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	vet, child := filepath.Join(dir, "vet"), filepath.Join(dir, "child")
	write(t, vet, "#!/bin/sh\nsleep 30 & echo $! >"+child+"\nwait\n", 0o755)
	var said bytes.Buffer
	side := vetSide(t, &said)
	// Long enough for the vet to start its child under the parallel tests' load.
	side.vetWait = 2 * time.Second
	start := time.Now()
	if code := side.vet(remote.DoorVet{Prefix: "vetted.", Command: vet}, nil); code != 2 || time.Since(start) > 10*time.Second {
		t.Errorf("a vet past its bound: exit %d after %s", code, time.Since(start))
	}
	if want := "devopsy: waiting for this server's check of the project's vetted.* labels, up to 2 seconds\ndevopsy: error: " + report.VetTimedOut.Msg() + "\ndevopsy: | " + report.VetTimedOut.ForAdmin() + "\n"; said.String() != want {
		t.Errorf("said:\n%s\nwant:\n%s", said.String(), want)
	}
	waitGone(t, child)
}

// waitGone fails unless the process whose pid is in file ends soon.
func waitGone(t *testing.T, file string) {
	t.Helper()
	pid, _ := strconv.Atoi(strings.TrimSpace(readString(file)))
	if pid <= 0 {
		t.Fatalf("no pid in %s", file)
	}
	for deadline := time.Now().Add(10 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Errorf("the vet's child (%d) outlived it", pid)
			return
		}
	}
}

// A door interrupted while its vet runs (a release cancelled) kills the vet's process group and
// ends with the signal's exit: a vet left running would go on writing on the project's behalf.
// In a helper process (vetCutHelper), since the door then exits.
func TestDoorVetCutBySignal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	vet, child := filepath.Join(dir, "vet"), filepath.Join(dir, "child")
	write(t, vet, "#!/bin/sh\nsleep 30 & echo $! >"+child+".new\nmv "+child+".new "+child+"\nwait\n", 0o755)
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_VET_CUT="+vet)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(startWait); !fileExists(child); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = c.Process.Kill()
			t.Fatal("the vet never started")
		}
	}
	if err := c.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := c.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 128+int(syscall.SIGTERM) {
		t.Errorf("the door went on past the signal (%v)", err)
	}
	waitGone(t, child)
}

// vetCutHelper runs the vet at vet as the door does, for TestDoorVetCutBySignal to signal.
func vetCutHelper(vet string) {
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(filepath.Dir(vet), "space")}}
	os.Exit(side.vet(remote.DoorVet{Prefix: "vetted.", Command: vet}, nil))
}
