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
// Found in review 2, fixed: Formed held down and changed to forms narrower than compose's names
// (a leading _, . or -) and dropped such a service uncounted. Both now take compose's names, and
// a list counts every name it drops.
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
// Found in review 2, fixed: Claimed cleared a lock off claimLocks and wrote the line still, its
// words "gave up waiting for the  lock"; it now refuses the ask whole.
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
