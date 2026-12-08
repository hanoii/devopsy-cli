package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// activityWriteUsage is --activity-write's usage, for its usage errors.
const activityWriteUsage = remote.ActivityWriteFlag + " start|set|end|note|line|sweep ..."

// runActivityWrite implements the hidden --activity-write, the one way a script writes the
// activity log (internals/activity.md): an operation's start, a field set after it, its end, a
// note, an operation's one line (an end with no start), the sweep of the records left. It ignores the terminal's and a session's signals from
// its start (a group kill of the script never cuts a line half written), writes nothing to
// stdout or stderr, and exits 0 whatever the log did with the line, but a start where nothing
// is written (remote.ActivityOffExit) and a usage error.
func runActivityWrite(args []string) int {
	signal.Ignore(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	if len(args) == 0 {
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag, Needs: "start|set|end|note|line|sweep", Usage: activityWriteUsage})
	}
	word, rest := args[0], args[1:]
	switch word {
	case "start":
		return activityStart(rest)
	case "set":
		return activitySet(rest)
	case "end":
		return activityEnd(rest)
	case "note":
		return activityNote(rest)
	case "line":
		return activityOneLine(rest)
	case "sweep":
		return activitySweep(rest)
	}
	return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag, Word: word, Usage: activityWriteUsage})
}

// activityArgs reads --activity-write's options after its words (words of them): each
// --<name> <value>, an exit code where they do not read (-1 else).
func activityArgs(word string, args []string, words int, names ...string) ([]string, map[string]string, int) {
	bad := func(w string) int {
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " " + word, Word: w, Usage: activityWriteUsage})
	}
	if len(args) < words {
		return nil, nil, usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " " + word, Needs: "its words", Usage: activityWriteUsage})
	}
	opts := map[string]string{}
	for i := words; i < len(args); i += 2 {
		name, ok := cutFlag(args[i], names)
		if !ok || i+1 >= len(args) {
			return nil, nil, bad(args[i])
		}
		opts[name] = args[i+1]
	}
	return args[:words], opts, -1
}

// cutFlag is arg's name without its dashes when it is one of names.
func cutFlag(arg string, names []string) (string, bool) {
	for _, n := range names {
		if arg == "--"+n {
			return n, true
		}
	}
	return "", false
}

// activityPid reads a pid option, 0 when it is not one.
func activityPid(s string) int {
	pid, err := strconv.Atoi(s)
	if err != nil || pid <= 1 {
		return 0
	}
	return pid
}

// activityStart is --activity-write start <kind> --record <file> --pid <pid> --env <env>
// [--release <id>] [--snapshot <id>] [--parent <address>]: the start's fields into the record its script opened and
// locked under <file>.new, which it then renames to <file>, and only then the start's line, so
// no start goes without a record to end it. Nothing where this server writes no log (a project
// user, a server never set up): remote.ActivityOffExit, its script removing what it opened.
func activityStart(args []string) int {
	words, opts, code := activityArgs("start", args, 1, "record", "pid", "env", "release", "snapshot", "parent")
	if code >= 0 {
		return code
	}
	if _, ok := activity.KindOf(words[0]); !ok || opts["record"] == "" || activityPid(opts["pid"]) == 0 {
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " start", Word: words[0], Usage: activityWriteUsage})
	}
	g := activityLog()
	if g.Path == "" {
		return remote.ActivityOffExit
	}
	l := activityLine(words[0], activity.PhaseStart)
	l.T, l.Pid, l.Env, l.Release, l.Snapshot, l.V = activity.Time(time.Now()), activityPid(opts["pid"]), opts["env"], opts["release"], opts["snapshot"], version
	setSides(&l, opts["parent"], "")
	record := opts["record"]
	endEarlier(g, record)
	if activity.WriteRecord(record+activity.NewSuffix, l) != nil || os.Rename(record+activity.NewSuffix, record) != nil {
		// No record: no start either, and nothing ends it.
		return remote.ActivityOffExit
	}
	g.Append(l)
	return 0
}

// activitySet is --activity-write set --record <file> release|snapshot <id>: a field known after
// the start (the release a rollback, a restore or a take picks, a take's snapshot), kept in the
// record, so whoever ends it writes it. Nothing for a record taken already.
func activitySet(args []string) int {
	words, opts, code := activityArgs("set", args, 2, "record")
	if code >= 0 {
		return code
	}
	if words[0] != "release" && words[0] != "snapshot" || opts["record"] == "" {
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " set", Word: words[0], Usage: activityWriteUsage})
	}
	l, ok := activity.ReadRecord(opts["record"])
	if !ok {
		return 0
	}
	if words[0] == "snapshot" {
		l.Snapshot = words[1]
	} else {
		l.Release = words[1]
	}
	_ = activity.WriteRecord(opts["record"], l)
	return 0
}

// activityEnd is --activity-write end --record <file> --result <result> [--step <step>]
// [--exit <code>] [--prev <id>] [--down <services>]: the operation's end, written once, by
// whoever takes its record first.
func activityEnd(args []string) int {
	_, opts, code := activityArgs("end", args, 0, "record", "result", "step", "exit", "prev", "down")
	if code >= 0 {
		return code
	}
	if opts["record"] == "" || !validResult(opts["result"]) {
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " end", Word: opts["result"], Usage: activityWriteUsage})
	}
	exit, err := strconv.Atoi(opts["exit"])
	if opts["exit"] != "" && err != nil {
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " end --exit", Word: opts["exit"], Usage: activityWriteUsage})
	}
	activityLog().End(opts["record"], time.Now(), func(l *activity.Line) {
		l.Result, l.Step, l.Prev, l.Down = opts["result"], opts["step"], opts["prev"], strings.Fields(opts["down"])
		if opts["exit"] != "" {
			l.Exit = &exit
		}
	})
	return 0
}

// validResult says whether r is an end's result.
func validResult(r string) bool {
	for _, each := range activity.Results {
		if r == each {
			return true
		}
	}
	return false
}

// activityNote is --activity-write note <kind> --env <env> --pid <pid> [--release <id>]
// [--release-dir <dir>] [--exit <code>] [--role <role>] [--down <services>] [--mark <code>
// --parent <address>]: a line alone, within its operation (its pid, its script's): an upload's,
// its fields from the release's record in <dir>; a switch's; a failed prune's; a role's;
// services left down; a sync's mark written.
func activityNote(args []string) int {
	words, opts, code := activityArgs("note", args, 1, "env", "pid", "release", "release-dir", "exit", "role", "down", "mark", "parent")
	if code >= 0 {
		return code
	}
	switch words[0] {
	case activity.KindUpload, activity.KindSwitch, activity.KindPrune, activity.KindRole, activity.KindLeftDown, activity.KindMarked:
	default:
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " note", Word: words[0], Usage: activityWriteUsage})
	}
	l := activityLine(words[0], activity.PhaseNote)
	l.Env, l.Release, l.Role, l.Down, l.Mark = opts["env"], opts["release"], opts["role"], strings.Fields(opts["down"]), opts["mark"]
	setSides(&l, opts["parent"], "")
	if pid := activityPid(opts["pid"]); pid != 0 {
		l.Pid = pid
	}
	if dir := opts["release-dir"]; dir != "" {
		l.Release = filepath.Base(dir)
		var r remote.Record
		if b, err := os.ReadFile(filepath.Join(dir, remote.RecordFile)); err == nil && json.Unmarshal(b, &r) == nil {
			l.Commit, l.Branch, l.Dirty, l.Mode = r.Commit, r.Branch, r.Dirty, r.Mode
		}
	}
	if e, err := strconv.Atoi(opts["exit"]); err == nil {
		l.Exit = &e
	}
	activityLog().Append(l)
	return 0
}

// activityOneLine is --activity-write line <kind> --env <env> --pid <pid> --result <result>
// [--exit <code>] [--parent <address>] [--changed <names>]: an operation's one line, an end
// with no start and no record, for an operation that cannot be cut halfway (an --inherit's
// write, one mv under the lock).
func activityOneLine(args []string) int {
	words, opts, code := activityArgs("line", args, 1, "env", "pid", "result", "exit", "parent", "changed")
	if code >= 0 {
		return code
	}
	if words[0] != activity.KindInherit || !validResult(opts["result"]) {
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " line", Word: words[0], Usage: activityWriteUsage})
	}
	l := activityLine(words[0], activity.PhaseEnd)
	l.Env, l.Result = opts["env"], opts["result"]
	setSides(&l, opts["parent"], "")
	l.SetChanged(strings.Fields(opts["changed"]))
	if pid := activityPid(opts["pid"]); pid != 0 {
		l.Pid = pid
	}
	if e, err := strconv.Atoi(opts["exit"]); err == nil && opts["result"] != activity.ResultOK {
		l.Exit = &e
	}
	activityLog().Append(l)
	return 0
}

// activitySweep is --activity-write sweep <base> [--self <record>], run by whatever takes an
// environment's release lock exclusively, once it holds it (sweepHeld), its own record, the
// script's of that name ("" for a script with none), left alone.
func activitySweep(args []string) int {
	words, opts, code := activityArgs("sweep", args, 1, "self")
	if code >= 0 {
		return code
	}
	sweepHeld(words[0], opts["self"], false)
	return 0
}

// sweepHeld sweeps the records in base, its caller holding the lock that keeps a new operation
// from starting there (the release lock exclusively, a push's sync lock): each record whose lock
// it gets without waiting is an operation that ended with no end of its own (killed outright, a
// reboot, Docker not answering past its switch), ended here as cut, where it was found as
// --status finds it (sweptAt); a record's name around it that a process gone left is removed
// with no line. The record of self (the caller's own, or the script's it runs under) is skipped:
// its lock is held by the caller, and Locked would try it for its whole hold. By its name, never
// a pid alone: another's record of a pid reused is no caller's. Its caller catches or ignores
// signals first (interruptible, runActivityWrite), so none cuts an end halfway.
//
// Under the snapshot lock (snapshots) it takes the records of a take and of a release snapshot's
// tars (snapshotKind) and only those, under any other lock every other: what a snapshot left
// (its .tmp, which words its cut) is settled by the snapshot lock's holder alone.
func sweepHeld(base, self string, snapshots bool) {
	var state *envState
	g := activityLog()
	for path, r := range activity.Records(base) {
		if self != "" && (path == filepath.Join(base, filepath.Base(self)) || path == filepath.Join(base, filepath.Base(self))+activity.NewSuffix) {
			continue
		}
		if snapshotKind(r.Kind) != snapshots {
			continue
		}
		if r.New || r.Taken {
			if activity.Leftover(path, r) {
				_ = os.Remove(path)
			}
			continue
		}
		locked, f := activity.Locked(path)
		if locked || f == nil {
			continue
		}
		if state == nil {
			// Read once, at the first record to end: the lock is the caller's, and nothing that
			// changes the state runs meanwhile.
			st := sweepState(base)
			state = &st
		}
		start, _ := activity.ReadRecord(path)
		at, prev, mark := sweptAt(base, start, *state)
		g.End(path, time.Now(), func(l *activity.Line) {
			l.Result, l.At, l.Took = activity.ResultCut, at, nil
			if prev != "" {
				l.Prev = prev
			}
			if mark != "" {
				l.Mark = mark
			}
		})
		f.Close()
	}
}

// snapshotKind is whether kind is a take's or a release snapshot's tars', the records the
// snapshot lock's holder sweeps (sweepHeld).
func snapshotKind(kind string) bool {
	return kind == activity.KindSnapshot || kind == activity.KindReleaseSnapshot
}

// takesLines is whether the snapshot lines left in base (snapshot <id> <service>, id) are a
// take's, by a take's record naming id, live or cut: a release's sweep never counts them as
// what it stopped.
func takesLines(base, id string) bool {
	if id == "" {
		return false
	}
	for path, r := range activity.Records(base) {
		if r.Kind != activity.KindSnapshot || r.New || r.Taken {
			continue
		}
		if l, ok := activity.ReadRecord(path); ok && l.Snapshot == id {
			return true
		}
	}
	return false
}

// sweepState is what --status reads of a cut in base (remote.SweepState, run through sh, base
// in its environment), parsed as --status parses it: one reading for both.
func sweepState(base string) envState {
	cmd := exec.Command("sh", "-c", remote.SweepState)
	cmd.Env = append(os.Environ(), "base="+base)
	out, _ := cmd.Output()
	return parseStatus(string(out))
}

// ownMark says whether the environment's data left incomplete is the operation start's own, by
// id, never by time: the mark's op (remote.IncompleteLine's, a sync's its id, a settle's the
// files' sync, a kept mark its own), or the sync whose files no holder settled (state.filesID,
// their first line's id), equal to the record's op. Another's (an import's a restore runs on, a
// restore's a syncing release runs on, an earlier one no write replaced, a sync's a queued
// holder waited behind) was there before it, and --status words it as its maker's.
func ownMark(start activity.Line, state envState) bool {
	if start.Op == "" {
		return false
	}
	return state.mark != nil && state.mark.Op == start.Op || state.filesID == start.Op
}

// activatingID is the release the activating mark names (remote.ActivatingFile), and whether
// one is there: --status reads it only for a release current, the sweep for one with none too.
func activatingID(base string) (id string, there bool) {
	b, err := os.ReadFile(filepath.Join(base, remote.ActivatingFile))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	id, _, _ = strings.Cut(string(b), "\t")
	return strings.TrimSpace(id), true
}

// sweptAt is where an operation's record start was cut off, read from state, what --status
// reads of the environment (remote.CutLines, with its current release): an activation past its
// switch by the cut activation of its release, in the restart after it, once live, its release
// current with no activating mark (past its complete), or taken down, a first release marked
// and failed with nothing current; else, an activation or a --no-code restore,
// with its data left incomplete (a mark it left, ownMark), with what it stopped left down, or,
// an activation, before its switch with nothing changed. A sync's holder: a reset in its wipe,
// its data left incomplete (its mark, or its files no holder settled, by its op), what it stopped
// itself left down (its own lines, by its op, the sync's id), mark or not, the mark's code then
// with it (mark), past its copy before that (its id the last sync's that completed: its run
// step may not have run), else before anything was copied; a push, with what it stopped left down (the
// parent's stop lines), else before. None for another kind, or a --no-code restore that left
// neither (its kind's own cut words).
func sweptAt(base string, start activity.Line, state envState) (at, prev, mark string) {
	idIn := func(path string) string {
		data, _ := os.ReadFile(path)
		return strings.TrimSpace(string(data))
	}
	switch start.Kind {
	case activity.KindSync, activity.KindReset:
		// A reset cut in its own wipe, by the id its file names (WipingCut reads the lock, the
		// sweeper's): beside another's, it was cut before its claim.
		if start.Kind == activity.KindReset && start.Op != "" && idIn(filepath.Join(base, remote.SyncWipingFile)) == start.Op {
			return activity.AtWipe, "", ""
		}
		switch {
		case ownMark(start, state):
			return activity.AtData, "", ""
		case start.Op != "" && state.syncedID == start.Op:
			return activity.AtCopied, "", ""
		case start.Op != "" && len(state.leftOwn[start.Op]) > 0:
			return stoppedUnder(state)
		}
		return activity.AtBefore, "", ""
	case activity.KindPush, activity.KindExport:
		// The parent's, or the environment an export reads: it changes no data there, and its own
		// stops are plain stop lines.
		if len(cutStops(start, state)) > 0 {
			return stoppedUnder(state)
		}
		return activity.AtBefore, "", ""
	case activity.KindImport:
		// Its own mark from its first write (markIncomplete: an import's, of its service, by its
		// op), else its stops, plain stop lines as an export's. A data hook's own import inside its
		// sync writes no mark of its own: under a sync's mark that sync completes (the mark's op
		// its own, or its sync's files), what it wrote is the sync's to complete, and no place
		// says more; with no mark, it would have marked its first write, so it wrote nothing.
		switch m := state.mark; {
		case m.IsImport() && start.Op != "" && m.Op == start.Op && m.From == start.Service:
			return activity.AtData, "", ""
		case len(cutStops(start, state)) > 0:
			return stoppedUnder(state)
		case m != nil && start.Op != "" && (m.Op == start.Op || state.filesID == start.Op):
			return "", "", ""
		}
		return activity.AtBefore, "", ""
	case activity.KindRelease, activity.KindRollback, activity.KindRestore:
		if a := state.cut; a != nil && start.Release != "" {
			switch {
			case a.Kind == "restart" && a.From == start.Release:
				return activity.AtRestart, a.ID, ""
			case a.Kind != "restart" && a.ID == start.Release:
				return activity.AtSwitch, "", ""
			}
		}
		marked, there := activatingID(base)
		switch {
		case start.Release == "":
		case state.id == start.Release:
			// Past its complete, which removes the mark; a mark of another left, a failed run step's
			// restart killed before its switch back, is no live release's.
			if !there {
				return activity.AtLive, "", ""
			}
			return "", "", ""
		case state.none && state.failed == start.Release && marked == start.Release:
			// Its mark written before its switch, its failure after it, nothing current: a first
			// release taken down once its run step failed (a failure before its switch, not_live,
			// comes before any mark).
			return activity.AtDown, "", ""
		}
	case activity.KindSnapshot, activity.KindReleaseSnapshot:
		// Under the snapshot lock, before its holder finishes or removes what one left: by its
		// own snapshot lines (a take's stopped pass), its .tmp, its snapshot in place.
		// A take with no id yet never stopped anything; one with its id and nothing left may have
		// had its stops started by a settle under the release lock first: no place.
		snaps := snapshotsOf(base)
		switch {
		case start.Snapshot == "" && start.Kind == activity.KindSnapshot:
			return activity.AtBefore, "", ""
		case start.Snapshot == "":
		case start.Kind == activity.KindSnapshot && state.leftSnapID == start.Snapshot && len(state.leftSnaps) > 0:
			return stoppedUnder(state)
		case start.Kind == activity.KindSnapshot && fileExists(filepath.Join(snaps, start.Snapshot+".tmp")) && !takeComplete(filepath.Join(snaps, start.Snapshot+".tmp")):
			// Cut in its stopped pass, its lines gone: a settle started its stops first.
			return "", "", ""
		case fileExists(filepath.Join(snaps, start.Snapshot+".tmp")):
			return activity.AtTars, "", ""
		case fileExists(filepath.Join(snaps, start.Snapshot)):
			return activity.AtTaken, "", ""
		}
		return "", "", ""
	case activity.KindRestoreData:
	default:
		return "", "", ""
	}
	switch {
	case ownMark(start, state):
		return activity.AtData, "", ""
	case len(cutStops(start, state)) > 0 || len(state.leftSnaps) > 0 && !takesLines(base, state.leftSnapID):
		// Stopped by an operation, never a take's lines; make lines are a finish's, which stopped
		// nothing.
		return stoppedUnder(state)
	case start.Kind == activity.KindRestoreData:
		return "", "", ""
	}
	return activity.AtBefore, "", ""
}

// cutStops is what of the record's stop lines a cut operation other than a sync's holder may
// have stopped itself: never a service an own line gives to a sync of another id (that sync's,
// which its mark keeps down), nor, for an import, to its own op's (a hook's import shares its
// sync's id, and its own stops are plain lines).
func cutStops(start activity.Line, state envState) []string {
	return slices.DeleteFunc(slices.Clone(state.leftStops), func(name string) bool {
		for id, names := range state.leftOwn {
			if (id != start.Op || start.Kind == activity.KindImport) && slices.Contains(names, name) {
				return true
			}
		}
		return false
	})
}

// stoppedUnder is the place of a cut that left what it stopped down, read from its own lines
// whatever the mark (CutLines): under another's mark, through which no settle starts them, the
// mark keeps them down, named by its code.
func stoppedUnder(state envState) (at, prev, mark string) {
	if state.mark != nil {
		mark = state.mark.Code
	}
	return activity.AtStopped, "", mark
}

// A Go operation's phases, the step its failure carries: a push's (check, prepare, stop, clone,
// copy, streams, start, finish), an export's (check, stop, clone, export, start), an import's
// (check, spool, tar, images, stop, write, land, start), a release snapshot's (tar), a removal's
// (remove).
const (
	phaseCheck   = "check"
	phasePrepare = "prepare"
	phaseStop    = "stop"
	phaseClone   = "clone"
	phaseCopy    = "copy"
	phaseStreams = "streams"
	phaseStart   = "start"
	phaseFinish  = "finish"
	phaseExport  = "export"
	phaseSpool   = "spool"
	phaseTar     = "tar"
	phaseImages  = "images"
	phaseWrite   = "write"
	phaseLand    = "land"
	phaseRemove  = "remove"
)

// goOp is a Go operation's activity (a push's): its record in its environment's directory, made
// and locked by this process, the lock kept on a file it holds open for the operation's life
// (close-on-exec, as Go opens every file: no hook or container client it runs holds it), its
// phase, which a failure carries as its step, and whether it changed anything yet. One with no
// record (startOp wrote nothing) ends nothing.
type goOp struct {
	record  string
	f       *os.File
	phase   string
	changed bool
	// downNoted is whether its left-down note is written (noteDown).
	downNoted bool
}

// startOp starts a Go operation of kind on the environment at base, from the release at
// projectDir, set filling its start's own fields: its record made under its new name (O_EXCL,
// 0600, its claims kept from other users as the log keeps them), locked, filled and renamed,
// then its start. Nothing outside a release (cli.InRelease: a laptop's devopsy writes no
// server's log), on a server writing no log, or for a base outside the release root. Called
// once its caller catches signals (interruptible), so none kills it between its record and its
// start.
func startOp(projectDir, base, kind string, set func(*activity.Line)) *goOp {
	op := &goOp{}
	if !cli.InRelease(projectDir) {
		return op
	}
	g := activityLog()
	env := envPathOf(base)
	if g.Path == "" || env == "" {
		return op
	}
	record := filepath.Join(base, activity.RecordName(kind, os.Getpid()))
	made := record + activity.NewSuffix
	f, err := os.OpenFile(made, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return op
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		_ = os.Remove(made)
		return op
	}
	l := activityLine(kind, activity.PhaseStart)
	l.T, l.Env, l.V = activity.Time(time.Now()), env, version
	if set != nil {
		set(&l)
	}
	endEarlier(g, record)
	if activity.WriteRecord(made, l) != nil || os.Rename(made, record) != nil {
		f.Close()
		_ = os.Remove(made)
		return op
	}
	g.Append(l)
	op.record, op.f = record, f
	return op
}

// endEarlier ends a record already under record's name, an earlier process's of the same pid (a
// reboot, its pid reused), as cut where nothing says more, before a start takes that name: no
// start replaces another, a script's (activityStart) or a Go operation's (startOp).
func endEarlier(g activity.Log, record string) {
	if fi, err := os.Lstat(record); err == nil && fi.Mode().IsRegular() {
		g.End(record, time.Now(), func(l *activity.Line) { l.Result, l.At, l.Took = activity.ResultCut, "", nil })
	}
}

// envPathOf is the environment at base in its directory form (an activity line's env): base
// made relative to this server's release root, the deploy user's releases: (never a variable,
// which a caller could set), "" for a base outside it.
func envPathOf(base string) string {
	settings, err := remote.ReleaseSettings()
	if err != nil {
		return ""
	}
	rel, err := filepath.Rel(filepath.Clean(settings.Root), filepath.Clean(base))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return ""
	}
	return rel
}

// end ends op with result, its step, the exit where it is not ok, the services it left down;
// at most once.
func (op *goOp) end(result, step string, exit int, down []string) {
	if op.f == nil {
		return
	}
	activityLog().End(op.record, time.Now(), func(l *activity.Line) {
		l.Result, l.Step, l.Down = result, step, down
		if exit != 0 && result != activity.ResultOK {
			l.Exit = &exit
		}
	})
	op.f.Close()
	op.f = nil
}

// set fills fields known only once op runs into its record (a removal's ids removed), so its
// end, whoever writes it, carries them, as a script's act_set does.
func (op *goOp) set(f func(*activity.Line)) {
	if op.f == nil {
		return
	}
	if l, ok := activity.ReadRecord(op.record); ok {
		f(&l)
		_ = activity.WriteRecord(op.record, l)
	}
}

// ok ends op ok, its exit 0.
func (op *goOp) ok() int {
	op.end(activity.ResultOK, "", 0, nil)
	return 0
}

// fail says err as failErr does and ends op by it (resultOf), its exit failErr's.
func (op *goOp) fail(err error) int { return op.exit(err, failErr(err)) }

// exit ends op by err (resultOf), said already, with code, its process's exit as its caller made
// it, and returns the exit resultOf gives with the end: ok for a nil err.
func (op *goOp) exit(err error, code int) int {
	result, step, code := resultOf(err, op.changed, op.phase, code)
	op.end(result, step, code, nil)
	return code
}

// exitRefusing is exit, its code refused where op ends refused (resultOf): one decision for
// the end and the exit, so neither a failure nor a cancel exits as a refusal.
func (op *goOp) exitRefusing(err error, code, refused int) int {
	result, step, code := resultOf(err, op.changed, op.phase, code)
	if result == activity.ResultRefused {
		code = refused
	}
	op.end(result, step, code, nil)
	return code
}

// noteDown writes op's left-down note, names the services it stopped and could not start again,
// at most once: as soon as a restore that was to start them failed, whatever comes after.
func (op *goOp) noteDown(names []string) {
	if op.f == nil || op.downNoted || len(names) == 0 {
		return
	}
	op.downNoted = true
	goNote(filepath.Dir(op.record), activity.KindLeftDown, func(l *activity.Line) { l.Down = names })
}

// leftDown ends op live-services-down, its left-down note written (noteDown), names the services
// it stopped and could not start again, its exit code: only after a complete, accepted copy.
func (op *goOp) leftDown(names []string, code int) int {
	op.noteDown(names)
	op.end(activity.ResultLiveServicesDown, "", code, names)
	return code
}

// failedDown ends op failed in step, its left-down note written (noteDown), names what it left
// down, its exit code: a restore that failed where op did not go through, never cancelled or
// refused, since what it stopped is down.
func (op *goOp) failedDown(step string, names []string, code int) int {
	op.noteDown(names)
	op.end(activity.ResultFailed, step, code, names)
	return code
}

// resultOf is a Go operation's end and its exit for the error it ends with, from the exit its
// caller made of it (code: failErr's, or a check's), in one reading, by what the error is marked
// where it was made and whether the operation changed anything yet: before its first change, a
// refusal (report.Refusal, a door's of either kind, doorKindOf) refused, an interrupt
// (errInterrupted, the session gone too: sessionEnded) cancelled, a wait that gave up (waitEnded,
// the door's answer that its wait ran out too, whatever its site marked, or exit 75) busy; any
// other failed, and every one past the first change, its step the phase it was in. Busy exits
// remote.LockGaveUpExit, and nothing else does: an operation knows whether it changed anything,
// which no site's mark does.
func resultOf(err error, changed bool, phase string, code int) (result, step string, exit int) {
	if err == nil {
		return activity.ResultOK, "", code
	}
	if !changed {
		var e *cli.ExitError
		switch k := doorKindOf(err); {
		case k == refusedToFix, k == refusedForNow:
			return activity.ResultRefused, "", code
		case errors.Is(err, errInterrupted), errors.As(err, new(sessionEnded)):
			return activity.ResultCancelled, "", code
		case k == waitRanOut, errors.As(err, &e) && e.Code == remote.LockGaveUpExit:
			return activity.ResultBusy, "", remote.LockGaveUpExit
		}
	}
	if code == remote.LockGaveUpExit {
		code = 1
	}
	return activity.ResultFailed, phase, code
}

// goNote writes a note of kind on the environment at base, in this devopsy's operation (its
// session's op, its pid), set filling its own fields: nothing on a server writing no log, or for
// a base outside the release root (a laptop's devopsy).
func goNote(base, kind string, set func(*activity.Line)) {
	g := activityLog()
	env := envPathOf(base)
	if g.Path == "" || env == "" {
		return
	}
	l := activityLine(kind, activity.PhaseNote)
	l.Env = env
	set(&l)
	g.Append(l)
}

// markNote writes the note of kind (marked, cleared) of the mark m on the environment at base:
// its code, and what it is from in the field that names it (a parent's address, an imported
// service, a restored snapshot).
func markNote(base, kind string, m *remote.Incomplete) {
	goNote(base, kind, func(l *activity.Line) {
		l.Mark = m.Code
		switch m.Code {
		case remote.IncompleteImport:
			setService(l, m.From)
		case remote.IncompleteRestore:
			l.Snapshot = m.From
		default:
			setSides(l, m.From, "")
		}
	})
}

// clearMark removes the environment's mark at base where mine says it is the caller's to
// clear, and notes it cleared: the one way devopsy's Go removes a mark.
func clearMark(base string, mine func(*remote.Incomplete) bool) error {
	m := readMark(base)
	if m == nil || !mine(m) {
		return nil
	}
	if err := os.Remove(filepath.Join(base, remote.SyncIncompleteFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	markNote(base, activity.KindCleared, m)
	return nil
}
