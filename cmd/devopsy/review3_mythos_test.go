package main

import (
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// A project user's open record as the admin's --activity takes it (userRecords) holds nothing of
// the door's from what the user's read answered: its as, project and claim are the live user's by
// the list, its user the reader's login, its words its kind's, and no key of its own is carried,
// whatever the record says of them, inside its start or beside it. What it claims (by) stays
// what it claimed, shown as a claim. Sound as reviewed: activity.DoorClaim sets the door's
// fields after activity.Claimed built the line anew, for the door's claims and the view's
// records alike.
func TestReview3MythosAUsersRecordHoldsNoFieldOfTheDoors(t *testing.T) {
	t.Parallel()
	const t0 = "2026-12-01T14:02:11.412Z"
	hostile := `{"open":{"t":"` + t0 + `","as":"root","project":"00000000000000bb","claim":false,"op":"` + testOp +
		`","kind":"release","phase":"start","env":"shop/prod","release":"20261201120000","user":"root","by":"the admin",` +
		`"msg":"the server was set up","for":"blog","count":7,"capped":"release","boot":"no boot","evil":1},` +
		`"state":"running","as":"root","project":"00000000000000bb","claim":false,"user":"root"}`
	es := userRecords([]byte(hostile+"\n"), "devopsy-shop", "shop", testProjectID, strconv.Itoa(os.Getuid()))
	if len(es) != 1 {
		t.Fatalf("%d records taken, want the one start: %+v", len(es), es)
	}
	l := es[0].Line
	// Its boot is another test's (TestReview3MythosAUsersRecordTellsNoBootButItsOwn).
	want := activity.Line{T: t0, Op: testOp, Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod", Release: "20261201120000",
		By: "the admin", User: currentLogin().name, As: "devopsy-shop", Project: testProjectID, Claim: true, Boot: l.Boot}
	k, _ := activity.KindOf(activity.KindRelease)
	want.Msg = k.Words(want)
	if !reflect.DeepEqual(l, want) {
		t.Errorf("the record taken\n%+v\nwant\n%+v", l, want)
	}
	if es[0].Open != activity.OpenRunning || strings.Contains(es[0].Raw, "evil") || strings.Contains(es[0].Raw, "the server was set up") || strings.Contains(es[0].Raw, "00000000000000bb") {
		t.Errorf("the record carries words or keys of its own: %s", es[0].Raw)
	}
	if who := whoOf(l); who != "devopsy-shop (claims the admin)" {
		t.Errorf("whose the record reads as: %q", who)
	}
}

// A project user's open record is its operation's start, written when it started: the view
// shows it with the boot it was written at, as it keeps its time, or with none, never with the
// boot of whoever reads it later, which says the operation started since the last boot.
//
// Found in review 3, fixed: the view (userRecords) gave a record the boot it was read at, so an
// operation a reboot cut showed, in --json, the boot after it beside the pid of the boot before.
// DoorClaim now takes the boot from its caller, and the view passes the record's own.
func TestReview3MythosAUsersRecordTellsNoBootButItsOwn(t *testing.T) {
	t.Parallel()
	// The boot the operation started at, a reboot ago.
	const started = "5f1c2e9a-0d1e-4c4e-9a43-1b2c3d4e5f60"
	if !activity.Fits("boot", started) {
		t.Fatalf("%s is no boot id by its form", started)
	}
	record := activity.OpenLine(activity.OpenCut, activity.Line{T: "2026-12-01T14:02:11.412Z", Op: testOp, Kind: activity.KindRelease, Phase: activity.PhaseStart,
		Env: "shop/prod", Release: "20261201120000", Pid: 99999999, Boot: started})
	es := userRecords([]byte(record+"\n"), "devopsy-shop", "shop", testProjectID, strconv.Itoa(os.Getuid()))
	if len(es) != 1 || es[0].Open != activity.OpenCut {
		t.Fatalf("the record taken: %+v", es)
	}
	if boot := es[0].Line.Boot; boot != started {
		t.Errorf("a record written at boot %s is shown at boot %q:\n%s", started, boot, es[0].Raw)
	}
	// A boot not of its form is none, never the reader's.
	bad := strings.Replace(record, started, "not-a-boot", 1)
	if es := userRecords([]byte(bad+"\n"), "devopsy-shop", "shop", testProjectID, strconv.Itoa(os.Getuid())); len(es) != 1 || es[0].Line.Boot != "" {
		t.Errorf("a record whose boot is no boot's form: %+v", es)
	}
}
