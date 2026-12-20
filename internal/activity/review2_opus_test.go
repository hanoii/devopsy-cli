package activity

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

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
