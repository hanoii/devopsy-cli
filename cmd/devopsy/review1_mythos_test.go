package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// A line names the login that wrote it, whatever login the server's deploy user has: the deploy
// user's record takes any login an address takes (setup.ParseDeployUser, remote.LoginName), and a
// script's lines are that user's.
//
// Bug, review 1: the form of user (activity.Forms, loginForm within 32 bytes) is narrower than the
// logins the record takes (a capital, a first digit, a letter outside ASCII, more than 32 bytes).
// On a server whose deploy user has such a login, Formed, which the writer runs over every line of
// a script's (--activity-write), empties user on each start, end, note and edit, while the lines
// Go writes itself keep it. One thing checked two ways: the form follows no owner
// (TestFormsTakeWhatTheirOwnersTake holds no login to remote.LoginName).
func TestReview1MythosALineKeepsItsWritersLogin(t *testing.T) {
	t.Parallel()
	for _, login := range []string{"deploy", "Deploy", "deploy.User", "1deploy", "déploy", strings.Repeat("d", 40)} {
		if name, err := setup.ParseDeployUser(setup.DeployUserText(login), remote.LoginName); err != nil || name != login {
			t.Fatalf("the deploy user's record refuses %q: %v", login, err)
		}
		l := activity.Formed(activity.Line{Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod", User: login})
		if l.User != login {
			t.Errorf("a line the deploy user %q wrote has user %q", login, l.User)
		}
	}
}

// A project user's wait given up says what held its lock, as the deploy user's does: held is a
// field a lock-gave-up has (docs/activity.md), which every script's act_gave_up writes, and the
// door writes each field a claim's kind has.
//
// Bug, review 1: askedFields lists lock and asked for a lock-gave-up, never held, so the door drops
// what held the lock from every project user's note, whose words then end at the lock's name.
func TestReview1MythosAClaimedGiveUpSaysWhatHeldItsLock(t *testing.T) {
	t.Parallel()
	l, ok := gaveUpLine("shop/prod", activity.LockRelease, "another release of shop/prod, running for 2m", "rollback")
	if !ok {
		t.Fatal("no line for a wait given up on the release lock")
	}
	l = activity.Formed(l)
	got, err := activity.Claimed(l, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if got.Lock != l.Lock || got.Asked != l.Asked || got.Held != l.Held {
		t.Errorf("the claim of a wait given up: lock %q, asked %q, held %q, want held %q", got.Lock, got.Asked, got.Held, l.Held)
	}
}

// A project user's read of its open operations answers starts and nothing else: what is no open
// record is dropped (userRecords), since the view takes each as an operation running or cut.
//
// Bug, review 1: userRecords takes any line Claimed takes that comes with a state: an end with its
// result, a note, a line of what devopsy ran. A project user's answer then puts up to
// maxUserRecords rows in the admin's --activity that no ask wrote and no cap counted, each at the
// time it names, as operations open: a release ended ok that is "running", a note that is "cut".
func TestReview1MythosAUsersOpenRecordIsAStartAlone(t *testing.T) {
	t.Parallel()
	var out strings.Builder
	for _, l := range []activity.Line{
		{Kind: activity.KindRelease, Phase: activity.PhaseEnd, Result: activity.ResultOK, Env: "shop/prod", Release: "20261201120000"},
		{Kind: activity.KindVarsSet, Phase: activity.PhaseEnd, Result: activity.ResultOK, Env: "shop/prod"},
		{Kind: activity.KindSwitch, Phase: activity.PhaseNote, Env: "shop/prod", Release: "20261201120000"},
		{Kind: activity.KindCommand, Phase: activity.PhaseExec, Env: "shop/prod", Command: "deploy"},
	} {
		l.T, l.Op = "2026-12-01T14:02:11.412Z", testOp
		fmt.Fprintln(&out, activity.OpenLine(activity.OpenRunning, l))
	}
	for _, e := range userRecords([]byte(out.String()), "devopsy-shop", "shop", testProjectID, strconv.Itoa(os.Getuid())) {
		t.Errorf("taken as an operation open (%s): a %s's %s, result %q", e.Open, e.Line.Kind, e.Line.Phase, e.Line.Result)
	}
}

// A project added again is a new tenant under its former user's login, told from it by its id
// (project): the view pairs no line of one with a line of the other, and the open operations it
// reads as that user are the live tenant's.
//
// Bug, review 1: opKey holds as and no project, so a new tenant's claimed end closes a former
// tenant's start left with no end (the same op, kind, environment and pid, each as it claims
// them); and openClaims takes a user's id from whichever of its open starts a map gives last, so
// the live tenant's open records are the former tenant's (userRecords' id, --json's project) on
// one read and its own on the next.
func TestReview1MythosAFormerTenantsLinesAreNotTheLiveOnes(t *testing.T) {
	t.Parallel()
	const former, live = "00000000000000aa", "00000000000000bb"
	line := func(t0, project, op, phase, more string) string {
		return fmt.Sprintf(`{"t":%q,"as":"devopsy-shop","project":%q,"claim":true,"op":%q,"kind":"release","phase":%q,"env":"shop/prod","pid":4000000%s}`,
			t0, project, op, phase, more)
	}
	ops := activityOps(activityEntries(strings.Join([]string{
		line("2026-11-01T14:00:00.000Z", former, testOp, "start", ""),
		line("2026-12-01T14:00:00.000Z", live, testOp, "end", `,"result":"ok"`),
	}, "\n")))
	if len(ops) != 2 {
		t.Errorf("a former tenant's start and the live tenant's end are %d row(s), want one each", len(ops))
	}
	es := activityEntries(strings.Join([]string{
		line("2026-11-01T14:00:00.000Z", former, "1764597611.000001", "start", ""),
		line("2026-12-01T14:00:00.000Z", live, "1764597611.000002", "start", ""),
	}, "\n"))
	for range 64 {
		if id := openClaims(es)["devopsy-shop"]; id != live {
			t.Fatalf("the user's open operations are read as project %s's, want the live tenant's, %s", id, live)
		}
	}
}

// A claim is a row of its own or a note of its user's own claimed operation, never a note under a
// line the door wrote.
//
// Bug, review 1: a one-line end owns the notes of its op, environment and pid (oneLine), whoever
// wrote them: the door's fact of a sync's key added (its op the sync's id, which its asker chose;
// its pid the door's, free once the door ended, which callerPid then keeps in a claim) takes a
// project user's claimed note as its own. The third place of one pattern, with noteOwner and
// serverOwner: a note placed by its op with no regard to whose line it is.
func TestReview1MythosAClaimIsNoNoteOfADoorsFact(t *testing.T) {
	t.Parallel()
	ops := activityOps(activityEntries(strings.Join([]string{
		`{"t":"2026-12-01T14:00:00.000Z","as":"devopsy-shop","project":"00000000000000aa","op":"1764597611.3fa2c1","kind":"sync-key-added","phase":"end","result":"ok","env":"shop/dev","user":"deploy","pid":80}`,
		`{"t":"2026-12-01T14:00:05.000Z","as":"devopsy-shop","project":"00000000000000aa","claim":true,"op":"1764597611.3fa2c1","kind":"switch","phase":"note","env":"shop/dev","release":"20261201120000","user":"deploy","pid":80}`,
	}, "\n")))
	if len(ops) != 2 || len(ops[0].notes) != 0 {
		t.Errorf("a claimed note beside the door's fact of its op, environment and pid: %d row(s), %d note(s) under the fact, want 2 rows and no note",
			len(ops), len(ops[0].notes))
	}
}

// The door's own fields are never an ask's, however the ask spells them: a line asked with every
// field of the door's set, with its keys in capitals, or with a key twice, is written with the
// door's time, user, project user and id, marked a claim, in the words of its kind, and with no
// field of a count's, a key's or a fact's. Sound as reviewed; in a helper process
// (doorComposeHelper), as the door's other requests.
func TestReview1MythosAnAskSetsNoFieldOfTheDoors(t *testing.T) {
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

// A line keeps the environment it is of, whatever names its owners take: a project's, an
// instance's and an environment's name have no cap of their own (remote.ValidName,
// remote.ValidEnvName), only their whole, a claim's file name (uids.EnvOwner, 255 bytes).
//
// Bug, review 1: EnvForm caps each part at 63 bytes and the whole at 191, which no owner does. A
// deploy user's environment with a longer name (a branch's, say) is released as any, and Formed
// then empties env on every line its scripts write, which the view shows as the server's own
// and --activity for that environment never finds; a project user's lines of such an environment
// are refused whole, each with a door-refused line and a line in refused.log.
func TestReview1MythosALineKeepsALongNamesEnvironment(t *testing.T) {
	t.Parallel()
	long := "feature-" + strings.Repeat("a", 60)
	if _, err := uids.EnvOwner("shop", "", long); err != nil || !remote.ValidEnvName(long) {
		t.Fatalf("an environment's name of %d bytes is refused by its owners: %v", len(long), err)
	}
	env := "shop/" + long
	if l := activity.Formed(activity.Line{Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: env}); l.Env != env {
		t.Errorf("a deploy user's line of an environment whose name has %d bytes has env %q", len(long), l.Env)
	}
	if _, err := activity.Claimed(activity.Line{Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: env}, "shop"); err != nil {
		t.Errorf("a project user's line of an environment whose name has %d bytes: %v", len(long), err)
	}
}

// Asks at once take their turns one by one: forty of one read's claim, each a door of its own,
// all answer 0, the log holds the key's one line, the project's state counts the rest, and
// nothing is counted unwritten or left as a sign for the server. Sound as reviewed; in helper
// processes (doorComposeHelper), as the door's other requests.
func TestReview1MythosAsksAtOnceWriteOneLineAKey(t *testing.T) {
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
