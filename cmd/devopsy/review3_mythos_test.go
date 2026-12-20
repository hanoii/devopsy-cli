package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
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

// Every wait of the door's side of an ask for a line is said, as its wait for the project's turn
// is: the ask's caller passes on what the door proved (doorAsked), so a wait the door says through
// a logger that writes nowhere is a project user's command waiting in silence.
//
// Found in review 3 (a bug, kept failing until fixed): askSaying makes the default logger write
// nowhere and hands the one it replaced to the turn's wait alone (doorTurns.say). The door's wait
// for the live users' list's lock, which every request's start takes (begin, serverDoorUsers) and
// every tenant's door and the admin's --project-users hold in turn, says through the default
// logger: in an ask it waits out the ask's bound and says nothing. Round 2's fix announces one of
// an ask's waits, not an ask's wait. What says this wait must still say nothing while the list's
// lock is held (TestReview3MythosTheUsersListsLockIsHeldSayingNothing).
//
// Not parallel: it sets the default logger.
func TestReview3MythosAnAsksWaitForTheUsersListIsSaid(t *testing.T) {
	old := report.Default()
	defer report.SetDefault(old)
	var said strings.Builder
	report.SetDefault(report.New(&said, false, 0))
	// As runDoor readies an ask's side, then takes its users (begin).
	askSaying()
	users := serverDoorUsers()
	users.dir, users.read, users.wait = t.TempDir(), func() (*remote.Door, error) { return nil, nil }, 200*time.Millisecond
	// Another request's rewrite of the list, under way.
	held, err := pathlock.Take(door.LiveUsersOf(users.dir)+".lock", "the list", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := users.rewrite(); doorKindOf(err) != waitRanOut {
		t.Fatalf("a rewrite behind another's: %v", err)
	}
	if !strings.Contains(said.String(), "waiting for another rewrite of the live project users' list") {
		t.Errorf("an ask's side waited for the live users' list and said nothing: %q", said.String())
	}
}

// A line the door proved, passed on by the ask that held its stderr, is said as the caller's
// logger says any line of devopsy's own (report.Logger.PassOn, as a held ask's, doorAnswered):
// painted by how it starts where the logger paints, which a terminal with no session shows (a
// project user's shell on the host).
//
// Found in review 3 (a bug, kept failing until fixed): doorAsked passes the door's wait on to the
// default logger's writer (report.PassingOn on proverOf), around the logger, a second way to say
// a door's proven line on: where that writer proves nothing the line is written as text, with no
// color, among lines that have theirs.
//
// Not parallel: it sets PATH and the default logger.
func TestReview3MythosAWaitPassedOnIsSaidAsTheLoggerSaysIt(t *testing.T) {
	bin := t.TempDir()
	proved := filepath.Join(bin, "proved")
	const notice = "devopsy: waiting for another request's write to the server's activity log, up to 1 second"
	write(t, proved, notice+"\n", 0o644)
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\ncat >/dev/null\n"+doorSays(proved)+"exit 0\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := report.Default()
	defer report.SetDefault(old)
	var said, own strings.Builder
	// The same words as the logger says them of its own, color on.
	report.New(&own, true, 0).Info(strings.TrimPrefix(notice, report.Prefix))
	report.SetDefault(report.New(&said, true, 0))
	if err := askActivity([]byte(`{"kind":"switch","phase":"note","env":"shop/prod"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if said.String() != own.String() {
		t.Errorf("the door's wait passed on reads\n%q\nwhere the logger's own line reads\n%q", said.String(), own.String())
	}
}

// A project user's open record is its operation's start, written when it started: the view
// shows it with the boot it was written at, as it keeps its time, or with none, never with the
// boot of whoever reads it later, which says the operation started since the last boot.
//
// Found in review 3 (a bug, kept failing until fixed): round 2's one builder (activity.DoorClaim)
// sets the boot of its caller, which at the door is the boot the line is written at and in the
// view (userRecords) the boot the record is read at. An operation a reboot cut shows, in --json,
// the boot after it beside the pid of the boot before, where the door's line for its start
// holds the boot it started at and a deploy user's own record keeps its own (openRecords).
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
	if boot := es[0].Line.Boot; boot != "" && boot != started {
		t.Errorf("a record written at boot %s is shown at boot %s, its reader's:\n%s", started, boot, es[0].Raw)
	}
}

// What the door says goes to its caller's stderr as it comes, and that is the caller's own pipe
// (sudo hands the door its caller's descriptors, the door's rule saying !use_pty): a caller that
// does not read it stops the door at its next line. So the door says nothing while it holds a
// lock that every tenant's request takes, as it says nothing in a project's turn (turnSay): the
// live users' list's lock (doorUsers.writeUnderLock), which every request's start takes.
//
// Found in review 3 (a bug of the door's from before this branch, kept failing until fixed): a
// wait for the list's lock says its end ("done waiting for ...", boundedWait.wait) once it took
// the lock, on the caller's stderr. A project user whose door had to wait (two requests of its
// own at once) and whose pipe has no room for that line holds the list's lock for as long as it
// likes: every tenant's request then waits liveUsersWait and is refused, and so is the admin's
// --project-users. An ask for a line says nothing there only since its default logger writes
// nowhere (askSaying).
func TestReview3MythosTheUsersListsLockIsHeldSayingNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := door.LiveUsersOf(dir) + ".lock"
	// Another request's rewrite of the list, under way.
	other, err := pathlock.Take(path, "the list", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	others, waiting := true, make(chan struct{})
	var under []string
	said := review3MythosWriter(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		if others {
			// The wait's first line, the lock still the other request's.
			select {
			case <-waiting:
			default:
				close(waiting)
			}
			return len(p), nil
		}
		// The other request let it go: held now, it is held by the rewrite that says this.
		if l, err := pathlock.Open(path); err == nil {
			if free, _ := l.Try(syscall.LOCK_EX); !free {
				under = append(under, string(p))
			}
			l.Close()
		}
		return len(p), nil
	})
	users := doorUsers{dir: dir, read: func() (*remote.Door, error) { return nil, nil }, log: report.New(said, false, 0), wait: startWait}
	done := make(chan error, 1)
	go func() { done <- users.rewrite() }()
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("the rewrite ended behind another's, saying nothing: %v", err)
	case <-time.After(startWait):
		t.Fatal("the rewrite never said it waits")
	}
	mu.Lock()
	others = false
	mu.Unlock()
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the rewrite, once the list's lock was free: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(under) > 0 {
		t.Errorf("the door said this on its caller's stderr while it held the live users' list's lock: %q", under)
	}
}

// review3MythosWriter is a writer by its function.
type review3MythosWriter func([]byte) (int, error)

func (w review3MythosWriter) Write(p []byte) (int, error) { return w(p) }
