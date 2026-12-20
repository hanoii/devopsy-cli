package main

import (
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
