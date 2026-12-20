package main

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// A project user reads the activity log through the door (internals/activity.md, Reading): its
// own project's lines alone, by its id, each built anew from the fields it is shown
// (activity.ShownTo), the newest within a budget and a deadline, one read a user at a time.

// doorActivityReadRequest is the door's request for a project user's read of the activity log
// (--door activity-read <age>).
const doorActivityReadRequest = "activity-read"

// The read's bounds: its answer, the pending counts within it (activityReadMax); how long it
// scans the log (activityReadWait) and when its timer ends the door wherever it is
// (activityReadStop), both from its start; and the client's cap on the answer and its wait
// (activityReadCap, activityReadAsk), past the door's, so that the door's budget cuts and never
// the client's cap.
const (
	activityReadMax  = 1 << 20
	activityReadWait = 30 * time.Second
	activityReadStop = 35 * time.Second
	activityReadCap  = 2 << 20
	activityReadAsk  = 40 * time.Second
)

// isActivityRead says whether args, the door's request, is a read of the activity log.
func isActivityRead(args []string) bool { return len(args) == 2 && args[0] == doorActivityReadRequest }

// serveActivityRead readies the door's side of a read: its end at stop whatever it does then (a
// write to a reader that stopped reading included: the read changes nothing, so nothing is left
// half done, endDoorAt), and is the deadline of its scan, wait from now (activityReadStop and
// activityReadWait, a test's shorter).
func serveActivityRead(stop, wait time.Duration) time.Time {
	start := time.Now()
	endDoorAt(stop, doorWaitRanOut)
	return start.Add(wait)
}

// doorReadLockOf is the read lock of the project whose turns' directory is turns
// (doorTurnsDir), beside it (activity.DoorReadSuffix).
func doorReadLockOf(turns string) string { return turns + activity.DoorReadSuffix }

// activityRead answers a project user's read of the activity log since age, on stdout: its
// project's id on a line of its own, then its lines (activity.ShownTo, by its id, never by its
// name), the newest within activityReadMax and the scan's deadline (activity.Scan), then its
// counts not yet written (activity.DoorPendingOf, of the hours within age, read once with no
// lock, before the scan, less those whose lines the scan read), each a JSON line; what was left
// out said by its cause, outside the answer (readCutSaid). One read a user at a time, under a
// lock of its own tried once (doorReadLockOf), a second one meanwhile refused for now: a read
// costs the deploy user a process and a scan. No line with no id, said; no log, refused.
func (s *doorSide) activityRead(age string, deadline time.Time) int {
	l := s.logger()
	d, err := remote.ParseAge(age)
	if err != nil {
		return s.refused(report.Refused(fmt.Errorf("refused: the age to read back to: %w", err)))
	}
	// The request's writer is where the log and the project's turns are, none with no log.
	if s.writer == nil || s.writer.turns.dir == "" {
		return noActivityLog(l)
	}
	g, id := s.writer.log, s.writer.project
	if id == "" {
		l.Say(report.InfoLevel, "no line of the activity log shown: "+s.policy.User+" has no project id yet", []string{"the door finds a project's lines by its id"},
			report.Hint("to give "+s.policy.User+" a project id, ask the server's admin to run --project-users add for "+s.policy.Project+" again"))
		return 0
	}
	lock, err := takeReadLock(doorReadLockOf(s.writer.turns.dir), s.policy.Project)
	if errors.As(err, new(forNow)) {
		return s.refused(err)
	}
	if err != nil {
		// What the door keeps for its users did not take the lock: the admin's, its path never said.
		return s.startFailed(err)
	}
	defer lock.Close()
	since := time.Now().Add(-d)
	dir := filepath.Dir(s.writer.turns.dir)
	who := activity.DoorOwner{Who: activity.DoorWho{As: s.policy.User, Project: id}, Level: door.ProjectLevel(s.policy.Project)}
	owners := func(name string) (activity.DoorOwner, bool) { return who, name == id }
	// The counts, read once, first, for their room within the answer: a flush during the scan
	// writes a count's line the scan may have passed, and takes it off the state.
	pending, lines, cut := shownPending(activity.DoorPendingOf(dir, id, owners, nil, since), id, activityReadMax)
	room := activityReadMax
	for _, line := range lines {
		room -= len(line) + 1
	}
	var paid []activity.Entry
	read, err := activity.Scan(g.Path, since, room, deadline, func(e activity.Entry) (string, bool) {
		if !e.Parsed || e.Open != "" || e.Pending != "" {
			return "", false
		}
		b, ok := activity.ShownTo(e.Line, id)
		if ok && activity.Pays(pending, e.Line) {
			paid = append(paid, e)
		}
		return string(b), ok
	})
	if errors.Is(err, fs.ErrNotExist) {
		return noActivityLog(l)
	}
	if err != nil {
		// The live log that does not open (its owner or mode changed): the admin's, as every
		// file of the log that does not read, the error in the refusals' log alone.
		doorRefuse(refusalLine{kind: couldNotTell, code: report.ActivityUnread.ID}, "refused: the activity log did not read: "+err.Error(), func() {
			l.SayForAdmin(report.ErrorLevel, report.ActivityUnread)
		})
		return doorRefusal(false)
	}
	if cut {
		read.Cut = activity.CutBudget
	}
	// Those a line the scan read pays were written meanwhile: shown once, as that line.
	if len(paid) > 0 {
		pending = activity.Unpaid(pending, paid)
		_, lines, _ = shownPending(pending, id, activityReadMax)
	}
	w := bufio.NewWriter(os.Stdout)
	w.WriteString(id + "\n")
	for _, line := range append(read.Lines, lines...) {
		w.WriteString(line + "\n")
	}
	if err := w.Flush(); err != nil {
		return 1
	}
	readCutSaid(l, read)
	return 0
}

// readCutSaid says why a read left lines out, if it did, by its cause: its budget or its
// deadline, the read's own limits; a file that did not read, the admin's to fix
// (report.ActivityUnread), said for the admin. A cut in the live log (Scanned.Live) left every
// line out, and says so.
func readCutSaid(l *report.Logger, read activity.Scanned) {
	which := "older"
	if read.Live {
		which = "all"
	}
	switch read.Cut {
	case activity.CutBudget:
		l.Info("older lines of the activity log within --since left out", fmt.Sprintf("the door shows the newest %d MiB at most", activityReadMax>>20))
	case activity.CutDeadline:
		l.Info(which+" lines of the activity log within --since left out", "the door stops reading after "+boundWords(activityReadWait))
	case activity.CutUnread:
		l.SayForAdmin(report.WarnLevel, report.ActivityUnread, which+" lines within --since left out")
	}
}

// shownPending are ps as the read of the project whose id is id shows them (activity.ShownPending),
// within max bytes (each with its newline): those it shows, their lines, and whether some were
// left out past max.
func shownPending(ps []activity.Pending, id string, max int) (shown []activity.Pending, lines []string, cut bool) {
	size := 0
	for _, p := range ps {
		line, ok := activity.ShownPending(p, id)
		if !ok {
			continue
		}
		if size+len(line)+1 > max {
			return shown, lines, true
		}
		shown, lines, size = append(shown, p), append(lines, line), size+len(line)+1
	}
	return shown, lines, false
}

// takeReadLock takes a project's read lock at file, tried once, never waited for: one held is
// another read of project's under way, a refusal for now (forNow).
func takeReadLock(file, project string) (*pathlock.Lock, error) {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, err
	}
	return pathlock.TakeOnce(file, syscall.LOCK_EX, forNow{errors.New(waitLine("another --activity for " + project + " is still running"))})
}

// noActivityLog refuses a read that finds no log on this server, recorded and said by the
// door, which the client then says nothing more of, and is the read's exit.
func noActivityLog(l *report.Logger) int {
	doorRefuse(refusalLine{kind: couldNotTell}, "refused: this server has no activity log", func() {
		l.Say(report.ErrorLevel, "this server has no activity log", nil, report.Fix("ask the server's admin to run --server-setup, which makes it"))
	})
	return doorRefusal(false)
}
