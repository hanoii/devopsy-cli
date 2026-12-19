package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"unicode/utf8"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// activityWriteUsage is --activity-write's usage, for its usage errors.
const activityWriteUsage = remote.ActivityWriteFlag + " start|set|end|note|line|sweep|records ..."

// runActivityWrite implements the hidden --activity-write, the one way a script writes the
// activity log (internals/activity.md): an operation's start, a field set after it, its end, a
// note, an operation's one line (an end with no start), the sweep of the records left, and the
// directory of a destroy's records (records). It ignores the terminal's and a session's signals
// from its start (a group kill of the script never cuts a line half written), writes nothing to
// stdout or stderr but records' directory, and exits 0 whatever the log did with the line, but a
// start where nothing is written (remote.ActivityOffExit) and a usage error.
func runActivityWrite(args []string) int {
	signal.Ignore(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	if len(args) == 0 {
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag, Needs: "start|set|end|note|line|sweep|records", Usage: activityWriteUsage})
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
	case "records":
		return activityRecords(rest)
	}
	return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag, Word: word, Usage: activityWriteUsage})
}

// activityArgs reads --activity-write's options after its words (words of them): each
// --<name> <value>, or --<name> alone for one of activityBools (its value "1"), an exit code
// where they do not read (-1 else).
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
		if ok && slices.Contains(activityBools, name) {
			opts[name] = "1"
			i--
			continue
		}
		if !ok || i+1 >= len(args) {
			return nil, nil, bad(args[i])
		}
		opts[name] = args[i+1]
	}
	return args[:words], opts, -1
}

// activityBools are the writer's options that take no value: a read's values shown unmasked,
// a key's lines on stdin.
var activityBools = []string{"shown", "key-line"}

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
// [--release <id>] [--snapshot <id>] [--parent <address>] [--changed <names>]: the start's
// fields into the record its script opened and
// locked under <file>.new, which it then renames to <file>, and only then the start's line, so
// no start goes without a record to end it. Nothing where this server writes no log (a server
// never set up, a project user's with no door or none there): remote.ActivityOffExit, its script
// removing what it opened.
func activityStart(args []string) int {
	words, opts, code := activityArgs("start", args, 1, "record", "pid", "env", "release", "snapshot", "parent", "changed")
	if code >= 0 {
		return code
	}
	if _, ok := activity.KindOf(words[0]); !ok || opts["record"] == "" || activityPid(opts["pid"]) == 0 {
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " start", Word: words[0], Usage: activityWriteUsage})
	}
	return startOn(activityLog(), words[0], opts)
}

// startOn is activityStart's start of kind on g, opts its options read.
func startOn(g activity.Log, kind string, opts map[string]string) int {
	words := []string{kind}
	if !g.On() {
		return remote.ActivityOffExit
	}
	l := activityLine(words[0], activity.PhaseStart)
	l.T, l.Pid, l.Env, l.Release, l.Snapshot, l.V = activity.Time(time.Now()), activityPid(opts["pid"]), opts["env"], opts["release"], opts["snapshot"], version
	setSides(&l, opts["parent"], "")
	l.SetChanged(strings.Fields(opts["changed"]))
	l = activity.Formed(l)
	record := opts["record"]
	endEarlier(g, record)
	if activity.WriteRecord(record+activity.NewSuffix, activity.RecordOf(l)) != nil || os.Rename(record+activity.NewSuffix, record) != nil {
		// No record: no start either, and nothing ends it.
		return remote.ActivityOffExit
	}
	// A project user's start is asked once its record is made: where there is no door or no log,
	// the record goes and nothing is written; any other failure keeps it, for its end to ask.
	if g.Ask != nil {
		if errors.Is(g.Asked(l), activity.ErrNoLog) {
			_ = os.Remove(record)
			return remote.ActivityOffExit
		}
		return 0
	}
	g.Append(l)
	return 0
}

// activitySet is --activity-write set --record <file> release|snapshot <id>, or at <place>: a
// field known after the start (the release a rollback, a restore or a take picks, a take's
// snapshot), kept in the record, so whoever ends it writes it; or a destroy's progress
// (destroyPlace: destroying, removing, removed), which its sweep reads (destroyAt), and no end
// carries. Nothing for a record taken already.
func activitySet(args []string) int {
	words, opts, code := activityArgs("set", args, 2, "record")
	if code >= 0 {
		return code
	}
	known := words[0] == "release" || words[0] == "snapshot" || words[0] == "at" && destroyPlace(words[1])
	if !known || opts["record"] == "" {
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " set", Word: words[0], Usage: activityWriteUsage})
	}
	updateRecord(opts["record"], func(l *activity.Line) {
		switch words[0] {
		case "snapshot":
			l.Snapshot = words[1]
		case "at":
			l.At = words[1]
		default:
			l.Release = words[1]
		}
	})
	return 0
}

// activityEnd is --activity-write end --record <file> --result <result> [--step <step>]
// [--exit <code>] [--step-exit <code>] [--prev <id>] [--down <services>] [--at made-again]: the
// operation's end, written once, by whoever takes its record first.
func activityEnd(args []string) int {
	_, opts, code := activityArgs("end", args, 0, "record", "result", "step", "exit", stepExitOpt, "prev", "down", "at")
	if code >= 0 {
		return code
	}
	if opts["record"] == "" || !validResult(opts["result"]) {
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " end", Word: opts["result"], Usage: activityWriteUsage})
	}
	if opts["at"] != "" && opts["at"] != activity.AtMadeAgain {
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " end --at", Word: opts["at"], Usage: activityWriteUsage})
	}
	codes := map[string]*int{}
	for _, name := range []string{"exit", stepExitOpt} {
		if opts[name] == "" {
			continue
		}
		c, err := strconv.Atoi(opts[name])
		if err != nil {
			return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " end --" + name, Word: opts[name], Usage: activityWriteUsage})
		}
		codes[name] = &c
	}
	activityLog().End(opts["record"], time.Now(), func(l *activity.Line) {
		// A place is a cut's, which its sweep writes: a destroy's in its record is for that. The
		// one an end gives is a destroy's made-again (--at).
		l.Result, l.Step, l.Prev, l.Down, l.At = opts["result"], opts["step"], opts["prev"], strings.Fields(opts["down"]), opts["at"]
		l.Exit, l.StepExit = codes["exit"], codes[stepExitOpt]
		*l = activity.Formed(*l)
	})
	return 0
}

// stepExitOpt is end's option of the step's own exit (remote.StepExitFlag).
var stepExitOpt = strings.TrimPrefix(remote.StepExitFlag, "--")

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
// --parent <address>] [--changed <names>]: a line alone, within its operation (its pid, its
// script's): an upload's, its fields from the release's record in <dir>; a switch's; a failed
// prune's; a role's; services left down; a sync's mark written; what a destroy cut off left moved
// aside removed; a level left with no environment removed or emptied (its env the level's,
// <project>/[<instance>/], its changed what it held, activity.LeftoverEnv, LeftoverImages); the
// server back from a reboot (its pid the reboot's act's); a lock wait given up (--lock <name>
// [--held <words>] [--asked <what>], gaveUpLine).
func activityNote(args []string) int {
	words, opts, code := activityArgs("note", args, 1, "env", "pid", "release", "release-dir", "exit", "role", "down", "mark", "parent", "changed", "lock", "held", "asked")
	if code >= 0 {
		return code
	}
	if words[0] == activity.KindLockGaveUp {
		l, ok := gaveUpLine(opts["env"], opts["lock"], opts["held"], opts["asked"])
		if !ok {
			return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " note " + words[0], Word: opts["lock"], Usage: activityWriteUsage})
		}
		if pid := activityPid(opts["pid"]); pid != 0 {
			l.Pid = pid
		}
		activityLog().Append(activity.Formed(l))
		return 0
	}
	switch words[0] {
	case activity.KindUpload, activity.KindSwitch, activity.KindPrune, activity.KindRole, activity.KindLeftDown, activity.KindMarked,
		activity.KindMovedRemoved, activity.KindLeftoverRemoved, activity.KindLeftoverEmptied, activity.KindRebooted:
	default:
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " note", Word: words[0], Usage: activityWriteUsage})
	}
	l := activityLine(words[0], activity.PhaseNote)
	l.Env, l.Release, l.Role, l.Down, l.Mark = opts["env"], opts["release"], opts["role"], strings.Fields(opts["down"]), opts["mark"]
	setSides(&l, opts["parent"], "")
	l.SetChanged(strings.Fields(opts["changed"]))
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
	activityLog().Append(activity.Formed(l))
	return 0
}

// activityOneLine is --activity-write line <kind> --env <env> --pid <pid> [--result <result>]
// [--exit <code>] [--parent <address>] [--changed <names>] [--same <names>] [--what <what>
// --child <address> --shown] [--key-line --for <project>]: a line alone, its phase the
// registry's: an operation's one line (oneLines), an end with no start and no record, for an
// operation that cannot be cut halfway (an --inherit's write, a --vars edit, a key's edit, one mv
// under the lock), with its result; or a line of what devopsy ran or read that a script writes
// (scriptLines: a --shell-host's, a read of the variables files or of a parent's for its
// child), with none, through the counter. A --vars edit's and an --inherit's names are
// variables' names, a name that is none dropped, and a read's what one a script reads
// (scriptReads), else none. A key's edit (keyLines) takes --key-line: the authorized_keys lines
// on its stdin, one line written for each key sshd reads there (ParseAuthorizedKeys, an odd
// line's key included), its fingerprint, comment and restrict derived from the line (keyFields), never the session's word for them, and one for each odd
// line that holds no key, by its id, a project user's by its project (setFor).
func activityOneLine(args []string) int {
	words, opts, code := activityArgs("line", args, 1, "env", "pid", "result", "exit", "parent", "changed", "same", "what", "child", "shown", "key-line", "for")
	if code >= 0 {
		return code
	}
	k, ok := activity.KindOf(words[0])
	keys := slices.Contains(keyLines, k.Name)
	switch {
	case ok && keys != (opts["key-line"] != ""):
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " line " + words[0], Word: "--key-line", Usage: activityWriteUsage})
	case ok && slices.Contains(oneLines, k.Name) && validResult(opts["result"]):
	case ok && slices.Contains(scriptLines, k.Name) && opts["result"] == "":
	default:
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " line", Word: words[0], Usage: activityWriteUsage})
	}
	l := activityLine(k.Name, k.Phase)
	l.Env, l.Result = opts["env"], opts["result"]
	setSides(&l, opts["parent"], opts["child"])
	if slices.Contains(varLines, k.Name) {
		l.SetChanged(varNames(opts["changed"]))
		l.SetSame(varNames(opts["same"]))
	}
	if k.Name == activity.KindRead {
		if slices.Contains(scriptReads, opts["what"]) {
			l.What = opts["what"]
		}
		l.Shown = opts["shown"] != ""
	}
	if pid := activityPid(opts["pid"]); pid != 0 {
		l.Pid = pid
	}
	if e, err := strconv.Atoi(opts["exit"]); err == nil && opts["result"] != "" && opts["result"] != activity.ResultOK {
		l.Exit = &e
	}
	l = activity.Formed(l)
	g := activityLog()
	if !keys {
		g.AppendCounted(l)
		return 0
	}
	setFor(&l, opts["for"])
	// Read whole, as the listing reads a file: sshd reads a line of any length.
	data, _ := io.ReadAll(os.Stdin)
	read, odd := remote.ParseAuthorizedKeys(string(data))
	var ids []string
	for _, o := range odd {
		if o.Key != nil {
			read = append(read, *o.Key)
		} else {
			ids = append(ids, o.ID)
		}
	}
	for _, key := range read {
		kl := l
		keyFields(&kl, key)
		g.AppendCounted(kl)
	}
	for _, id := range ids {
		kl := l
		kl.KeysLine = id
		g.AppendCounted(kl)
	}
	return 0
}

// oneLines are the operations of one line a script writes (activityOneLine): an --inherit's
// write and a --vars edit (varLines), a key authorized or removed (keyLines).
var (
	varLines = []string{activity.KindInherit, activity.KindVarsSet, activity.KindVarsUnset}
	keyLines = []string{activity.KindSSHKeyAdded, activity.KindSSHKeyRemoved}
	oneLines = slices.Concat(varLines, keyLines)
)

// keyFields fills l's key from k, as the server wrote it: its fingerprint (as ssh-keygen -l
// prints it), its comment cut to activity.MaxComment bytes on a character's edge, whether its
// options hold restrict; no other option, since a command= or a from= is a value.
func keyFields(l *activity.Line, k remote.AuthorizedKey) {
	l.Key, _ = k.Fingerprint()
	l.Comment, l.Restricted = cutText(k.Comment, activity.MaxComment), k.Restricted()
}

// cutText is s cut to n bytes at most, on a character's edge.
func cutText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// gaveUpLine is a lock-gave-up note on env, a script's (activityNote) or Go's (noteGaveUp): the
// lock by its name, false for one that is none (activity.Locks), the wait's words for what held
// it cut to activity.MaxHeld, what asked only where it reads as a kind, a flag or a verb within
// its cap (activity.Forms), never an argument.
func gaveUpLine(env, lock, held, asked string) (activity.Line, bool) {
	if !slices.Contains(activity.Locks, lock) {
		return activity.Line{}, false
	}
	l := activityLine(activity.KindLockGaveUp, activity.PhaseNote)
	l.Env, l.Lock, l.Held = env, lock, cutText(held, activity.MaxHeld)
	if activity.Fits("asked", asked) {
		l.Asked = asked
	}
	return l, true
}

// setFor fills l's for, the project a project user is of, only where it reads as a project's
// name (remote.ValidName), and its project's id where the server keeps one (readProjectID):
// a fact read here, never made.
func setFor(l *activity.Line, project string) {
	if !remote.ValidName(project) {
		return
	}
	l.For = project
	if id, ok, err := readProjectID(door.ProjectIDFileOf(remote.DoorDir(), project)); err == nil && ok {
		l.Project = id
	}
}

// varNames are the variables' names in s, space-separated, a word that is none dropped.
func varNames(s string) []string {
	var names []string
	for _, n := range strings.Fields(s) {
		if remote.VarNameRe.MatchString(n) {
			names = append(names, n)
		}
	}
	return names
}

// scriptLines are the kinds of what devopsy ran or read that a script writes, as one line with
// no result: a --shell-host's, the one way in that runs no devopsy after it, and a read a
// script makes itself (scriptReads).
var scriptLines = []string{activity.KindShellHost, activity.KindRead}

// scriptReads are the reads a script writes: the variables files (--vars list and get), a
// parent's variables for its child's inherit.
var scriptReads = []string{activity.ReadVars, activity.ReadInherit}

// activitySweep is --activity-write sweep <base> [--self <record>], run by whatever takes an
// environment's release lock exclusively, once it holds it, on its base (sweepHeld), its own
// record, the script's of that name ("" for a script with none), left alone; then on the
// destroys' records of the environment at base, beside server.yaml (sweepDestroys). A destroy
// finding no environment to lock runs it too, on the base it would have locked; a level's base
// runs none (ActivitySweep).
func activitySweep(args []string) int {
	words, opts, code := activityArgs("sweep", args, 1, "self")
	if code >= 0 {
		return code
	}
	sweepHeld(words[0], opts["self"], false, "")
	sweepDestroys(words[0], opts["self"])
	// The server's own records, and a past hour's counts, written where nothing counted came
	// since.
	sweepServer(false)
	return 0
}

// activityRecords is --activity-write records --env <env>: the directory of the environment's
// destroys' records, beside server.yaml (destroyRecords), made, printed on stdout, the one word
// of the writer's that prints; nothing where this server writes no log. A destroy keeps its record
// there since it removes the environment's directory with whatever is in it.
func activityRecords(args []string) int {
	_, opts, code := activityArgs("records", args, 0, "env", "pid")
	if code >= 0 {
		return code
	}
	dir := destroyRecords(opts["env"])
	if dir == "" {
		return usage(nil, cli.UsageError{Flag: remote.ActivityWriteFlag + " records --env", Word: opts["env"], Usage: activityWriteUsage})
	}
	if !activityLog().On() {
		return 0
	}
	// A directory of its own, never a link another user left: the records go nowhere else.
	os.MkdirAll(filepath.Dir(dir), 0o700)
	os.Mkdir(dir, 0o700)
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return 0
	}
	// The destroy's own record, under its .new name, made here with the directory: the directory
	// holds it from the start, so no rmdir (another destroy's end, a sweep that emptied it) takes
	// the directory away before the destroy's start, which fills and locks it (act_start).
	if pid := activityPid(opts["pid"]); pid != 0 {
		f, err := os.OpenFile(filepath.Join(dir, activity.RecordName(activity.KindDestroy, pid))+activity.NewSuffix, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			return 0
		}
		f.Close()
	}
	fmt.Println(dir)
	return 0
}

// destroyRecordsDir is the directory beside server.yaml that holds a directory of records per
// environment a destroy runs on, "" with no home for it.
const destroyRecordsDir = "activity"

// destroyRecordsRoot is that directory's path, "" with no home for it.
func destroyRecordsRoot() string {
	if c := remote.UserConfigFile(); c != "" {
		return filepath.Join(filepath.Dir(c), destroyRecordsDir)
	}
	return ""
}

// destroyRecords is where the destroys of env (its directory form, two or three names a compose
// name holds) keep their records: <project>.[<instance>.]<environment> under destroyRecordsRoot,
// "" for an env of another form, or with no home.
func destroyRecords(env string) string {
	parts := strings.Split(env, "/")
	if len(parts) < 2 || len(parts) > 3 {
		return ""
	}
	for _, p := range parts {
		if !uids.NameRe.MatchString(p) {
			return ""
		}
	}
	root := destroyRecordsRoot()
	if root == "" {
		return ""
	}
	return filepath.Join(root, remote.DestroysName(env))
}

// sweepDestroys sweeps the destroys' records of the environment at base, found from base alone
// (envPathOf, destroyRecords), never from a script's target: what a destroy left is read against
// the one directory it removes. A directory the sweep emptied by ending its last record goes,
// as a destroy's own end removes it (act_post_end).
func sweepDestroys(base, self string) {
	dir := destroyRecords(envPathOf(base))
	if dir == "" {
		return
	}
	if sweepHeld(dir, self, false, base) {
		_ = os.Remove(dir)
	}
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
// (its .tmp, which words its cut) is settled by the snapshot lock's holder alone. A destroy's
// records, beside server.yaml, are of the environment at of (destroyAt), "" for records in base.
// It says whether it ended any record.
func sweepHeld(base, self string, snapshots bool, of string) (ended bool) {
	var state *envState
	g := activityLog()
	for path, r := range activity.Records(base) {
		// By name alone: the script's record may be in either directory it sweeps.
		if self != "" && (filepath.Base(path) == filepath.Base(self) || filepath.Base(path) == filepath.Base(self)+activity.NewSuffix) {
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
		if k, _ := activity.KindOf(r.Kind); k.RecordCut {
			// Beside server.yaml, a destroy's environment perhaps gone, the server's in none: worded
			// from the record alone, a destroy's place by its own progress.
			at := ""
			if r.Kind == activity.KindDestroy {
				start, _ := activity.ReadRecord(path)
				at = destroyAt(of, r.Pid, start.At)
			}
			g.End(path, time.Now(), func(l *activity.Line) { l.Result, l.At, l.Took = activity.ResultCut, at, nil })
			f.Close()
			ended = true
			continue
		}
		if state == nil {
			// Read once, at the first record to end: the lock is the caller's, and nothing that
			// changes the state runs meanwhile.
			st := sweepState(base)
			state = &st
		}
		start, _ := activity.ReadRecord(path)
		at, prev, mark := sweptAt(base, activity.RecordID(r.Kind, r.Pid), start, *state)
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
		ended = true
	}
	return ended
}

// destroyAt is where a destroy run by pid on the environment at base was cut off, by its own
// progress, its record's at (at): set at each step that changes what is there, never read from
// the directory, which a release may have made again since. Its at removing is moved aside when
// its own move (removeBase's base.rm.<pid>, its script's pid) is still there, which the next
// destroy there removes (removeMoved), the one place read from the disk. No at is before its
// gate, nothing changed.
func destroyAt(base string, pid int, at string) string {
	switch at {
	case "":
		return activity.AtBefore
	case activity.AtRemoving:
		if base != "" && fileExists(base+".rm."+strconv.Itoa(pid)) {
			return activity.AtMovedAside
		}
	}
	return at
}

// destroyPlace is whether at is a place a destroy sets in its record as it goes (act_set at).
func destroyPlace(at string) bool {
	return at == activity.AtDestroying || at == activity.AtRemoving || at == activity.AtRemoved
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
	st, _ := readSweepState(base)
	return st
}

// readSweepState is sweepState with the read's error, for a caller that must not take a state
// not read for one with nothing cut.
func readSweepState(base string) (envState, error) {
	cmd := exec.Command("sh", "-c", remote.SweepState)
	cmd.Env = append(os.Environ(), "base="+base)
	out, err := cmd.Output()
	if err != nil {
		return envState{}, fmt.Errorf("%s was not read: %w", base, err)
	}
	return parseStatus(string(out)), nil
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

// sweptAt is where an operation's record start, id by its name (activity.RecordID), was cut
// off, read from state, what --status
// reads of the environment (remote.CutLines, with its current release): an activation past its
// switch by the cut activation of its release (an activation's kind, never a sync's holder's
// mark on the same release), in the restart after it, once live, its release
// current with no activating mark (past its complete), or taken down, a first release marked
// and failed with nothing current; else, an activation or a --no-code restore,
// with its data left incomplete (a mark it left, ownMark), with what it stopped left down (the
// stop lines naming id, or a release snapshot's lines), or,
// an activation, before its switch with nothing changed. A sync's holder: a reset in its wipe,
// its data left incomplete (its mark, or its files no holder settled, by its op), what it stopped
// itself left down (its own lines, by its op, the sync's id), mark or not, the mark's code then
// with it (mark), past its copy before that (its id the last sync's that completed, a sync's
// activating mark on current: its run step may not have run), else before anything was copied; a push or an export, with what it
// stopped left down (the stop lines naming id), else before. None for another kind, or a --no-code restore that left
// neither (its kind's own cut words).
func sweptAt(base, id string, start activity.Line, state envState) (at, prev, mark string) {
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
		// Past its copy only while a sync's mark on current says its run step may not have run:
		// a holder clears it once its run step went through, and what it left down then is its
		// own lines'.
		case start.Op != "" && state.syncedID == start.Op && state.cut != nil && state.cut.BySync():
			return activity.AtCopied, "", ""
		case start.Op != "" && len(state.leftOwn[start.Op]) > 0:
			return stoppedUnder(state)
		}
		return activity.AtBefore, "", ""
	case activity.KindPush, activity.KindExport:
		// The parent's, or the environment an export reads: it changes no data there.
		if len(state.leftBy[id]) > 0 {
			return stoppedUnder(state)
		}
		return activity.AtBefore, "", ""
	case activity.KindImport:
		// Its own mark from its first write (markIncomplete: an import's, of its service, by its
		// op); else its own stops; else, its record knowing it wrote (At, set at its first write:
		// a data hook's own import inside its sync writes no mark), no place says more, its data
		// a mark's or its sync's to complete; else before its first write.
		switch m := state.mark; {
		case m.IsImport() && start.Op != "" && m.Op == start.Op && m.From == start.Service:
			return activity.AtData, "", ""
		case len(state.leftBy[id]) > 0:
			return stoppedUnder(state)
		case start.At == activity.AtData:
			return "", "", ""
		}
		return activity.AtBefore, "", ""
	case activity.KindRelease, activity.KindRollback, activity.KindRestore:
		if a := state.cut; a != nil && start.Release != "" {
			switch {
			case a.Kind == remote.ActivatingRestart && a.From == start.Release:
				return activity.AtRestart, a.ID, ""
			case a.Activation() && a.ID == start.Release:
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
	case len(state.leftBy[id]) > 0 || len(state.leftSnaps) > 0 && !takesLines(base, state.leftSnapID):
		// Stopped by an operation, never a take's lines; make lines are a finish's, which stopped
		// nothing.
		return stoppedUnder(state)
	case start.Kind == activity.KindRestoreData:
		return "", "", ""
	}
	return activity.AtBefore, "", ""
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

// goOp is a Go operation's activity (a push's): its record in its environment's directory, or
// the server's (serverRecords), made and locked by this process, the lock kept on a file it holds
// open for the operation's life (close-on-exec, as Go opens every file: no hook or container
// client it runs holds it), its phase, which a failure carries as its step, and whether it
// changed anything yet. One with no record (its start wrote nothing) ends nothing.
type goOp struct {
	// kind is its kind; it is in openOps until its end.
	kind    string
	record  string
	f       *os.File
	phase   string
	changed bool
	// downNoted is whether its left-down note is written (noteDown).
	downNoted bool
	// went is its Changed as it goes (changes), kept here too, record or none, so what it says
	// knows what its record says.
	went []string
}

// changes is f applied to op's Changed as it goes, in op (went) and in its record.
func (op *goOp) changes(f func([]string) []string) {
	op.went = f(op.went)
	went := slices.Clone(op.went)
	op.set(func(l *activity.Line) { l.Changed = went })
}

// startOp starts a Go operation of kind on the environment at base, from the release at
// projectDir (openOp): nothing outside a release (cli.InRelease: a laptop's devopsy writes no
// server's log), or for a base outside the release root. It stops services (opStopper).
func startOp(projectDir, base, kind string, set func(*activity.Line)) *goOp {
	env := ""
	if cli.InRelease(projectDir) {
		env = envPathOf(base)
	}
	return openOp(base, env, false, kind, set)
}

// startServerOp starts a Go operation of kind of the server's own, its record in serverRecords,
// swept first (sweepServer), with an empty env (openOp); it runs in no release and stops no
// service.
func startServerOp(kind string, set func(*activity.Line)) *goOp {
	dir := sweepServer(true)
	return openOp(dir, "", true, kind, set)
}

// openOp is the one start of a Go operation of kind, its record in dir, env its environment's
// directory form, "" for a server's (server) and none else, set filling its start's own fields:
// its record made under its new name (O_EXCL, 0600, its claims kept from other users as the log
// keeps them), locked, filled and renamed, then its start. One that is no server's stops services
// (opStopper). Nothing on a server writing no log. Called once its caller catches signals
// (interruptible), so none kills it between its record and its start.
func openOp(dir, env string, server bool, kind string, set func(*activity.Line)) *goOp {
	op := &goOp{kind: kind}
	if !server {
		opStopper = activity.RecordID(kind, os.Getpid())
	}
	openOpsMu.Lock()
	openOps = append(openOps, op)
	openOpsMu.Unlock()
	g := activityLog()
	if !g.On() || dir == "" || env == "" && !server {
		return op
	}
	record := filepath.Join(dir, activity.RecordName(kind, os.Getpid()))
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
	if activity.WriteRecord(made, activity.RecordOf(l)) != nil || os.Rename(made, record) != nil {
		f.Close()
		_ = os.Remove(made)
		return op
	}
	g.Append(l)
	op.record, op.f = record, f
	return op
}

// serverRecordsDir is the directory under destroyRecordsRoot that holds the server's own
// operations' records: no environment's name has no dot (remote.DestroysName).
const serverRecordsDir = "server"

// serverRecords is where the server's own operations keep their records (startServerOp), beside
// server.yaml, "" with no home for it.
func serverRecords() string {
	if root := destroyRecordsRoot(); root != "" {
		return filepath.Join(root, serverRecordsDir)
	}
	return ""
}

// sweepServer ends as cut each record of serverRecords whose operation is gone (sweepHeld), the
// counter's past hours written with it, where this server writes a log; with start, for an operation's,
// it makes that directory first (0700), else a sweep leaves none where there was none, which
// would keep the destroys' records' directory from going once empty: its directory, "" where
// there is none, or it is no directory of its own.
func sweepServer(start bool) string {
	g := activityLog()
	if !g.On() {
		return ""
	}
	// The counter's and the door's turns are the deploy user's to flush, a project user's lines
	// asked one by one.
	if g.Path != "" {
		defer g.Flush()
		defer flushDoorTurns(remote.DoorDir(), time.Now().Add(doorFlushSweep), "")
	}
	dir := serverRecords()
	if dir == "" {
		return ""
	}
	if start {
		_ = os.MkdirAll(filepath.Dir(dir), 0o700)
		_ = os.Mkdir(dir, 0o700)
	}
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return ""
	}
	sweepHeld(dir, "", false, "")
	return dir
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
// which a caller could set), or to that root's real path (a root reached through a link); else,
// for a base read from a real path (releasePlace), the environment under the root whose real
// path it is, a project or an environment moved to another disk and linked back (envBases, as
// the server's listing finds it); "" for a base that is none of them.
func envPathOf(base string) string {
	settings, err := remote.ReleaseSettings()
	if err != nil {
		return ""
	}
	base = filepath.Clean(base)
	roots := []string{filepath.Clean(settings.Root)}
	real, err := filepath.EvalSymlinks(settings.Root)
	if err == nil && real != roots[0] {
		roots = append(roots, real)
	}
	for _, root := range roots {
		if rel, ok := under(root, base); ok {
			return rel
		}
	}
	// Linked below the root: looked for only here, the cheaper ways having failed.
	projects, _ := envDirs(roots[0], roots[0])
	for _, p := range projects {
		bases, _ := envBases(roots[0], p)
		for _, b := range bases {
			if r, err := filepath.EvalSymlinks(b); err == nil && r == base {
				rel, _ := under(roots[0], b)
				return rel
			}
		}
	}
	return ""
}

// under is path relative to root, and whether it is below it.
func under(root, path string) (string, bool) {
	rel, err := filepath.Rel(root, path)
	return rel, err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../")
}

// end ends op with result, its step, the exit where it is not ok, the services it left down;
// at most once.
func (op *goOp) end(result, step string, exit int, down []string) {
	op.close()
	if op.f == nil {
		return
	}
	activityLog().End(op.record, time.Now(), func(l *activity.Line) {
		// At is where it got (an import's first write, set), a cut's place only.
		l.Result, l.Step, l.Down, l.At = result, step, down, ""
		if exit != 0 && result != activity.ResultOK {
			l.Exit = &exit
		}
	})
	op.f.Close()
	op.f = nil
}

// set fills fields known only once op runs into its record (a removal's ids removed, where an
// import got: At), so its end, whoever writes it, carries them, as a script's act_set does.
func (op *goOp) set(f func(*activity.Line)) {
	if op.f == nil {
		return
	}
	updateRecord(op.record, f)
}

// updateRecord changes the fields of the record at path, its last line, by f, in a line of its
// own: nothing for a record taken already, whose end is being written or was.
func updateRecord(path string, f func(*activity.Line)) {
	if l, ok := activity.ReadRecord(path); ok {
		f(&l)
		_ = activity.WriteRecord(path, l)
	}
}

// scriptRecord is the record of the script this devopsy runs in (scriptOp), when it is an
// operation of kind in base, "" otherwise.
func scriptRecord(base, kind string) string {
	r, ok := scriptOp()
	if !ok || r.Kind != kind {
		return ""
	}
	return filepath.Join(base, activity.RecordName(kind, r.Pid))
}

// scriptPid puts on a note this devopsy writes the pid of the script it runs in (scriptOp), as a
// script's own notes carry.
func scriptPid(l *activity.Line) {
	if r, ok := scriptOp(); ok {
		l.Pid = r.Pid
	}
}

// abandon lets op's record go with no end, as a kill would, for a test's cut: the next sweep
// ends it as cut.
func (op *goOp) abandon() {
	op.close()
	if op.f != nil {
		op.f.Close()
		op.f = nil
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
	if !g.On() || env == "" {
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
