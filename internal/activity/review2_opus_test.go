package activity

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A list of services a script writes (a release's services left down, those started again)
// keeps every service compose takes by name, its schema's ^[a-zA-Z0-9._-]+$, or counts the one
// it cannot keep: a line never says fewer services were left down than were.
//
// Found in review 2 (a bug, kept failing until fixed): Formed, now run on every script's line,
// holds down to ServiceName and changed to wordForm, both narrower than compose's names (a
// leading _, . or -), and drops such a service uncounted, where main wrote the list as given.
func TestReview2OpusAServicesListLosesNoServiceComposeTakes(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"_worker", ".cache", "-x"} {
		down := Formed(Line{Kind: KindLeftDown, Phase: PhaseNote, Env: "shop/prod", Down: []string{"app", name}})
		if len(down.Down)+down.DownMore != 2 {
			t.Errorf("services app and %s left down: the line says %v and %d more", name, down.Down, down.DownMore)
		}
		up := Formed(Line{Kind: KindStartedAgain, Phase: PhaseNote, Env: "shop/prod", Changed: []string{"app", name}})
		if len(up.Changed)+up.More != 2 {
			t.Errorf("services app and %s started again: the line says %v and %d more", name, up.Changed, up.More)
		}
	}
}

// A claimed lock-gave-up names the lock it gave up on: one a project user's devopsy never waits
// on itself (not in claimLocks) is no line of the claim's to write, as Go's own writer writes
// none for a lock that is none (gaveUpLine), never a line whose words name no lock.
//
// Found in review 2 (a bug, kept failing until fixed): Claimed clears a lock off claimLocks and
// writes the line still, its words "gave up waiting for the  lock".
func TestReview2OpusAClaimedGiveUpNamesItsLock(t *testing.T) {
	t.Parallel()
	for _, lock := range []string{LockKeys, LockSetup, LockUIDs, LockStart, LockProjectUsers, LockActivity, ""} {
		ask := Line{Kind: KindLockGaveUp, Phase: PhaseNote, Env: "shop/prod", Lock: lock, Asked: "release", Held: "another release"}
		l, err := Claimed(ask, "shop")
		if err != nil {
			continue
		}
		b, err := Encode(l, time.Now(), MaxDoorLine)
		if err != nil {
			t.Fatal(err)
		}
		var back Line
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatal(err)
		}
		if back.Lock == "" || strings.Contains(back.Msg, "the  lock") {
			t.Errorf("a wait given up on lock %q, claimed: written with lock %q, its words %q", lock, back.Lock, back.Msg)
		}
	}
}
