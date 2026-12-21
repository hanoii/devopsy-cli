package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// doorLines is the door's writer of the activity log's lines for one request
// (internals/activity.md): what the door let through (fact) and what it refused, gave up or
// said (note), each line the door's own, its fields filled by fill, never a caller's word,
// written to its project's file (activity.Project), never the server's log. begin makes it once
// it read the user's id; nil where the server writes no log.
type doorLines struct {
	// file is the project's file, its cap and its rotation.
	file activity.Project
	// user is the deploy user's login; as the project user's, and project its id, "" while
	// it has none.
	user, as, project string
	// level is the project's level (door.ProjectLevel), what a line names where its request is
	// no one environment's.
	level string
	// op is the invocation's id the client handed (remote.SessionFrom), "" for none.
	op string
	// asked is the request's word (doorAskedWord), and env the environment a site read for the
	// request (setEnv), "" while none did.
	asked, env string
	pid        int
	boot       string
	// bound is the request's (nil for none), within which the lock's wait is bounded, and say
	// what the wait is said on (the default logger for nil).
	bound *sharedBound
	say   *report.Logger
}

// doorLockWait bounds a wait for a project's file's lock: a turn is a millisecond's work.
const doorLockWait = 10 * time.Second

// doorLockQuiet is how long a wait for a project's file's lock goes on before the door says it
// waits: most end within milliseconds.
const doorLockQuiet = 2 * time.Second

// doorProject is the file of the project user as's lines, by its project's id id (its login
// while it has none), as the door writes it: lines at most an hour, rotated past settings'
// activity: max_size, the server's settings runDoor read.
func doorProject(settings remote.Releases, as, id string, lines int) activity.Project {
	return activity.Project{Path: activity.ProjectFile(deployUserHost().path(activity.ProjectsDir), cmp.Or(id, as)), Lines: lines,
		MaxSize: settings.Activity.MaxSize, Unwritten: activityUnwrittenOf(cmp.Or(id, as))}
}

// sweepProjects removes the projects' files not written for the server's activity: max_age
// (activity.SweepProjects), each under its lock tried once, and their counts of lines not taken
// (activityUnwrittenOf) not counted to for as long: a project that asked nothing since, its user
// dropped included, has nothing left to warn of.
func sweepProjects() {
	settings, err := remote.ReleaseSettings()
	if err != nil {
		return
	}
	maxAge := time.Duration(settings.Activity.MaxDays) * 24 * time.Hour
	for _, p := range projectsUnwritten() {
		if fi, err := os.Stat(p.File); maxAge > 0 && err == nil && time.Since(fi.ModTime()) > maxAge {
			_ = os.Remove(p.File)
		}
	}
	activity.SweepProjects(deployUserHost().path(activity.ProjectsDir), maxAge, time.Now(),
		func(path string) (func(), bool) {
			l, err := pathlock.Open(path)
			if err != nil {
				return nil, false
			}
			if ok, err := l.Try(syscall.LOCK_EX); err != nil || !ok {
				l.Close()
				return nil, false
			}
			return func() { l.Close() }, true
		})
}

// turnRanOut is a wait for a project's file's lock that ran out: what starts something is
// refused by it and what stops goes on (factFirst), and its refusal writes no line, which would
// wait for the same lock (doorRecord).
type turnRanOut struct{ ended waitEnded }

func (t turnRanOut) Error() string { return t.ended.Error() }
func (t turnRanOut) Unwrap() error { return t.ended }

// doorWriter is the request's writer (begin's), which the hooks with no request of their own
// write through: a wait given up (noteGaveUp), a code said (doorCodeSaid), a refusal
// (doorRecord). nil before begin read the id, and outside the door.
var doorWriter *doorLines

// newDoorLines is the writer for a request of the project user as, of project (its name) and
// id (its id, "" for none), asked its word and op the invocation's id, to file; nil where the
// server writes no log (g).
func newDoorLines(g activity.Log, file activity.Project, as, project, id, op, asked string, bound *sharedBound) *doorLines {
	if g.Path == "" {
		return nil
	}
	return &doorLines{file: file, user: currentLogin().name, as: as, project: id, level: door.ProjectLevel(project), op: op, asked: asked, pid: os.Getpid(), boot: bootIDOf(deployUserHost()), bound: bound}
}

// askedWord is the request's word, "" for none or no writer.
func (w *doorLines) askedWord() string {
	if w == nil {
		return ""
	}
	return w.asked
}

// setEnv is the environment the request is on, o, read by its site (door.EnvOfDir, envOfName):
// every line after it names it.
func (w *doorLines) setEnv(o uids.Owner) {
	if w != nil {
		w.env = door.EnvPath(o)
	}
}

// envOf is o's environment in the log's form where ok, else the project's level: a site's
// environment, read from what it acts on.
func (w *doorLines) envOf(o uids.Owner, ok bool) string {
	switch {
	case ok:
		return door.EnvPath(o)
	case w == nil:
		return ""
	}
	return w.level
}

// line is a line of kind, its phase the registry's, on the request's environment.
func (w *doorLines) line(kind string) activity.Line {
	k, _ := activity.KindOf(kind)
	l := activity.Line{Kind: kind, Phase: k.Phase}
	if w != nil {
		l.Env = w.envOr("")
	}
	return l
}

// envOr is env where a site read one, else the request's, else the project's level.
func (w *doorLines) envOr(env string) string {
	switch {
	case env != "":
		return env
	case w.env != "":
		return w.env
	}
	return w.level
}

// fill sets what every door line carries, whatever its site set: its op where the site set none
// (a sync's key carries its sync's, checked), the deploy user's login, the project user and its
// id, the door's process and the boot; never a session's claims (by, run, from), which the
// door's environment no longer holds. An env past activity.MaxDoorEnv is the project's level
// (activity.DoorEnv).
func (w *doorLines) fill(l *activity.Line) {
	l.Op = cmp.Or(l.Op, w.op)
	l.User, l.As, l.Project, l.Pid, l.Boot = w.user, w.as, w.project, w.pid, w.boot
	l.By, l.Run, l.From = "", "", ""
	l.Env = activity.DoorEnv(w.envOr(l.Env))
}

// fact writes l, a line for what the door is about to do, before it does it: the site's change
// comes after it, and a door ended between the two changed nothing. Its error is a wait that
// ran out (turnRanOut) or a line the project's file did not take (lineUnwritten), which
// factFirst weighs, and waited whether the line waited for the lock, the site then asking
// stillAsked again before its change.
func (w *doorLines) fact(l activity.Line) (waited bool, err error) {
	if w == nil {
		return false, nil
	}
	w.fill(&l)
	return w.take(l)
}

// note writes l, a line about what was already refused, given up or said.
func (w *doorLines) note(l activity.Line) {
	if w == nil {
		return
	}
	w.fill(&l)
	_, _ = w.take(l)
}

// take writes l to the project's file under its lock, the file itself (activity.Project.Turn),
// its wait announced once it goes on (doorLockQuiet) and bounded (doorLockWait, within the
// request's bound, shared by its tries): the door's output is held while the lock is (lockHold,
// heldOut) and said after it is let go, since a caller that does not read its pipe would hold
// the door there. A file rotated by the turn is taken again whatever is left of the bound, which
// still bounds the wait for the new file's lock: a rotation is the turn's own work, never a wait,
// and leaves an empty file, which a turn rotates again only once it is past max_size. A wait that
// ran out is l's error (turnRanOut), counted in no file of the server's: a project user's own
// lock is no condition of the server's. A lock or a turn that fails otherwise is counted
// unwritten (W0016) and is l's error (lineUnwritten). waited says the lock was not free at
// first.
func (w *doorLines) take(l activity.Line) (waited bool, err error) {
	say := cmp.Or(w.say, report.Default())
	bound := newSharedBound(w.bound.within(doorLockWait))
	tries := 0
	for {
		held := holdOn(say)
		wait := boundedWait{what: "another request's write to this project's activity file", bound: bound.within(doorLockWait), every: 10 * time.Millisecond, quiet: doorLockQuiet}
		lock, err := pathlock.Take(w.file.Path, wait.what, syscall.LOCK_EX, func(_ string, try func() (bool, error)) error {
			return held.wait(context.Background(), wait, say, func() (bool, error) {
				tries++
				return try()
			})
		})
		waited = waited || tries > 1
		if err != nil {
			held.let()
			var ended waitEnded
			if errors.As(err, &ended) {
				return waited, turnRanOut{ended}
			}
			w.file.Unwrote()
			return waited, lineUnwritten(err)
		}
		_, err = w.file.Turn(lock.File(), l)
		lock.Close()
		held.let()
		switch {
		case errors.Is(err, activity.ErrRotated):
			continue
		case err != nil:
			return waited, lineUnwritten(err)
		}
		return waited, nil
	}
}

// unkept is what the door could not keep of a request, for its cause (a disk full, a write that
// failed): what starts something or gives access is refused for it, as a wait that ran out, its
// cause in refused.log alone, and what stops or reads goes on (factFirst), its code said for the
// admin (doorRefusedSaying). words are what the door says of it, its own, never the cause's,
// which may name the deploy user's paths.
type unkept struct {
	words string
	code  report.Code
	cause error
}

func (e unkept) Error() string   { return e.words + ": " + e.cause.Error() }
func (e unkept) Unwrap() []error { return []error{waitEnded(e.words), e.cause} }

// lineUnwritten is a line of the door's the log or the project's state did not take, already
// counted unwritten.
func lineUnwritten(err error) unkept {
	return unkept{"the server could not log this request", report.ActivityUnwritten, err}
}

// runUnrecorded is the request's run the door could not record (recordThisRun), which its user's
// end would not end.
func runUnrecorded(err error) unkept {
	return unkept{"the server could not record this request", report.DoorRecordsUnwritten, err}
}

// doorCodeSaid is the door's loggers' OnCode (runDoor): a code the door says for the admin, an
// admin-code line through the request's writer (doorWriter), a server's condition's too; none
// before begin read the id, and none for W0016, the log's own, said for a line it did not take.
func doorCodeSaid(c report.Code) { doorCodeSaidBy(doorWriter, c) }

// doorCodeSaidBy writes c, a code the door said for the admin, through w, the request's writer.
func doorCodeSaidBy(w *doorLines, c report.Code) {
	if c.ID == report.ActivityUnwritten.ID {
		return
	}
	w.note(activity.Line{Kind: activity.KindAdminCode, Phase: activity.PhaseNote, Code: c.ID})
}

// doorGaveUp writes a wait the door gave up (noteGaveUp) through w, the request's writer: the
// lock by its name, the wait's words, what was asked, on env where the wait's site named one,
// else the request's.
func doorGaveUp(w *doorLines, lock, held, env string) {
	if l, ok := gaveUpLine(env, lock, held, w.askedWord()); ok {
		w.note(l)
	}
}

// factFirst writes l through the request's writer before its site's change (doorLines.fact): a
// wait for its turn that ran out is the request's refusal, and one that waited asks stillAsked
// again, so it stays the last check before the change.
func (s *doorSide) factFirst(l activity.Line, facts ...string) error {
	// What the door could not keep, the request's run or its line, refuses what starts something
	// or gives access, and lets through what stops or removes (activity.DoorGateOf): a full disk
	// must not keep a project from stopping. A run unrecorded refuses before its line is written.
	gate := activity.DoorGateOf(l, facts...)
	if s.unrecorded != nil && gate == activity.DoorStarts {
		return s.unrecorded
	}
	waited, err := s.writer.fact(l)
	if gate == activity.DoorStops {
		// A stop let through after its lock's wait ran out leaves its trace in refused.log, which
		// no project user's lock holds: a project user can hold its own file's lock.
		if errors.As(err, new(turnRanOut)) {
			doorRecord(refusalLine{none: true}, "the stop went on with no line in the project's activity file: "+err.Error())
		}
		if errors.As(err, new(unkept)) || errors.As(err, new(turnRanOut)) {
			err = nil
		}
	}
	if err != nil {
		return err
	}
	if waited {
		if err := s.stillAsked(); err != nil {
			return fmt.Errorf("refused: %w", err)
		}
	}
	return nil
}

// envOfName is the environment whose uid claim holds the compose name name (a down's, a
// request's container or mount), false where no claim of an environment does: no start was ever
// let through under a name with no claim.
func envOfName(claims []uids.Claim, name string) (uids.Owner, bool) {
	for _, c := range claims {
		if c.Owner.Env != "" && c.Owner.ComposeName() == name {
			return c.Owner, true
		}
	}
	return uids.Owner{}, false
}

// envOfPath is the one environment of the claims whose directory real, a path of the project's
// tree, is in (door.EnvOfDir), false for none or more than one (an instance named as another
// environment).
func (s *doorSide) envOfPath(real string) (uids.Owner, bool) {
	var found []uids.Owner
	for _, c := range s.claims {
		if c.Owner.Env == "" || slices.Contains(found, c.Owner) {
			continue
		}
		if o, ok := door.EnvOfDir(s.policy.Project, s.policy.Tree, real, c.Owner.ComposeName()); ok {
			found = append(found, o)
		}
	}
	if len(found) != 1 {
		return uids.Owner{}, false
	}
	return found[0], true
}

// envOfAction is the one environment everything a acts on is of, its compose names by their
// claims (envOfName) and its directories by theirs (envOfPath), false where a acts on two, on
// none, or on something of no one environment's (door.Action.Unplaced): its line then names
// the project's level.
func (s *doorSide) envOfAction(a *door.Action) (uids.Owner, bool) {
	var found []uids.Owner
	add := func(o uids.Owner, ok bool) bool {
		if ok && !slices.Contains(found, o) {
			found = append(found, o)
		}
		return ok
	}
	if a.Unplaced {
		return uids.Owner{}, false
	}
	for _, n := range a.Names {
		if !add(envOfName(s.claims, n)) {
			return uids.Owner{}, false
		}
	}
	for _, d := range a.Dirs {
		if !add(s.envOfPath(d)) {
			return uids.Owner{}, false
		}
	}
	if len(found) != 1 {
		return uids.Owner{}, false
	}
	return found[0], true
}

// composeFact writes a compose word's line (KindCompose) before it runs, argv checked, on the
// request's directory real (its environment set by startChecks), file the checked file: its
// verb, its flags by name, the services it names that the file has, its release and whether its
// stdin is a terminal. A verb that only reads writes none (door.ReadVerbs).
func (s *doorSide) composeFact(file map[string]any, real string, argv []string) error {
	if len(argv) == 0 || slices.Contains(door.ReadVerbs, argv[0]) {
		return nil
	}
	l := s.writer.line(activity.KindCompose)
	services, _ := file["services"].(map[string]any)
	flags, named := door.ComposeWords(argv, func(name string) bool { _, ok := services[name]; return ok })
	l.Verb, l.Flags = argv[0], flags
	switch {
	case argv[0] == "exec" || argv[0] == "run":
		if len(named) > 0 {
			l.Service = named[0]
		}
	default:
		l.SetChanged(named)
	}
	// A release's directory by its id alone: any other name is the caller's, of any length, and
	// would take the place of what the door checked (the service) in a line at its cap.
	if rel, ok := releaseOf(s.policy.Tree, real); ok && remote.ReleaseIDFormat.MatchString(filepath.Base(rel)) {
		l.Release = filepath.Base(rel)
	}
	l.TTY = term.IsTerminal(int(os.Stdin.Fd()))
	var facts []string
	if holdsPreStop(services) {
		facts = append(facts, activity.DoorPreStop)
	}
	return s.factFirst(l, facts...)
}

// holdsPreStop says whether one of services, a checked file's, holds a pre_stop hook: a stop
// under it runs the hook's command in its running containers first.
func holdsPreStop(services map[string]any) bool {
	for _, svc := range services {
		if m, ok := svc.(map[string]any); ok {
			if hooks, ok := m["pre_stop"].([]any); ok && len(hooks) > 0 {
				return true
			}
		}
	}
	return false
}

// syncKeyFact writes a sync's key added (KindSyncKeyAdded) under the keys' lock, past the add's
// checks and before its file is replaced (editSyncKeys): the sync id, the child's environment
// its directory base is, by its words and the claims (envOfPath), and line's key's fingerprint, never its
// options or comment.
func (s *doorSide) syncKeyFact(id, base, line string) error {
	if s.writer == nil {
		return nil
	}
	l := s.writer.line(activity.KindSyncKeyAdded)
	l.Op, l.Result = id, activity.ResultOK
	// By its words, which the door checked are in the tree: the deploy user reads nothing of it.
	l.Env = s.writer.envOf(s.envOfPath(filepath.Clean(base)))
	if k, err := remote.ParseAuthorizedKey(line); err == nil && k != nil {
		l.Key, _ = k.Fingerprint()
	}
	return s.factFirst(l)
}

// flagsOf are a checked compose argv's flags by name (door.ComposeWords).
func flagsOf(argv []string) []string {
	flags, _ := door.ComposeWords(argv, func(string) bool { return false })
	return flags
}
