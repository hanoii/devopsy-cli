package activity

import (
	"strings"
	"testing"
)

// Review round 1 (Mythos) of feat/activity-removals: each test fails on the bug its comment names.

// Bug: an open removal shown from its record alone (its start not read: rotated out, or older
// than the window asked) is worded as a start, "removing <what> <the ids asked>", from a record
// that holds the ids that went (RecordOf): it names none at first, "removing releases " with
// nothing after it, then names the ids already removed as the ones being removed. A record's
// list is what went, which only an end's words say.
func TestReview1MythosOpenRemovalFromItsRecordSaysWhatWent(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{KindReleasesRemove, KindSnapshotRemove} {
		record := RecordOf(Line{Op: "1.a", Kind: kind, Phase: PhaseStart, Env: "shop/prod", Pid: 7, Changed: []string{"20261201000000", "20261202000000"}})
		if msg := Parse(OpenLine(OpenRunning, record)).Line.Msg; msg != strings.TrimSpace(msg) || strings.HasSuffix(msg, "removing "+removalOf(record)) {
			t.Errorf("an open %s shown from its record, nothing removed yet, says %q: a list of no ids", kind, msg)
		}
		// Its first id went, the second is being removed.
		record.Changed = []string{"20261201000000"}
		if msg := Parse(OpenLine(OpenRunning, record)).Line.Msg; strings.HasPrefix(msg, "removing "+removalOf(record)+" 20261201000000") {
			t.Errorf("an open %s shown from its record, 20261201000000 removed and 20261202000000 next, says %q: the id that went as the one being removed", kind, msg)
		}
	}
}
