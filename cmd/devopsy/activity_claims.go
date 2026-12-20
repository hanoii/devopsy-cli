package main

import (
	"context"
	"maps"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// The operations a project user's devopsy has open, as the admin's --activity lists them beside
// the deploy user's (openRecords): read as that user (--door-read records), each record's
// start taken as a claim's (activity.Claimed), since that user writes what the read answers.

// doorRecordsWait bounds each read of a project user's open operations, all made at once:
// --activity waits on no project user's files longer.
const doorRecordsWait = 5 * time.Second

// maxUserRecords is how many open operations a project user's read lists at most, and
// maxRecordsRead what the deploy user reads of its answer.
const (
	maxUserRecords = 20
	maxRecordsRead = maxUserRecords * activity.MaxLine
)

// ownOpenRecords are the operations open under tree, this user's project in the release root,
// and in its destroys' records, each as the reader prints it (activity.OpenLine), maxUserRecords
// at most: --door-read records, run as the project user.
func ownOpenRecords(tree string) []string {
	bases, _ := envBases(filepath.Dir(tree), tree)
	return recordsOf(bases, maxUserRecords)
}

// openClaims are whose (whoseOf) the claimed starts es shows with no end are: the project users,
// each with its tenant's id, whose open operations --activity reads (claimedRecords).
func openClaims(es []activity.Entry) map[whose]bool {
	started := map[opKey]activity.Line{}
	for _, e := range es {
		if !e.Parsed || !e.Line.Claim || e.Line.As == "" {
			continue
		}
		switch e.Line.Phase {
		case activity.PhaseStart:
			started[keyOf(e.Line)] = e.Line
		case activity.PhaseEnd:
			delete(started, keyOf(e.Line))
		}
	}
	open := map[whose]bool{}
	for _, l := range started {
		open[whoseOf(l)] = true
	}
	return open
}

// claimedRecords are the operations open of the live project users whose claimed starts es shows
// with no end (openClaims), each read as that user (doorRecordsRead), all at once within one
// bound (doorRecordsWait); none for a user whose read fails or does not answer in time.
func claimedRecords(es []activity.Entry) []activity.Entry {
	open := openClaims(es)
	if len(open) == 0 {
		return nil
	}
	return readClaimedRecords(open, liveRecordsOwners(), doorRecordsRead, doorRecordsWait, report.Default())
}

// recordsOwner is a live project user whose open operations --activity may read: its login, its
// tree, its project's name, its tenant's id as the live users' list names it (doorOwners), never
// as a claim does, and its uid.
type recordsOwner struct{ who, tree, project, id, uid string }

// recordsRead reads the open operations of the project user who, under tree, within a bound.
type recordsRead func(who, tree string, within time.Duration) ([]byte, error)

// liveRecordsOwners are the live project users with a tenant's id, by their trees' order; none
// where the server has no door.
func liveRecordsOwners() []recordsOwner {
	d, err := remote.ServerDoor()
	settings, serr := remote.ReleaseSettings()
	if err != nil || serr != nil || d == nil {
		return nil
	}
	live, err := doorOwners(d, remote.DoorDir())
	if err != nil {
		return nil
	}
	ids := map[string]string{}
	for _, o := range live {
		if o.Who.Project != "" {
			ids[o.Who.As] = o.Who.Project
		}
	}
	trees := doorTrees(settings.Root)
	var owners []recordsOwner
	for _, tree := range slices.Sorted(maps.Keys(trees)) {
		who := trees[tree]
		id, ok := ids[who]
		if !ok {
			continue
		}
		if u, err := user.Lookup(who); err == nil {
			owners = append(owners, recordsOwner{who: who, tree: tree, project: d.Users[who].Project, id: id, uid: u.Uid})
		}
	}
	return owners
}

// doorRecordsRead is a project user's read of its open operations (--door-read records), as that
// user, within.
func doorRecordsRead(who, tree string, within time.Duration) ([]byte, error) {
	return doorAnswer(doorRead(who, "records", tree), maxRecordsRead, runAlone(within))
}

// recordsGrace is how long --activity waits for the reads of open operations past the longest a
// read takes (doorAskedBound: its within, its end's grace for a process that ignores its
// SIGTERM, and the wait for its output): the moment a real read spends besides (its sudo, its
// start), so that one stalled user's read ends within the wait, its records lost alone.
const recordsGrace = time.Second

// recordsBound is how long --activity waits for the reads of open operations, each within.
func recordsBound(within time.Duration) time.Duration { return doorAskedBound(within) + recordsGrace }

// recordsQuiet is how long that wait goes on saying nothing: most reads answer at once.
const recordsQuiet = time.Second

// readClaimedRecords reads, through read, the open operations of each of owners whose claimed
// starts are open (open, by its login and the live tenant's id): all at once, each within, so
// one user's stalled read costs the others nothing, and the wait for them all announced and
// bounded (boundedWait, recordsBound), what came in by then taken (userRecords).
func readClaimedRecords(open map[whose]bool, owners []recordsOwner, read recordsRead, within time.Duration, log *report.Logger) []activity.Entry {
	var mu sync.Mutex
	got := make([][]activity.Entry, len(owners))
	var wg sync.WaitGroup
	for i, o := range owners {
		if !open[whose{as: o.who, project: o.id, claim: true}] {
			continue
		}
		wg.Go(func() {
			out, err := read(o.who, o.tree, within)
			if err != nil {
				return
			}
			es := userRecords(out, o.who, o.project, o.id, o.uid)
			mu.Lock()
			got[i] = es
			mu.Unlock()
		})
	}
	all := make(chan struct{})
	go func() {
		wg.Wait()
		close(all)
	}()
	ended := func() (bool, error) {
		select {
		case <-all:
			return true, nil
		default:
			return false, nil
		}
	}
	w := boundedWait{what: "the reads of the project users' open operations", bound: recordsBound(within), quiet: recordsQuiet, done: all}
	if err := w.wait(context.Background(), log, ended); err != nil {
		log.SayErr(report.WarnLevel, err)
	}
	mu.Lock()
	defer mu.Unlock()
	return slices.Concat(got...)
}

// userRecords are the open operations a project user's read answered (out), who the user, of
// project (its name) and id, uid its uid: each start built as the door builds a claim
// (activity.Claimed, then activity.DoorClaim; its pid the user's process or none, callerPid),
// its time and its boot the record's own where they are of their form, else none: the boot its
// operation started at, never the reader's; maxUserRecords at most, what is no open record's
// start dropped. Its reader is the deploy user, the door's login, which its user names.
func userRecords(out []byte, who, project, id, uid string) []activity.Entry {
	door := currentLogin().name
	var es []activity.Entry
	for _, raw := range strings.Split(string(out), "\n") {
		if len(es) == maxUserRecords {
			break
		}
		if e, ok := claimedRecord(activity.Parse(raw), who, project, id, uid, door); ok {
			es = append(es, e)
		}
	}
	return es
}

// claimedRecord is e, an open record as a project user's read prints it (activity.OpenLine),
// built as the door builds a claim of who, of project and id, uid its uid (userRecords), its
// user door, the door's login (the deploy user), as the door writes its lines whoever reads;
// false for what is no open operation's start, or no claim the door would take.
func claimedRecord(e activity.Entry, who, project, id, uid, door string) (activity.Entry, bool) {
	// A start alone is an operation open: an end, a note or a line of what ran is none.
	if e.Open == "" || e.Line.Phase != activity.PhaseStart {
		return activity.Entry{}, false
	}
	l, err := activity.Claimed(e.Line, project)
	if err != nil {
		return activity.Entry{}, false
	}
	if activity.Fits("t", e.Line.T) {
		l.T = e.Line.T
	}
	boot := ""
	if activity.Fits("boot", e.Line.Boot) {
		boot = e.Line.Boot
	}
	l = activity.DoorClaim(l, activity.DoorWho{As: who, Project: id}, door, boot)
	l.Pid = callerPid(l.Pid, uid)
	return activity.Parse(activity.OpenLine(e.Open, l)), true
}
