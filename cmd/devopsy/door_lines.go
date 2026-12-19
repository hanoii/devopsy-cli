package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
// said (note), each line the door's own, its fields filled by fill, never a caller's word.
// begin makes it once it read the user's id; nil where the server writes no log.
type doorLines struct {
	log activity.Log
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
	// turns is the directory of the project's turns (doorTurns), "" for none: each line is then
	// appended as it is (a test's writer).
	turns doorTurns
}

// doorTurns is where a writer's lines take their turn (activity.Log.DoorTurn): the project's
// directory under the door's (doorTurnsDir), whose lines it counts (who) under which caps; the
// lock tried once and never waited for (once, the server's own), else waited for within the
// request's bound, said through say.
type doorTurns struct {
	dir   string
	who   activity.DoorWho
	caps  activity.DoorCaps
	once  bool
	bound *sharedBound
	say   *report.Logger
}

// doorTurnWait bounds a wait for a project's turn: a turn is a millisecond's work.
const doorTurnWait = 10 * time.Second

// doorTurnQuiet is how long a wait for a project's turn goes on before the door says it waits:
// most end within milliseconds.
const doorTurnQuiet = 2 * time.Second

// doorTurnsDir is the directory of the turns of the project user as, by its id (its name while
// it has none, which never reads as an id), under the door's: the deploy user's, which no
// project user reaches; the server's own lines' under .server, a name no user's can be.
func doorTurnsDir(as, id string) string {
	if d := remote.DoorDir(); d != "" {
		return filepath.Join(d, "activity", cmp.Or(id, as, activity.DoorServerTurns))
	}
	return ""
}

// doorFlushSweep bounds the flush a sweep runs: a sweep runs at most operations' starts.
const doorFlushSweep = 2 * time.Second

// flushDoorTurns writes what the projects' states under doorDir, the door's directory, owe the
// log (activity.Log.FlushDoorTurns), until until (none for the zero time), only's directory alone
// where set, each as its owner's (doorOwners): the turns' directory of a user the live users'
// list does not name removed once it owes nothing. Nothing where the server has no door or
// writes no log, or where the list or the config does not read, which would take every
// directory for a user gone.
func flushDoorTurns(doorDir string, until time.Time, only string) {
	if doorDir == "" {
		return
	}
	d, err := remote.ServerDoor()
	if err != nil {
		return
	}
	owners, err := doorOwners(d, doorDir)
	if err != nil {
		return
	}
	flushDoorTurnsOf(doorDir, owners, until, only)
}

// flushDoorTurnsOf is flushDoorTurns with the owners read already (a drop's, read before it
// removes the user, its user named as gone).
func flushDoorTurnsOf(doorDir string, owners map[string]activity.DoorOwner, until time.Time, only string) {
	user := currentLogin().name
	stamp := func(l *activity.Line) { l.User = user }
	doorActivityLog().FlushDoorTurns(filepath.Join(doorDir, "activity"), ownersOf(owners), stamp, only, until)
}

// ownersOf is owners as activity.DoorOwners.
func ownersOf(owners map[string]activity.DoorOwner) activity.DoorOwners {
	return func(name string) (activity.DoorOwner, bool) {
		o, ok := owners[name]
		return o, ok
	}
}

// doorTurnsRead is what the door's turns' directory under doorDir says for W0016, as the deploy
// user reads it: the directory, the project users whose sign is there (activity.DoorSigns), by
// login as activity.DoorOwnerOf names their owner (the live users' list, d, the door's config,
// or the state's last owner), and what keeps the nearest directory there is, the turns' or the
// door's own, from taking a file (activity.DoorTakesFiles); nothing where the server has no door.
func doorTurnsRead(d *remote.Door, doorDir string) (dir string, users []string, refused string) {
	if doorDir == "" {
		return "", nil, ""
	}
	if fi, err := os.Stat(doorDir); err != nil || !fi.IsDir() {
		return "", nil, ""
	}
	dir = filepath.Join(doorDir, "activity")
	probed := dir
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		// Never made: the disk that kept it from being made refuses the door's own directory too.
		probed = doorDir
	}
	owners, _ := doorOwners(d, doorDir)
	for _, name := range activity.DoorSigns(dir) {
		// The server's own lines from the door refuse nothing.
		if name == activity.DoorServerTurns {
			continue
		}
		if o, _, known := activity.DoorOwnerOf(dir, name, ownersOf(owners)); known {
			name = o.Who.As
		}
		users = append(users, name)
	}
	if err := activity.DoorTakesFiles(probed); err != nil {
		refused = err.Error()
	}
	if len(users) == 0 && refused == "" {
		return "", nil, ""
	}
	return probed, users, refused
}

// doorNoRoom are those of the door's turns' directory, turns, and the log's directory, logDir
// (activity.Dir as the host has it), whose disk has no room by room, the log's named as
// activity.Dir; none where turns is "", the door having nothing to say.
func doorNoRoom(turns, logDir string, room func(string) bool) []string {
	if turns == "" {
		return nil
	}
	var full []string
	if !room(turns) {
		full = append(full, turns)
	}
	if !room(logDir) {
		full = append(full, activity.Dir)
	}
	return full
}

// doorOwners are the live project users' turns' directories' owners, by the directory's name
// (doorTurnsDir): a "<user> <project> <id>" line of the live users' list each, by its id, and a
// user of the deploy user's config with no id yet by its login, each under its entry's caps and
// at its project's level: whose a directory is comes from what names it, never from the
// directory. d is the deploy user's config's door, nil for none.
func doorOwners(d *remote.Door, doorDir string) (map[string]activity.DoorOwner, error) {
	capsOf := func(user string) activity.DoorCaps {
		lines := 0
		if d != nil {
			if u, ok := d.Users[user]; ok && u.ActivityLines != nil {
				lines = *u.ActivityLines
			}
		}
		return activity.DoorCapsOf(lines)
	}
	owners := map[string]activity.DoorOwner{}
	if d != nil {
		for user, u := range d.Users {
			owners[user] = activity.DoorOwner{Who: activity.DoorWho{As: user}, Caps: capsOf(user), Level: door.ProjectLevel(u.Project)}
		}
	}
	lines, err := liveLines(door.LiveUsersOf(doorDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, l := range lines {
		user, project, id := l[0], l[1], l[2]
		delete(owners, user)
		owners[id] = activity.DoorOwner{Who: activity.DoorWho{As: user, Project: id}, Caps: capsOf(user), Level: door.ProjectLevel(project)}
	}
	return owners, nil
}

// turnRanOut is a wait for a project's turn that ran out: the request refuses by it (a fact's),
// and its refusal writes no line, which would wait for the same lock (doorRecord).
type turnRanOut struct{ ended waitEnded }

func (t turnRanOut) Error() string { return t.ended.Error() }
func (t turnRanOut) Unwrap() error { return t.ended }

// errTurnHeld is a turn tried once (doorTurns.once) that found its lock held.
var errTurnHeld = errors.New("held")

// doorWriter is the request's writer (begin's), which the hooks with no request of their own
// write through: a wait given up (noteGaveUp), a code said (doorCodeSaid), a refusal
// (doorRecord). nil before begin read the id, and outside the door.
var doorWriter *doorLines

// doorOp is the invocation's id the door's client handed (doorEnvironment), which runDoor keeps
// for the server's lines (doorCodeSaid), "" for none.
var doorOp string

// doorActivityLog is the log the door writes, its lines capped at activity.MaxDoorLine; none
// where the server writes no log.
func doorActivityLog() activity.Log {
	g := serverActivityLog()
	if g.Path == "" {
		return activity.Log{}
	}
	g.Max = activity.MaxDoorLine
	return g
}

// newDoorLines is the writer for a request of the project user as, of project (its name) and
// id (its id, "" for none), asked its word and op the invocation's id; nil with no log.
func newDoorLines(g activity.Log, as, project, id, op, asked string, turns doorTurns) *doorLines {
	if g.Path == "" {
		return nil
	}
	turns.who = activity.DoorWho{As: as, Project: id}
	return &doorLines{log: g, user: currentLogin().name, as: as, project: id, level: door.ProjectLevel(project), op: op, asked: asked, pid: os.Getpid(), boot: bootIDOf(deployUserHost()), turns: turns}
}

// serverDoorLines is the writer of the server's own lines from the door (doorCodeSaid): no
// user, its turn tried once, never waited for, every tenant's door taking it.
func serverDoorLines() *doorLines {
	g := doorActivityLog()
	if g.Path == "" {
		return nil
	}
	return &doorLines{log: g, user: currentLogin().name, op: doorOp, pid: os.Getpid(), boot: bootIDOf(deployUserHost()),
		turns: doorTurns{dir: doorTurnsDir("", ""), who: activity.DoorWho{Server: true}, once: true}}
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
// (a sync's key carries its sync's, checked), the deploy user's
// login, the project user and its id, the door's process and the boot; never a session's claims
// (by, run, from), which the door's environment no longer holds. An env past
// activity.MaxDoorEnv is the project's level (activity.DoorEnv).
func (w *doorLines) fill(l *activity.Line) {
	l.Op = cmp.Or(l.Op, w.op)
	l.User, l.As, l.Project, l.Pid, l.Boot = w.user, w.as, w.project, w.pid, w.boot
	l.By, l.Run, l.From, l.Claim = "", "", "", false
	l.Env = activity.DoorEnv(w.envOr(l.Env))
}

// fact writes l, a line for what the door is about to do, before it does it: the site's change
// comes after it, and a door ended between the two changed nothing. Its error is a wait that
// ran out (turnRanOut) or a line the log or the project's state did not take (lineUnwritten),
// which factFirst weighs, and waited whether the line waited for its turn, the site then asking
// stillAsked again before its change.
func (w *doorLines) fact(l activity.Line) (waited bool, err error) {
	if w == nil {
		return false, nil
	}
	w.fill(&l)
	return w.take(&l)
}

// claim writes l, a line a project user's devopsy asked, built anew (activity.Claimed, its pid
// checked): filled as every door line is, but for what it claims, kept (its op, by, run, from
// and pid), and marked a claim, which takes its turn under the claims' caps. Its error is the
// turn's (take).
func (w *doorLines) claim(l activity.Line) error {
	if w == nil {
		return nil
	}
	by, run, from, pid := l.By, l.Run, l.From, l.Pid
	w.fill(&l)
	l.By, l.Run, l.From, l.Pid, l.Claim = by, run, from, pid, true
	_, err := w.take(&l)
	return err
}

// note writes l, a line about what was already refused, given up or said.
func (w *doorLines) note(l activity.Line) {
	if w == nil {
		return
	}
	w.fill(&l)
	_, _ = w.take(&l)
}

// take has l's turn (activity.Log.DoorTurn) under the project's lock, its wait announced once it
// goes on (doorTurnQuiet) and bounded (doorTurnWait, within the request's bound, its own bound
// shared by its tries): what the wait says once the lock is taken is held (turnSay) and said
// after it is let go, since a caller that does not read its pipe would hold the door there. A
// wait that ran out leaves the project's mark (activity.DoorGaveUp), which its next turn writes
// as a lock-gave-up, and is l's error (turnRanOut); counted in no file of the server's, where a
// project user that holds its own lock would raise W0016 at will. A directory the flush removed
// while the wait went on is made again and the lock taken again, within the same bound. A lock,
// a directory or a turn that fails otherwise counts l unwritten with the project's sign
// (activity.Log.DoorUnwrote) and is l's error (lineUnwritten); a turn the server's lines find
// held leaves its line out. waited says the lock was not free at first.
func (w *doorLines) take(l *activity.Line) (waited bool, err error) {
	t := w.turns
	if t.dir == "" {
		w.log.Append(*l)
		return false, nil
	}
	state := filepath.Join(t.dir, "state")
	say := cmp.Or(t.say, report.Default())
	held := newTurnSay(say.Writer())
	tries := 0
	turn := newSharedBound(t.bound.within(doorTurnWait))
	var lock *pathlock.Lock
	for {
		if err = os.MkdirAll(t.dir, 0o700); err != nil {
			w.log.DoorUnwrote(state, 1)
			return false, lineUnwritten{err}
		}
		wait := boundedWait{what: "another request's write to the server's activity log", bound: turn.within(doorTurnWait), every: 10 * time.Millisecond, quiet: doorTurnQuiet}
		lock, err = pathlock.Take(filepath.Join(t.dir, "lock"), wait.what, syscall.LOCK_EX, func(_ string, try func() (bool, error)) error {
			counted := func() (bool, error) {
				tries++
				ok, err := try()
				if ok {
					held.hold()
				}
				return ok, err
			}
			if t.once {
				if ok, err := counted(); err != nil || ok {
					return err
				}
				return errTurnHeld
			}
			return wait.wait(context.Background(), say.To(held), counted)
		})
		// Its directory removed under it by the flush: made again, while the bound lasts.
		if !errors.Is(err, fs.ErrNotExist) || time.Now().After(turn.deadline) {
			break
		}
	}
	waited = tries > 1
	if err != nil {
		held.release()
		var ended waitEnded
		switch {
		case errors.Is(err, errTurnHeld):
			return waited, nil
		case errors.As(err, &ended):
			if f, err := os.OpenFile(filepath.Join(t.dir, activity.DoorGaveUp), os.O_CREATE|os.O_WRONLY|syscall.O_CLOEXEC, 0o600); err == nil {
				f.Close()
			}
			return waited, turnRanOut{ended}
		}
		w.log.DoorUnwrote(state, 1)
		return waited, lineUnwritten{err}
	}
	gaveUp := activity.DoorGaveUpLine(t.who)
	gaveUp.Env = w.level
	w.fill(&gaveUp)
	if _, err := w.log.DoorTurn(state, t.who, t.caps, l, gaveUp, activity.DoorFlushMax, func() {
		lock.Close()
		held.release()
	}); err != nil {
		return waited, lineUnwritten{err}
	}
	return waited, nil
}

// turnSay is what a wait for a project's turn says through: passed on to its writer as it comes
// until the lock is taken (hold), then held in a report.Held, devopsy's lines kept as its own,
// and passed on with their proof once the lock is let go (release).
type turnSay struct {
	mu   sync.Mutex
	to   report.Prover
	held *report.Held
}

// newTurnSay is a turnSay passing on to w, proving through w where it proves (report.Prover).
func newTurnSay(w io.Writer) *turnSay {
	p, ok := w.(report.Prover)
	if !ok {
		p = report.Proving(w, "")
	}
	return &turnSay{to: p}
}

func (h *turnSay) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held != nil {
		return h.held.Write(p)
	}
	return h.to.Write(p)
}

func (h *turnSay) Own(text string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held == nil {
		return h.to.Own(text)
	}
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		h.held.Proven(line)
	}
	return true
}

func (h *turnSay) hold() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held == nil {
		h.held = &report.Held{}
	}
}

func (h *turnSay) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held != nil {
		h.held.PassOn(h.to)
		h.held = nil
	}
}

// lineUnwritten is a line of the door's the log or the project's state did not take (a disk
// full, a write that failed), already counted unwritten: what starts something or gives access
// is refused for it, as a wait that ran out, its cause in refused.log alone (factFirst).
type lineUnwritten struct{ cause error }

// lineUnwrittenWords are what the door says of it, its own words, never the cause's, which may
// name the deploy user's paths.
const lineUnwrittenWords = "the server could not log this request"

func (e lineUnwritten) Error() string   { return lineUnwrittenWords + ": " + e.cause.Error() }
func (e lineUnwritten) Unwrap() []error { return []error{waitEnded(lineUnwrittenWords), e.cause} }

// doorServerCodes are the codes the door says for a condition of the server's, not a user's:
// the firewall's load and the space's guard (refuseUnloaded, refuseUnguarded), the door's
// settings (refuseSettings, startFailed) and its records (startFailed). Their lines are the
// server's, with no as.
var doorServerCodes = []string{report.FirewallNotLoaded.ID, report.SpaceUnguarded.ID, report.DoorConfigUnread.ID, report.DoorRecordsUnwritten.ID}

// doorCodeSaid is the door's loggers' OnCode (runDoor): a code the door says for the admin, an
// admin-code line (doorCodeSaidOn) through the request's writer (doorWriter), the server's log
// for the server's own.
func doorCodeSaid(c report.Code) { doorCodeSaidOn(serverDoorLines, doorWriter, c) }

// doorCodeSaidOn writes c, a code the door said for the admin: the request's line through w
// from begin on, and the server's line, with no as, for a code of the server's
// (doorServerCodes) whenever it is said, on server's log; none for the door's verdicts before
// begin read the id.
func doorCodeSaidOn(server func() *doorLines, w *doorLines, c report.Code) {
	l := activity.Line{Kind: activity.KindAdminCode, Phase: activity.PhaseNote, Code: c.ID}
	if c.ID == report.ActivityUnwritten.ID {
		// The log's own, said for a line it did not take: no line of its own.
		return
	}
	if slices.Contains(doorServerCodes, c.ID) {
		w = server()
	}
	w.note(l)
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
	waited, err := s.writer.fact(l)
	// A line not taken refuses what starts something or gives access, and lets through what
	// stops or removes (activity.DoorGateOf): a full disk must not keep a project from stopping.
	if errors.As(err, new(lineUnwritten)) && activity.DoorGateOf(l, facts...) == activity.DoorStops {
		err = nil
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
