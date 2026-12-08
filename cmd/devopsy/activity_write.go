package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// activityWriteUsage is --activity-write's usage, for its usage errors.
const activityWriteUsage = remote.ActivityWriteFlag + " start|set|end|note|sweep ..."

// runActivityWrite implements the hidden --activity-write, the one way a script writes the
// activity log (internals/activity.md): an operation's start, a field set after it, its end, a
// note, the sweep of the records left. It ignores the terminal's and a session's signals from
// its start (a group kill of the script never cuts a line half written), writes nothing to
// stdout or stderr, and exits 0 whatever the log did with the line, but a start where nothing
// is written (remote.ActivityOffExit) and a usage error.
func runActivityWrite(args []string) int {
	signal.Ignore(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	if len(args) == 0 {
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag, Needs: "start|set|end|note|sweep", Usage: activityWriteUsage})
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
// [--release <id>] [--snapshot <id>]: the start's fields into the record its script opened and
// locked under <file>.new, which it then renames to <file>, and only then the start's line, so
// no start goes without a record to end it. Nothing where this server writes no log (a project
// user, a server never set up): remote.ActivityOffExit, its script removing what it opened.
func activityStart(args []string) int {
	words, opts, code := activityArgs("start", args, 1, "record", "pid", "env", "release", "snapshot")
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
	record := opts["record"]
	if activity.WriteRecord(record+activity.NewSuffix, l) != nil || os.Rename(record+activity.NewSuffix, record) != nil {
		// No record: no start either, and nothing ends it.
		return remote.ActivityOffExit
	}
	g.Append(l)
	return 0
}

// activitySet is --activity-write set --record <file> release <id>: a field known after the
// start (the release a rollback or a restore picks), kept in the record, so whoever ends it
// writes it. Nothing for a record taken already.
func activitySet(args []string) int {
	words, opts, code := activityArgs("set", args, 2, "record")
	if code >= 0 {
		return code
	}
	if words[0] != "release" || opts["record"] == "" {
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " set", Word: words[0], Usage: activityWriteUsage})
	}
	l, ok := activity.ReadRecord(opts["record"])
	if !ok {
		return 0
	}
	l.Release = words[1]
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
// [--release-dir <dir>] [--exit <code>] [--role <role>] [--down <services>]: a line alone,
// within its operation (its pid, its script's): an upload's, its fields from the release's
// record in <dir>; a switch's; a failed prune's; a role's; services left down.
func activityNote(args []string) int {
	words, opts, code := activityArgs("note", args, 1, "env", "pid", "release", "release-dir", "exit", "role", "down")
	if code >= 0 {
		return code
	}
	switch words[0] {
	case activity.KindUpload, activity.KindSwitch, activity.KindPrune, activity.KindRole, activity.KindLeftDown:
	default:
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " note", Word: words[0], Usage: activityWriteUsage})
	}
	l := activityLine(words[0], activity.PhaseNote)
	l.Env, l.Release, l.Role, l.Down = opts["env"], opts["release"], opts["role"], strings.Fields(opts["down"])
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

// activitySweep is --activity-write sweep <base> [--self <pid>], run by whatever takes an
// environment's release lock exclusively, once it holds it (sweepHeld), its own record, the
// script's of pid, left alone.
func activitySweep(args []string) int {
	words, opts, code := activityArgs("sweep", args, 1, "self")
	if code >= 0 {
		return code
	}
	self := 0
	if s, ok := opts["self"]; ok {
		if self = activityPid(s); self == 0 {
			return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " sweep --self", Word: s, Usage: activityWriteUsage})
		}
	}
	sweepHeld(words[0], self)
	return 0
}

// sweepHeld sweeps the records in base, its caller holding the lock that keeps a new operation
// from starting there (the release lock exclusively, a push's sync lock): each record whose lock
// it gets without waiting is an operation that ended with no end of its own (killed outright, a
// reboot, Docker not answering past its switch), ended here as cut, where it was found as
// --status finds it (sweptAt); a record's name around it that a process gone left is removed
// with no line. The record of self (the caller's own, or the script's it runs under) is skipped:
// its lock is held by the caller, and Locked would try it for its whole hold.
func sweepHeld(base string, self int) {
	var state *envState
	g := activityLog()
	for path, r := range activity.Records(base) {
		if self != 0 && r.Pid == self && !r.Taken {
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
		at, prev := sweptAt(base, start, *state)
		g.End(path, time.Now(), func(l *activity.Line) {
			l.Result, l.At, l.Took = activity.ResultCut, at, nil
			if prev != "" {
				l.Prev = prev
			}
		})
		f.Close()
	}
}

// sweepState is what --status reads of a cut in base (remote.SweepState, run through sh, base
// in its environment), parsed as --status parses it: one reading for both.
func sweepState(base string) envState {
	cmd := exec.Command("sh", "-c", remote.SweepState)
	cmd.Env = append(os.Environ(), "base="+base)
	out, _ := cmd.Output()
	return parseStatus(string(out))
}

// ownMark says whether mark, what --status reads of an environment's data left incomplete, is
// the operation start's own: a restore's mark for a restore, full or --no-code, a sync's (its
// files a holder never settled included, which the release's own lock-taking settled before it
// ran) for a release that syncs and a sync's holder, its file written since the operation
// started. Another's (an
// import's a restore runs on, a restore's a syncing release runs on, an earlier one no write
// replaced) was there before it, and --status words it as its maker's. The file's time, never
// the mark's since, which keeps the first mark's (markIncomplete).
func ownMark(base string, start activity.Line, mark *remote.Incomplete) bool {
	if mark == nil {
		return false
	}
	switch start.Kind {
	case activity.KindRestore, activity.KindRestoreData:
		if !mark.IsRestore() {
			return false
		}
	case activity.KindRelease, activity.KindSync, activity.KindReset:
		if mark.IsRestore() || mark.IsImport() {
			return false
		}
		if mark.Code == "" {
			return true
		}
	default:
		return false
	}
	began, ok := start.When()
	fi, err := os.Stat(filepath.Join(base, remote.SyncIncompleteFile))
	return ok && err == nil && !fi.ModTime().Before(began.Truncate(time.Second))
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
// its data left incomplete (its mark, or its files no holder settled), what it stopped itself
// left down (its own lines, by its op, the sync's id), else before anything was copied; a push,
// with what it stopped left down (the parent's stop lines), else before. None for another kind,
// or a --no-code restore that left neither (its kind's own cut words).
func sweptAt(base string, start activity.Line, state envState) (at, prev string) {
	switch start.Kind {
	case activity.KindSync, activity.KindReset:
		// A reset cut in its wipe, by its file alone (WipingCut reads the lock, the sweeper's).
		if start.Kind == activity.KindReset && fileExists(filepath.Join(base, remote.SyncWipingFile)) {
			return activity.AtWipe, ""
		}
		switch {
		case ownMark(base, start, state.mark):
			return activity.AtData, ""
		case state.leftOwnID != "" && state.leftOwnID == start.Op:
			return activity.AtStopped, ""
		}
		return activity.AtBefore, ""
	case activity.KindPush:
		// The parent's: it changes no data there, and its own stops are plain stop lines.
		if len(state.leftStops) > 0 {
			return activity.AtStopped, ""
		}
		return activity.AtBefore, ""
	case activity.KindRelease, activity.KindRollback, activity.KindRestore:
		if a := state.cut; a != nil && start.Release != "" {
			switch {
			case a.Kind == "restart" && a.From == start.Release:
				return activity.AtRestart, a.ID
			case a.Kind != "restart" && a.ID == start.Release:
				return activity.AtSwitch, ""
			}
		}
		marked, there := activatingID(base)
		switch {
		case start.Release == "":
		case state.id == start.Release:
			// Past its complete, which removes the mark; a mark of another left, a failed run step's
			// restart killed before its switch back, is no live release's.
			if !there {
				return activity.AtLive, ""
			}
			return "", ""
		case state.none && state.failed == start.Release && marked == start.Release:
			// Its mark written before its switch, its failure after it, nothing current: a first
			// release taken down once its run step failed (a failure before its switch, not_live,
			// comes before any mark).
			return activity.AtDown, ""
		}
	case activity.KindRestoreData:
	default:
		return "", ""
	}
	switch {
	case ownMark(base, start, state.mark):
		return activity.AtData, ""
	case state.left != "":
		return activity.AtStopped, ""
	case start.Kind == activity.KindRestoreData:
		return "", ""
	}
	return activity.AtBefore, ""
}
