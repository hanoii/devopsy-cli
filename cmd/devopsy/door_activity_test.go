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

// The door's side of an ask for a line says nothing but its wait for the project's turn
// (askSaying): the default logger writes nowhere, its codes still told, and the logger given is
// the one it replaced, which the turn's wait says through (doorTurns.say).
//
// Not parallel: it sets the default logger.
func TestDoorAsksSayOnlyTheirTurnsWait(t *testing.T) {
	old := report.Default()
	defer report.SetDefault(old)
	var said strings.Builder
	var told []string
	l := report.New(&said, false, 0)
	l.OnCode = func(c report.Code) { told = append(told, c.ID) }
	report.SetDefault(l)
	say := askSaying()
	report.Error("refused: anything")
	report.Default().SayForAdmin(report.WarnLevel, report.ActivityUnwritten)
	if said.String() != "" || len(told) != 1 {
		t.Errorf("an ask's other words said %q, codes told %v", said.String(), told)
	}
	say.Info("waiting")
	if said.String() != "devopsy: waiting\n" {
		t.Errorf("the turn's wait said %q", said.String())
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
