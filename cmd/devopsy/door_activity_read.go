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

// doorReadLockSuffix names a project's read lock beside its turns' directory, by its id: a file
// the flush leaves, removed with the id (doorUsers.drop).
const doorReadLockSuffix = ".read"

// isActivityRead says whether args, the door's request, is a read of the activity log.
func isActivityRead(args []string) bool { return len(args) == 2 && args[0] == doorActivityReadRequest }

// serveActivityRead readies the door's side of a read: its end at stop whatever it does then (a
// write to a reader that stopped reading included: the read changes nothing, so nothing is left
// half done), and is the deadline of its scan, wait from now (activityReadStop and
// activityReadWait, a test's shorter).
func serveActivityRead(stop, wait time.Duration) time.Time {
	start := time.Now()
	time.AfterFunc(stop, func() { os.Exit(1) })
	return start.Add(wait)
}

// doorReadLockOf is the read lock of the project whose turns' directory is turns
// (doorTurnsDir), beside it.
func doorReadLockOf(turns string) string { return turns + doorReadLockSuffix }

// activityRead answers a project user's read of the activity log since age: its project's lines
// (activity.ShownTo, by its id, never by its name), the newest within activityReadMax and the
// scan's deadline (activity.Scan), then its counts not yet written (activity.DoorPendingOf, of
// the hours within age, read with no lock), each a JSON line on stdout; what was left out said
// in one line of the door's own, outside the answer. One read a user at a time, under a lock of
// its own tried once (doorReadLockOf), a second one meanwhile refused for now: a read costs the
// deploy user a process and a scan. No line with no id, said; no log, said.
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
	if err != nil {
		return s.refused(err)
	}
	defer lock.Close()
	since := time.Now().Add(-d)
	dir := filepath.Dir(s.writer.turns.dir)
	who := activity.DoorOwner{Who: activity.DoorWho{As: s.policy.User, Project: id}, Level: door.ProjectLevel(s.policy.Project)}
	owners := func(name string) (activity.DoorOwner, bool) { return who, name == id }
	// The counts first, for their room within the answer: those the scan finds written then
	// left out.
	pending, short := shownPending(activity.DoorPendingOf(dir, id, owners, nil, since), id, activityReadMax)
	room := activityReadMax
	for _, p := range pending {
		room -= len(p) + 1
	}
	var counted []activity.Entry
	read, err := activity.Scan(g.Path, since, room, deadline, func(e activity.Entry) (string, bool) {
		if !e.Parsed || e.Open != "" || e.Pending != "" {
			return "", false
		}
		b, ok := activity.ShownTo(e.Line, id)
		if ok && e.Line.Count > 0 {
			counted = append(counted, e)
		}
		return string(b), ok
	})
	if errors.Is(err, fs.ErrNotExist) {
		return noActivityLog(l)
	}
	if err != nil {
		l.Fail(fmt.Errorf("the activity log did not read: %w", err))
		return doorRefusal(false)
	}
	pending, cut := shownPending(activity.DoorPendingOf(dir, id, owners, counted, since), id, activityReadMax-room)
	w := bufio.NewWriter(os.Stdout)
	for _, line := range append(read.Lines, pending...) {
		w.WriteString(line + "\n")
	}
	if err := w.Flush(); err != nil {
		return 1
	}
	if read.Short || short || cut {
		l.Info("older lines of the activity log left out", fmt.Sprintf("a read shows the newest %d MiB at most, and stops after %s", activityReadMax>>20, boundWords(activityReadWait)))
	}
	return 0
}

// shownPending are ps as the read of the project whose id is id shows them
// (activity.ShownPending), within max bytes (each with its newline), and whether some were left
// out past it.
func shownPending(ps []activity.Pending, id string, max int) (lines []string, short bool) {
	size := 0
	for _, p := range ps {
		line, ok := activity.ShownPending(p, id)
		if !ok {
			continue
		}
		if size+len(line)+1 > max {
			return lines, true
		}
		lines, size = append(lines, line), size+len(line)+1
	}
	return lines, false
}

// takeReadLock takes a project's read lock at file, tried once, never waited for: one held is
// another read of project's under way, a refusal for now.
func takeReadLock(file, project string) (*pathlock.Lock, error) {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, err
	}
	return pathlock.Take(file, "", syscall.LOCK_EX, func(_ string, try func() (bool, error)) error {
		if ok, err := try(); err != nil || !ok {
			if err != nil {
				return err
			}
			return forNow{errors.New(waitLine("another --activity for " + project + " is still running"))}
		}
		return nil
	})
}

// noActivityLog says a read finds no log on this server, and is the read's exit: said by the
// door, which the client then says nothing more of.
func noActivityLog(l *report.Logger) int {
	l.Say(report.ErrorLevel, "this server has no activity log", nil, report.Fix("ask the server's admin to run --server-setup, which makes it"))
	return doorRefusal(false)
}
