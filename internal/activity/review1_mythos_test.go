package activity

import (
	"path/filepath"
	"slices"
	"testing"
)

// A claim counted is a claim still: the count of a project user's claimed lines of one key in an
// hour (a read, a forward) is that user's and its project's and marked a claim, in the admin's
// pending rows and in its line once the hour is past, as the key's first line was; and a count
// the door kept is written, never dropped and counted against the server.
//
// Bug, review 1: read's and forward's count keys (Kinds' CountKey) hold no as, project or claim,
// and a door's count is its key's fields alone (countEntry.countLine). So the second claimed read
// of an hour is pending for the admin's --activity (DoorPendingLines) as a line of no project
// user's and no claim, its by the one the project user claimed, which reads as that person's own
// read; and once the hour is past, the turn finds the count's line is not its user's
// (DoorWho.owns), drops it and counts one line unwritten for the server (W0016), which a flush's
// turn, having no line of its own, leaves standing: the log never says the count, and a project
// user raises W0016 with two asks an hour.
func TestReview1MythosAClaimsCountIsTheClaimsStill(t *testing.T) {
	t.Parallel()
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	for _, ask := range []Line{
		{Kind: KindRead, Phase: PhaseNote, Env: "shop/prod", What: ReadEnv, By: "admin@example.com"},
		{Kind: KindForward, Phase: PhaseExec, Env: "shop/prod", Service: "db", Port: 5432, By: "admin@example.com"},
	} {
		t.Run(ask.Kind, func(t *testing.T) {
			t.Parallel()
			g, _ := doorTestLog(t)
			root := filepath.Join(filepath.Dir(g.Path), "turns")
			state := filepath.Join(root, who.Project, "state")
			claim, err := Claimed(ask, "shop")
			if err != nil {
				t.Fatal(err)
			}
			// As the door fills a claim (doorLines.fill).
			claim.As, claim.Project, claim.User = who.As, who.Project, "deploy"
			if got := fateNames(doorTurns(t, g, state, who, DoorCapsOf(0), claim, claim, claim)); !slices.Equal(got, []string{"written", "counted", "counted"}) {
				t.Fatalf("the fates of one claim asked three times: %v", got)
			}
			ps := DoorPendingLines(root, liveOwners(who), nil)
			if len(ps) != 1 || ps[0].Line.Count != 2 {
				t.Fatalf("the pending counts: %+v", ps)
			}
			if l := ps[0].Line; !l.Claim || l.As != who.As || l.Project != who.Project {
				t.Errorf("a claim's pending count, as the admin's --activity gets it: claim %v, as %q, project %q, by %q", l.Claim, l.As, l.Project, l.By)
			}
			// The hour over: the state as a past hour's, then a flush's turn.
			st := ReadDoorState(state)
			st.Hour = "2000-01-01T00:00:00Z"
			for _, e := range st.Counts {
				e.Hour = st.Hour
			}
			if err := st.write(state); err != nil {
				t.Fatal(err)
			}
			if err := flushTurn(t, g, state, who); err != nil {
				t.Fatal(err)
			}
			counts := countLines(t, g.Path)
			if len(counts) != 1 || counts[0].Count != 2 || !counts[0].Claim || counts[0].As != who.As || counts[0].Project != who.Project {
				t.Errorf("the count's line once its hour is past, want one of 2, the user's claim: %+v", counts)
			}
			if n := UnwrittenCount(g.Unwritten); n != 0 {
				t.Errorf("%d line(s) counted unwritten for the server (W0016) by a project user's claims", n)
			}
		})
	}
}
