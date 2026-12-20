package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// A project user's devopsy asks the door for each of its lines (internals/activity.md,
// "Claims"): the line on the ask's stdin, built anew by the door (activity.Claimed) and written
// as a claim through the request's writer, under the project's turn.

// doorActivityRequest is the door's request for a line (--door activity).
const doorActivityRequest = "activity"

// activityAskBound bounds an ask for a line's side, its read of the line and its waits sharing
// it (judgeBound); activityAskEnd ends the door's side whatever it does then
// (serveActivityAsk), a second before its caller ends sudo (activityAskWait).
const (
	activityAskBound = 3 * time.Second
	activityAskEnd   = 4 * time.Second
)

// maxAsk is what the door reads at most of an ask for a line: a line's own cap
// (activity.MaxLine), as its asker encodes it.
const maxAsk = activity.MaxLine

// isActivityAsk says whether args, the door's request, is an ask for a line.
func isActivityAsk(args []string) bool { return len(args) == 1 && args[0] == doorActivityRequest }

// serveActivityAsk readies the door's side of an ask for a line: the signals that end a door
// (INT, TERM, HUP, PIPE) ignored, so its caller's end (a Ctrl-C, a session's watcher, its own
// bound ending sudo) never cuts the turn that writes its line, and its end at activityAskEnd
// whatever it does then, a turn ended anywhere leaving no line half-written (Log.DoorTurn).
func serveActivityAsk() {
	signal.Ignore(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	time.AfterFunc(activityAskEnd, func() { os.Exit(doorWaitRanOut) })
}

// askSaying makes the door's side of an ask for a line say nothing but its wait for the
// project's turn: the default logger writes nowhere from here (its codes still told, OnCode),
// and the one it replaced is given, the turn's (doorTurns.say), whose words alone its caller
// passes on (doorAsked): a wait is announced, and the rest of an ask its caller drops.
func askSaying() *report.Logger {
	say := report.Default()
	report.SetDefault(say.To(io.Discard))
	return say
}

// readAsk reads the line asked on r within bound: maxAsk bytes at most, one JSON object of a
// line's keys alone (no other key, nothing after it), else a refusal (report.Refused); a read
// that does not end within bound, a wait that ran out.
func readAsk(r io.Reader, bound *sharedBound) (activity.Line, error) {
	type read struct {
		b   []byte
		err error
	}
	done := make(chan read, 1)
	go func() {
		b, err := io.ReadAll(io.LimitReader(r, maxAsk+1))
		done <- read{b, err}
	}()
	var got read
	within := bound.within(0)
	select {
	case got = <-done:
	case <-time.After(within):
		return activity.Line{}, waitEnded("the line asked for did not come within " + boundWords(within))
	}
	switch {
	case got.err != nil:
		return activity.Line{}, fmt.Errorf("the line asked for did not read: %w", got.err)
	case len(got.b) > maxAsk:
		return activity.Line{}, report.Refused(errors.New("the line asked for is longer than " + strconv.Itoa(maxAsk) + " bytes"))
	}
	d := json.NewDecoder(bytes.NewReader(got.b))
	d.DisallowUnknownFields()
	var l activity.Line
	if err := d.Decode(&l); err != nil {
		return activity.Line{}, report.Refused(fmt.Errorf("the line asked for does not parse: %w", err))
	}
	if _, err := d.Token(); err != io.EOF {
		return activity.Line{}, report.Refused(errors.New("the line asked for has more after it"))
	}
	return l, nil
}

// activity answers an ask for a line: the line built anew for the caller's project
// (activity.Claimed), its pid checked (callerPid), written as a claim (doorLines.claim). 0 where
// it was written, counted or capped; a refusal's exit, said and recorded on the project's level
// as any (doorRecord), for a line that does not read or would be another's; doorNoLog with
// nothing said where the server writes no log; the turn's exit by its error's kind otherwise.
func (s *doorSide) activity() int {
	if s.askErr != nil {
		return s.refused(fmt.Errorf("refused: %w", s.askErr))
	}
	l, err := activity.Claimed(s.ask, s.policy.Project)
	if err != nil {
		return s.refused(report.Refused(fmt.Errorf("refused: %w", err)))
	}
	if s.writer == nil {
		return doorNoLog
	}
	l.Pid = callerPid(l.Pid, s.policy.UID)
	if err := s.writer.claim(l); err != nil {
		return s.exitOf(err)
	}
	return 0
}

// callerPid is pid, a claim's, where it is uid's process (/proc/<pid> its), or no process is
// there by it (one already ended, as a cut operation's), else 0: a project user's line never
// names another user's process.
func callerPid(pid int, uid string) int {
	if pid <= 0 {
		return 0
	}
	var st syscall.Stat_t
	if err := syscall.Stat("/proc/"+strconv.Itoa(pid), &st); err != nil {
		return pid
	}
	if strconv.FormatUint(uint64(st.Uid), 10) != uid {
		return 0
	}
	return pid
}
