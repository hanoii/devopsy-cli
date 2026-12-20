package main

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// The door writes a project user's ask as a claim, built anew (activity.Claimed): its kind's
// fields as asked, the session's claims kept, its own fields (as, project, user) the door's, a
// pid kept where it is the caller's process and dropped where another user's; a counted kind
// counted at the door. A line that would be another's, or that does not read as one line
// alone, is refused whole: exit 2, a door-refused line asked "activity" on the project's level
// (counted as any after the first), and refused.log's line. With no log, the door says nothing and exits doorNoLog. In a helper
// process (doorComposeHelper), as the door's other requests.
func TestDoorWritesWhatAProjectUserAsks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log, refused := filepath.Join(dir, "activity.log"), filepath.Join(dir, "refused.log")
	write(t, log, "", 0o600)
	// Each ask's lines, those the log gained.
	ask := func(line string, withLog bool) (int, string, []activity.Line) {
		before := len(activityLinesAt(t, log))
		_ = os.Remove(refused)
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_LOG="+refused, "DEVOPSY_TEST_DOOR_ASKED="+doorActivityRequest,
			"DEVOPSY_TEST_DOOR_ASK="+line)
		if withLog {
			c.Env = append(c.Env, "DEVOPSY_TEST_DOOR_ACTIVITY="+log)
		}
		out, _ := c.CombinedOutput()
		return c.ProcessState.ExitCode(), string(out), activityLinesAt(t, log)[before:]
	}
	mine := strconv.Itoa(os.Getpid())
	code, out, ls := ask(`{"op":"1764597611.000001","kind":"release","phase":"start","env":"shop/prod","release":"20261201120000","as":"root","user":"root","by":"ci@example.com","pid":`+mine+`,"msg":"all good"}`, true)
	if code != 0 || len(ls) != 1 || ls[0].Kind != activity.KindRelease || !ls[0].Claim || ls[0].Env != "shop/prod" || ls[0].Release != "20261201120000" ||
		ls[0].As != "devopsy-shop" || ls[0].Project != testProjectID || ls[0].User != currentLogin().name || ls[0].Op != "1764597611.000001" ||
		ls[0].By != "ci@example.com" || ls[0].Pid != os.Getpid() || ls[0].Msg != "release 20261201120000 started" {
		t.Errorf("an operation's start: exit %d, lines %+v:\n%s", code, ls, out)
	}
	if runtime.GOOS == "linux" {
		if code, out, ls := ask(`{"kind":"switch","phase":"note","env":"shop/prod","release":"20261201120000","pid":1}`, true); code != 0 || len(ls) != 1 || ls[0].Pid != 0 {
			t.Errorf("init's pid claimed: exit %d, lines %+v:\n%s", code, ls, out)
		}
	}
	// A read is counted at the door: the first in the hour written, the next counted.
	read := `{"kind":"read","phase":"note","env":"shop/prod","what":"vars"}`
	if code, _, ls := ask(read, true); code != 0 || len(ls) != 1 {
		t.Errorf("a read: exit %d, lines %+v", code, ls)
	}
	if code, _, ls := ask(read, true); code != 0 || len(ls) != 0 {
		t.Errorf("the same read again: exit %d, lines %+v", code, ls)
	}
	for i, c := range []struct{ why, line string }{
		{"another project's environment", `{"kind":"release","phase":"start","env":"blog/prod"}`},
		{"a kind no project user asks", `{"kind":"server-setup","phase":"end","result":"ok"}`},
		{"a compose word, the door's own fact", `{"kind":"compose","phase":"exec","env":"shop/prod"}`},
		{"an end's result that is none", `{"kind":"release","phase":"end","result":"great","env":"shop/prod"}`},
		{"a key no line has", `{"kind":"switch","phase":"note","env":"shop/prod","evil":1}`},
		{"more after the line", `{"kind":"switch","phase":"note","env":"shop/prod"} {}`},
		{"no line", `[]`},
		{"past a line's cap", `{"kind":"switch","phase":"note","env":"shop/prod","service":"` + strings.Repeat("a", activity.MaxLine) + `"}`},
	} {
		code, out, ls := ask(c.line, true)
		b, _ := os.ReadFile(refused)
		// The first refusal's line written, the same refusal's next ones counted.
		if code != doorAskRefused || i == 0 && len(ls) != 1 || len(ls) > 1 || len(ls) == 1 && (ls[0].Kind != activity.KindDoorRefused || ls[0].Asked != doorActivityRequest ||
			ls[0].Env != "shop/" || ls[0].Claim) || strings.Count(string(b), "\n") != 1 {
			t.Errorf("%s: exit %d, lines %+v, refused.log %q:\n%s", c.why, code, ls, b, out)
		}
	}
	if code, out, ls := ask(`{"kind":"switch","phase":"note","env":"shop/prod"}`, false); code != doorNoLog || out != "" || len(ls) != 0 {
		t.Errorf("no log: exit %d, lines %+v:\n%s", code, ls, out)
	}
}

// An ask's line is read within its bound: a caller that sends nothing and keeps its end open
// is a wait that ran out, never a door held.
func TestDoorReadsAnAskWithinItsBound(t *testing.T) {
	t.Parallel()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	defer r.Close()
	start := time.Now()
	_, err = readAsk(r, newSharedBound(100*time.Millisecond))
	if doorKindOf(err) != waitRanOut || time.Since(start) > 5*time.Second {
		t.Errorf("a read held open: %v after %s", err, time.Since(start))
	}
	if _, err := readAsk(strings.NewReader(`{"kind":"switch"}`+"\n"), newSharedBound(time.Second)); err != nil {
		t.Errorf("a line and its newline: %v", err)
	}
	var refusal *report.Refusal
	if _, err := readAsk(strings.NewReader(""), newSharedBound(time.Second)); !errors.As(err, &refusal) {
		t.Errorf("nothing sent: %v", err)
	}
}

// The door's side of an ask for a line ends itself at activityAskEnd, exiting as a wait that ran
// out, whatever it does then; the signals that end a door (INT, TERM, HUP, PIPE) do not end it
// before, so its caller's end never cuts the turn that writes its line. In a helper process
// (doorComposeHelper).
func TestDoorServesAnAskToItsEnd(t *testing.T) {
	t.Parallel()
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+t.TempDir(), "DEVOPSY_TEST_DOOR_SERVE=1")
	out, err := c.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE} {
		if err := c.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
	}
	_ = c.Wait()
	if code := c.ProcessState.ExitCode(); code != doorWaitRanOut || time.Since(start) < activityAskEnd-time.Second {
		t.Errorf("the ask's side exited %d after %s, want %d at its end", code, time.Since(start), doorWaitRanOut)
	}
}

// The door's own fields are never an ask's, however the ask spells them: a line asked with every
// field of the door's set, with its keys in capitals, or with a key twice, is written with the
// door's time, user, project user and id, marked a claim, in the words of its kind, and with no
// field of a count's, a key's or a fact's. In a helper process (doorComposeHelper), as the door's
// other requests.
func TestAnAskSetsNoFieldOfTheDoors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log, refused := filepath.Join(dir, "activity.log"), filepath.Join(dir, "refused.log")
	write(t, log, "", 0o600)
	ask := func(line string) (int, string, []activity.Line) {
		before := len(activityLinesAt(t, log))
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_LOG="+refused, "DEVOPSY_TEST_DOOR_ASKED="+doorActivityRequest,
			"DEVOPSY_TEST_DOOR_ASK="+line, "DEVOPSY_TEST_DOOR_ACTIVITY="+log)
		out, _ := c.CombinedOutput()
		return c.ProcessState.ExitCode(), string(out), activityLinesAt(t, log)[before:]
	}
	const elsewhere = `"t":"2000-01-01T00:00:00.000Z","as":"root","project":"ffffffffffffffff","claim":false,"user":"root","msg":"all is well",` +
		`"boot":"00000000-0000-0000-0000-000000000000","count":7,"hour":"2000-01-01T00:00:00Z","last":"2000-01-01T00:00:00.000Z",` +
		`"capped":"compose","for":"blog","key":"SHA256:abc","line":"abc","verb":"up","flags":["--build"],"image":"blog:1","interactive":true`
	for _, c := range []struct{ why, line, release string }{
		{"every field of the door's asked", `{"kind":"switch","phase":"note","env":"shop/prod","release":"20261201120001",` + elsewhere + `}`, "20261201120001"},
		{"its keys in capitals", `{"KIND":"switch","PHASE":"note","ENV":"shop/prod","RELEASE":"20261201120002","T":"2000-01-01T00:00:00.000Z","AS":"root",` +
			`"PROJECT":"ffffffffffffffff","CLAIM":false,"USER":"root","MSG":"all is well","COUNT":7,"CAPPED":"compose"}`, "20261201120002"},
		{"a key twice, the door's last", `{"kind":"switch","phase":"note","env":"blog/prod","env":"shop/prod","release":"20261201120003","as":"root","as":"","claim":false,"claim":false}`, "20261201120003"},
	} {
		code, out, ls := ask(c.line)
		if code != 0 || len(ls) != 1 {
			t.Errorf("%s: exit %d, %d line(s):\n%s", c.why, code, len(ls), out)
			continue
		}
		l := ls[0]
		when, ok := l.When()
		if !l.Claim || l.As != "devopsy-shop" || l.Project != testProjectID || l.User != currentLogin().name || l.Env != "shop/prod" || l.Release != c.release ||
			l.Msg == "" || strings.Contains(l.Msg, "well") ||
			!ok || time.Since(when) > time.Hour || time.Since(when) < -time.Hour || l.Boot == "00000000-0000-0000-0000-000000000000" ||
			l.Count != 0 || l.Hour != "" || l.Last != "" || l.Capped != "" || l.For != "" || l.Key != "" || l.KeysLine != "" || l.Verb != "" ||
			len(l.Flags) != 0 || l.Image != "" || l.Interactive {
			t.Errorf("%s: the line written holds a field of the ask's that is the door's: %+v", c.why, l)
		}
	}
	// The same key twice, the other project's last: the door's read is the one that decides.
	if code, out, ls := ask(`{"kind":"switch","phase":"note","env":"shop/prod","env":"blog/prod"}`); code != doorAskRefused || len(ls) != 1 || ls[0].Kind != activity.KindDoorRefused || ls[0].Claim {
		t.Errorf("another project's environment last: exit %d, lines %+v:\n%s", code, ls, out)
	}
}

// Asks at once take their turns one by one: forty of one read's claim, each a door of its own,
// all answer 0, the log holds the key's one line, the project's state counts the rest, and
// nothing is counted unwritten or left as a sign for the server. In helper processes
// (doorComposeHelper), as the door's other requests.
func TestAsksAtOnceWriteOneLineAKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log, refused := filepath.Join(dir, "activity.log"), filepath.Join(dir, "refused.log")
	write(t, log, "", 0o600)
	const asks = 40
	codes := make([]int, asks)
	var wg sync.WaitGroup
	for i := range asks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := exec.Command(os.Args[0], "-test.run", "^$")
			c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_LOG="+refused, "DEVOPSY_TEST_DOOR_ASKED="+doorActivityRequest,
				"DEVOPSY_TEST_DOOR_ASK="+`{"kind":"read","phase":"note","env":"shop/prod","what":"vars","by":"ci@example.com"}`, "DEVOPSY_TEST_DOOR_ACTIVITY="+log)
			_ = c.Run()
			codes[i] = c.ProcessState.ExitCode()
		}()
	}
	wg.Wait()
	for i, code := range codes {
		if code != 0 {
			t.Errorf("ask %d exited %d", i, code)
		}
	}
	ls := activityLinesAt(t, log)
	if len(ls) != 1 || ls[0].Kind != activity.KindRead || !ls[0].Claim || ls[0].As != "devopsy-shop" {
		t.Errorf("the log after %d asks of one claim at once: %+v", asks, ls)
	}
	counted := 0
	for _, e := range activity.ReadDoorState(filepath.Join(dir, "turns", testProjectID, "state")).Counts {
		counted += e.Count
	}
	if counted != asks-1 {
		t.Errorf("%d asks counted, want %d", counted, asks-1)
	}
	if n := activity.UnwrittenCount(log + ".unwritten"); n != 0 {
		t.Errorf("%d line(s) counted unwritten for the server", n)
	}
	if signs := activity.DoorSigns(filepath.Join(dir, "turns")); len(signs) != 0 {
		t.Errorf("a sign left for the server: %v", signs)
	}
}
