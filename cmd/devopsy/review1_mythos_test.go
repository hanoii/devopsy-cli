package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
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
