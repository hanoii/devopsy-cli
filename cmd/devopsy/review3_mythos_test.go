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
	"github.com/hanoii/devopsy-cli/internal/uids"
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

// What the door says goes to its caller's stderr as it comes, and that is the caller's own pipe
// (sudo hands the door its caller's descriptors, the door's rule saying !use_pty): a caller that
// does not read it stops the door at its next line. So a wait for a lock another's request takes
// says nothing while the lock is held, its words held until it is let go (heldSay): the live
// users' list's, which every request's start takes; the uid claims' lock, every tenant's; a
// project's starts' record, whose mutex a vet's bump takes for another project; a project's
// claimed images' record, which the admin's removal takes.
//
// Found in review 3 (a bug of the door's from before this branch), fixed: a wait for the list's
// lock said its end ("done waiting for ...", boundedWait.wait) once it took the lock, on the
// caller's stderr, so a project user whose door had to wait and whose pipe had no room held the
// list's lock, and with it every tenant's request, for as long as it liked.
//
// Not parallel: the uid claims' store says on the default logger.
func TestReview3MythosALockAnothersRequestTakesIsHeldSayingNothing(t *testing.T) {
	old := report.Default()
	defer report.SetDefault(old)
	shop := uids.Owner{Project: "shop", Env: "prod"}
	for name, c := range map[string]struct {
		path func(dir string) string
		take func(dir string, log *report.Logger) error
	}{
		"the live users' list": {func(dir string) string { return door.LiveUsersOf(dir) + ".lock" }, func(dir string, log *report.Logger) error {
			return doorUsers{dir: dir, read: func() (*remote.Door, error) { return nil, nil }, log: log, wait: startWait}.rewrite()
		}},
		"the uid claims' lock": {func(dir string) string { return filepath.Join(dir, uids.DirName, ".lock") }, func(dir string, log *report.Logger) error {
			report.SetDefault(log)
			_, _, err := claimsStore(dir).LookupPair(shop)
			return err
		}},
		"a project's starts' record": {func(dir string) string { return door.GenerationMutexOf(dir, "shop") }, func(dir string, log *report.Logger) error {
			m, err := generations{doorDir: dir, log: log, wait: startWait}.mutex("shop")
			if err == nil {
				err = m.Close()
			}
			return err
		}},
		"a project's claimed images' record": {func(dir string) string { return filepath.Join(dir, "record.lock") }, func(dir string, log *report.Logger) error {
			l, err := recordLock(log, "shop", filepath.Join(dir, "record"), newSharedBound(startWait))
			if err == nil {
				err = l.Close()
			}
			return err
		}},
	} {
		dir := t.TempDir()
		path := c.path(dir)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		// Another request's, under way.
		other, err := pathlock.Take(path, "the lock", syscall.LOCK_EX, nil)
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		others, waiting := true, make(chan struct{})
		var under, after []string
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
			// The other request let it go: held now, it is held by the take that says this.
			if l, err := pathlock.Open(path); err == nil {
				if free, _ := l.Try(syscall.LOCK_EX); !free {
					under = append(under, string(p))
				} else {
					after = append(after, string(p))
				}
				l.Close()
			}
			return len(p), nil
		})
		done := make(chan error, 1)
		go func() { done <- c.take(dir, report.New(said, false, 0)) }()
		select {
		case <-waiting:
		case err := <-done:
			t.Fatalf("%s: the take ended behind another's, saying nothing: %v", name, err)
		case <-time.After(startWait):
			t.Fatalf("%s: the take never said it waits", name)
		}
		mu.Lock()
		others = false
		mu.Unlock()
		if err := other.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("%s, once the lock was free: %v", name, err)
		}
		mu.Lock()
		if len(under) > 0 || len(after) == 0 {
			t.Errorf("%s: said while held %q, after %q", name, under, after)
		}
		mu.Unlock()
	}
}

// review3MythosWriter is a writer by its function.
type review3MythosWriter func([]byte) (int, error)

func (w review3MythosWriter) Write(p []byte) (int, error) { return w(p) }
