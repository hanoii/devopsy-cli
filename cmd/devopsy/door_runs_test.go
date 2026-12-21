package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/report"
	"golang.org/x/sys/unix"
)

// The door records each of its runs for a project user by its pid, its boot and its start, the
// records of runs no longer there removed (recordDoorRun), and the user's end ends every run
// still the same process, with what runs under it (a compose's plugin), then removes the records
// (endDoorRuns): a record whose pid is now another process (its start not the one recorded, or
// recorded in another boot) ends nothing, and a link named as a pid is a stale record.
func TestTheDoorsRunsEndWithTheirUser(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("a run's start is read from /proc")
	}
	dir := filepath.Join(t.TempDir(), "runs", "devopsy-shop")
	// A run with a child of its own, which tells its pid.
	run := exec.Command("sh", "-c", "sleep 60 & echo $!; wait")
	out, err := run.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan struct{})
	defer func() {
		_ = run.Process.Kill()
		<-waited
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(child, syscall.SIGKILL) }()
	go func() {
		_ = run.Wait()
		close(waited)
	}()
	// Another live process, recorded with a start not its own, as a pid taken again would be,
	// or with its own start in another boot: this test's own, which must outlive the end.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	boot := bootIDOf(deployUserHost())
	own, _ := procStat(strconv.Itoa(os.Getpid()))
	other := filepath.Join(dir, strconv.Itoa(os.Getpid()))
	for _, stale := range []doorRun{{boot: boot, start: "1"}, {boot: "another-boot", start: own.start}} {
		write(t, other, stale.String(), 0o600)
		if _, err := recordDoorRun(dir, run.Process.Pid); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(other); err == nil {
			t.Errorf("a stale record (%+v) stays once a run is recorded", stale)
		}
	}
	st, _ := procStat(strconv.Itoa(run.Process.Pid))
	if got := readString(filepath.Join(dir, strconv.Itoa(run.Process.Pid))); got != (doorRun{boot: boot, start: st.start}).String() {
		t.Fatalf("the run recorded %q, want its boot %q and its start %q", got, boot, st.start)
	}
	// Recorded again in another boot, and a link named as a pid: neither is a run.
	write(t, other, doorRun{boot: "another-boot", start: own.start}.String(), 0o600)
	if err := os.Symlink(filepath.Join(dir, strconv.Itoa(run.Process.Pid)), filepath.Join(dir, "1")); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := endDoorRuns(dir); err != nil {
		t.Fatal(err)
	}
	select {
	case <-waited:
	case <-time.After(startWait):
		t.Fatal("the recorded run did not end")
	}
	for !(syscall.Kill(child, 0) != nil || !processAlive(child)) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("the run's child outlived its end by 5 seconds")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Errorf("the runs' records stay once their user's end ended them")
	}
}

// A run recorded while its user's end runs keeps its record, unless that end ended it: the end
// removes only the records it read, so its user's next end finds the run. The window is the
// end's grace (a second), whenever a recorded run does not end at its SIGTERM, as a compose
// stalled on its own pipe does not.
func TestARunRecordedDuringItsUsersEndStaysRecorded(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("a run's start is read from /proc")
	}
	base := t.TempDir()
	dir := filepath.Join(base, "runs", "devopsy-shop")
	termed := filepath.Join(base, "termed")
	// A run that says when the end's SIGTERM reached it and outlives it, so the end waits its
	// grace: its child tells its pid, and the run goes on as a sleep under the same pid.
	first := exec.Command("sh", "-c", `trap 'echo >"$0"' TERM; sleep 60 & echo $!; wait; exec sleep 60`, termed)
	out, err := first.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	firstDone := make(chan struct{})
	defer func() {
		_ = first.Process.Kill()
		<-firstDone
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(child, syscall.SIGKILL) }()
	go func() {
		_ = first.Wait()
		close(firstDone)
	}()
	if _, err := recordDoorRun(dir, first.Process.Pid); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- endDoorRuns(dir) }()
	// The end listed its runs: its SIGTERM reached the first.
	for start := time.Now(); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(termed); err == nil {
			break
		}
		if time.Since(start) > startWait {
			t.Fatal("the end's SIGTERM did not reach the recorded run")
		}
	}
	// A second run starts while the end waits for the first, and records itself as the door does.
	second := exec.Command("sleep", "60")
	if err := second.Start(); err != nil {
		t.Fatal(err)
	}
	secondDone := make(chan struct{})
	go func() {
		_ = second.Wait()
		close(secondDone)
	}()
	defer func() {
		_ = second.Process.Kill()
		<-secondDone
	}()
	if _, err := recordDoorRun(dir, second.Process.Pid); err != nil {
		t.Fatalf("a run that starts while its user's end runs is not recorded: %v", err)
	}
	select {
	case err := <-ended:
		t.Fatalf("the end returned (%v) before the second run was recorded: nothing was checked", err)
	default:
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(startWait):
		t.Fatal("the end did not return")
	}
	if !processAlive(second.Process.Pid) {
		// Ended by that end: nothing is left to find.
		return
	}
	if r, ok := doorRuns(dir)[second.Process.Pid]; !ok || !r.live(second.Process.Pid) {
		t.Errorf("a run recorded while its user's end ran still runs and is recorded no more (%+v, recorded %v): no later end of the user's ends it", r, ok)
	}
}

// The door records its run in the deploy user's own directory, never in one its caller's
// environment names (DEVOPSY_HOME, XDG_CONFIG_HOME or HOME, where its sudo keeps them), as it
// reads its config (TestDoorIsAnsweredBeforeAnyProject): the record is where its user's end
// looks, and the deploy user makes no directory and removes no file where its caller says.
func TestTheDoorRecordsItsRunNowhereItsCallerNames(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("a run is recorded by its start, read from /proc")
	}
	const who = "devopsy-grant"
	devopsyHome, xdg, home := t.TempDir(), t.TempDir(), t.TempDir()
	for _, c := range []struct {
		env  []string
		runs string
	}{
		{[]string{"DEVOPSY_HOME=" + devopsyHome}, filepath.Join(devopsyHome, "door", "runs")},
		{[]string{"DEVOPSY_HOME=", "XDG_CONFIG_HOME=" + xdg}, filepath.Join(xdg, "devopsy", "door", "runs")},
		{[]string{"DEVOPSY_HOME=", "XDG_CONFIG_HOME=", "HOME=" + home}, filepath.Join(home, ".config", "devopsy", "door", "runs")},
	} {
		out, _ := runDevopsy(t, t.TempDir(), append(c.env, "SUDO_USER="+who), doorFlag, "request", "/nonexistent", "ps")
		if !strings.Contains(out, "refused: "+who+" is not a project user here") {
			t.Fatalf("the control: the door answers past its record, for a user the deploy user's config does not name (%s):\n%s", c.env[len(c.env)-1], out)
		}
		if _, err := os.Stat(c.runs); err == nil {
			t.Errorf("the door recorded its run under %s, which its caller's environment named (%s)", c.runs, c.env[len(c.env)-1])
		}
	}
}

// A request whose run cannot be recorded is refused for now where it starts something or gives
// access, before its line is written, as where its line cannot be written (factFirst), and says
// W0015 for the admin, its line the refusal alone; a stop or a read goes on: its user's end would not end a start it did not
// record, and a full disk must not keep a project from stopping. In the door's helper process
// (doorComposeHelper), its runs' directory under a file, which takes no record.
func TestARunUnrecordedRefusesItsStarts(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("a run is recorded by its start, read from /proc")
	}
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	fakeManifest(t, dir, plainManifest("private"), "registry.example.com/blog/private:1")
	notADir := filepath.Join(dir, "not-a-directory")
	write(t, notADir, "", 0o600)
	log := filepath.Join(dir, "activity.log")
	run := func(env ...string) (string, []activity.Line) {
		write(t, log, "", 0o600)
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"),
			"DEVOPSY_TEST_DOOR_RUNS="+filepath.Join(notADir, "runs"), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH")), env...)
		out, _ := c.CombinedOutput()
		return string(out), activityLinesAt(t, log)
	}
	out, ls := run("DEVOPSY_TEST_DOOR_VERB=up -d web", "DEVOPSY_TEST_DOOR_ASKED=up")
	// Its refusal, then the code it said as a line of the project's.
	if strings.Contains(out, "ARGS: compose ") || len(ls) != 2 || !doorLineIs(ls[0], activity.KindDoorRefused, "shop/prod") || ls[0].Code != report.DoorRecordsUnwritten.ID ||
		ls[1].Kind != activity.KindAdminCode || ls[1].Code != report.DoorRecordsUnwritten.ID {
		t.Errorf("a start whose run is unrecorded: its lines %+v, want its refusal and its code, W0015, nothing run:\n%s", ls, out)
	}
	if !strings.Contains(out, report.DoorRecordsUnwritten.ID) {
		t.Errorf("a start whose run is unrecorded does not say W0015:\n%s", out)
	}
	// The refusal is one for now, as the user is told, never a wait that ran out: none did.
	if len(ls) == 1 && (ls[0].Exit == nil || *ls[0].Exit != doorForNow) {
		t.Errorf("a start whose run is unrecorded: its line %+v, want its exit %d, for now", ls[0], doorForNow)
	}
	for _, env := range [][]string{{"DEVOPSY_TEST_DOOR_DOWN=-v", "DEVOPSY_TEST_DOOR_ASKED=down"}, {"DEVOPSY_TEST_DOOR_VERB=ps -a"}} {
		if out, _ := run(env...); !strings.Contains(out, "ARGS: compose ") {
			t.Errorf("%s, its run unrecorded, did not go on:\n%s", env[0], out)
		}
	}
}

// A record whose write fails leaves no file behind (recordDoorRun), here under a file size limit
// of none, which takes the file and none of its bytes as a full disk would. In a helper process
// (recordRunHelper): under that limit in the test's own, go test's log of the run fails to write
// and fails the package however its tests went.
func TestARunUnrecordedLeavesNoFile(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("a run is recorded by its start, read from /proc")
	}
	cmd := exec.Command(os.Args[0], "-test.run", "^$")
	cmd.Env = append(os.Environ(), "DEVOPSY_TEST_RECORD_RUN="+filepath.Join(t.TempDir(), "runs"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("a record under no file size: %v\n%s", err, out)
	}
}

// recordRunHelper records its own run in dir under a file size limit of none, for
// TestARunUnrecordedLeavesNoFile, exiting 1 with what went wrong: a record written, or its file
// left behind.
func recordRunHelper(dir string) {
	var l unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_FSIZE, &l); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	l.Cur = 0
	if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &l); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	if _, err := recordDoorRun(dir, os.Getpid()); err == nil {
		fmt.Println("a record past the file size limit was written")
		os.Exit(1)
	}
	if _, err := os.Lstat(filepath.Join(dir, strconv.Itoa(os.Getpid()))); err == nil {
		fmt.Println("a record whose write failed left its file")
		os.Exit(1)
	}
	os.Exit(0)
}
