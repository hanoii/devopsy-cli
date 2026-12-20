package activity

import (
	"path/filepath"
	"slices"
	"strconv"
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

// Claims spend no place of the facts': a project user's devopsy that asks for more lines than its
// claims' total, on more environments than its over keys, has its total of claims written and no
// more, one not-written line a kind for the rest, and the door's own line after them is written as
// the hour's first fact; the claims over their total are counted, written as a count's line a
// kind, the user's own claim, once the hour is past, and nothing is counted unwritten for the
// server. Sound as reviewed.
func TestReview1MythosClaimsSpendNoPlaceOfTheFacts(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	state := filepath.Join(root, who.Project, "state")
	caps := DoorCapsOf(0)
	var claims []Line
	for i := range caps.Total + 2*doorOverKeys {
		ask := Line{Kind: KindSwitch, Phase: PhaseNote, Env: "shop/e" + strconv.Itoa(i) + "/prod", Release: "20261201120000"}
		if i%2 == 1 {
			ask = Line{Kind: KindRelease, Phase: PhaseStart, Env: "shop/e" + strconv.Itoa(i) + "/prod", Release: "20261201120000"}
		}
		claim, err := Claimed(ask, "shop")
		if err != nil {
			t.Fatal(err)
		}
		claim.As, claim.Project, claim.User = who.As, who.Project, "deploy"
		claims = append(claims, claim)
	}
	doorTurns(t, g, state, who, caps, claims...)
	fact := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project, User: "deploy"}
	if got := fateNames(doorTurns(t, g, state, who, caps, fact)); !slices.Equal(got, []string{"written"}) {
		t.Errorf("the door's own line after %d claims: %v", len(claims), got)
	}
	written, over, facts := 0, 0, 0
	for _, l := range logLinesAt(t, g.Path) {
		switch {
		case l.As != who.As || l.Project != who.Project:
			t.Errorf("a line of no project user's: %+v", l)
		case !l.Claim:
			facts++
		case l.Kind == KindNotWritten:
			over++
		default:
			written++
		}
	}
	if written != caps.Total || over != 2 || facts != 1 {
		t.Errorf("%d claims written, %d not-written lines, %d facts, want %d, 2 (a kind each) and 1", written, over, facts, caps.Total)
	}
	// The hour over: the counts of the claims past their total, the user's own.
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
	counted := 0
	for _, l := range countLines(t, g.Path) {
		if !l.Claim || l.As != who.As || l.Kind != KindNotWritten {
			t.Errorf("a count's line of the claims past their total: %+v", l)
		}
		counted += l.Count
	}
	if want := len(claims) - caps.Total - 2; counted != want {
		t.Errorf("%d claims counted past the total, want %d", counted, want)
	}
	if n := UnwrittenCount(g.Unwritten); n != 0 {
		t.Errorf("%d line(s) counted unwritten for the server", n)
	}
}
