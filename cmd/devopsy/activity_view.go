package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/layout"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"golang.org/x/term"
)

// defaultActivityAge is how far back --activity reads without --since.
const defaultActivityAge = "1d"

// parseActivityArgs reads --activity's arguments: the age (a day by default), --follow and how
// it prints (reportArgs), a usage error's exit when they do not read (-1 else).
func parseActivityArgs(t *remote.Target, args []string) (since string, follow bool, mode reportMode, code int) {
	since = defaultActivityAge
	mode, code = reportArgs(t, "--activity", args, os.Stdout, func(word string, rest []string) (int, int) {
		switch word {
		case "--follow":
			follow = true
			return 1, -1
		case "--since":
		default:
			return 0, -1
		}
		if len(rest) == 0 {
			return 0, usage(t, cli.UsageError{Flag: "--activity --since", Needs: "<age>"})
		}
		if _, err := remote.ParseAge(rest[0]); err != nil {
			return 0, usage(t, cli.UsageError{Flag: "--activity --since", Word: rest[0], Details: []string{"it takes " + err.Error()}})
		}
		since = rest[0]
		return 2, -1
	})
	return since, follow, mode, code
}

// runActivity implements [@<server>|@<target>] --activity [--since <age>] [--follow] [--json]:
// the server's activity log since age (a day by default), its rotated files read where age
// reaches them, and its operations still open, by the server's --activity-read, an operation a
// row (activityGrid). With an environment's address, that environment's lines; with none, the
// log of the server it runs on. --follow then prints each line written, a row each as it comes,
// until interrupted. --json prints the lines as they are, on stdout, quoted at a terminal as
// every line devopsy prints (report.Copyable).
func runActivity(t *remote.Target, args []string) int {
	since, follow, mode, code := parseActivityArgs(t, args)
	if code >= 0 {
		return code
	}
	env := ""
	if t != nil && t.Name != "" {
		env = t.Path
	}
	v := &activityViewer{mode: mode, env: env, since: since, follow: follow, t: t}
	if t == nil {
		if refusedOffLinux("--activity", "the log of the Linux server it runs on") {
			return 1
		}
		if follow && asProjectUser() {
			return followRefused()
		}
		shown, rest, pos, code := activitySnapshot(since)
		if code >= 0 {
			return code
		}
		v.lines(shown)
		if !follow {
			return 0
		}
		for _, e := range rest {
			v.line(e)
		}
		ctx, stop := interruptible()
		defer stop()
		if err := activity.Follow(ctx, deployUserHost().path(activity.Path), pos, time.Second, v.line); err != nil {
			return failErr(err)
		}
		return 0
	}
	if err := remote.InstanceMissing(t); err != nil {
		return failErr(err)
	}
	call := remote.Call{Target: t, Script: remote.ActivityScript(t, since, follow), Stdin: bytes.NewReader(nil)}
	if !follow {
		var out bytes.Buffer
		call.Stdout = &out
		code, err := call.Run(context.Background())
		if err != nil {
			return failErr(err)
		}
		if code != 0 {
			return code
		}
		v.lines(activityEntries(out.String()))
		return 0
	}
	// Following: the server's lines as they come, its stdin a pipe kept open with a heartbeat,
	// so the server's reader ends with the session; the first ones, up to the open operations'
	// (the last of them, or none), as one view.
	r, w, err := os.Pipe()
	if err != nil {
		return failErr(err)
	}
	defer r.Close()
	defer w.Close()
	defer heartbeat(w)()
	// Its stdout, the session's result: no line of it is proven.
	lw := &lineWriter{line: func(l string, _ bool) { v.streamed(l) }}
	call.Stdin, call.Stdout, call.Heartbeat = r, lw, true
	code, err = call.Run(context.Background())
	lw.Flush()
	if err != nil {
		return failErr(err)
	}
	return code
}

// activityViewer prints what --activity reads: the lines read first as one view (lines), each
// one after as a row of its own (line), as --json or a grid.
type activityViewer struct {
	mode   reportMode
	env    string // an environment's directory form, its lines alone; "" for all
	since  string
	follow bool
	t      *remote.Target
	// What a following session sent before its first line written after the read: the read's
	// lines and the open operations'.
	first  []activity.Entry
	widths *layout.Widths
	shown  bool
}

// lines prints es, the lines read and the open operations', as one view.
func (v *activityViewer) lines(es []activity.Entry) {
	if v.env != "" {
		es = envLines(es, v.env)
	}
	v.shown = true
	if v.mode == jsonReport {
		for _, e := range es {
			v.printRaw(e)
		}
		return
	}
	if len(es) == 0 {
		if !v.follow {
			report.Info("no activity in the log since " + v.since + " ago")
		}
		return
	}
	g := activityGrid(es, time.Local, v.mode == boxedReport)
	g.MaxWidth = terminalWidth(os.Stdout)
	v.widths = g.Widths
	fmt.Print(g.String())
	activityHints(v.t, es)
}

// line prints one line written after the view, a row of its own in the view's columns.
func (v *activityViewer) line(e activity.Entry) {
	if v.env != "" && (!e.Parsed || !onEnv(e.Line, v.env)) {
		return
	}
	if v.mode == jsonReport {
		v.printRaw(e)
		return
	}
	header := v.widths == nil
	if header {
		v.widths = layout.NewWidths()
	}
	g := lineGrid(e, time.Local, v.mode == boxedReport, v.widths, header)
	g.MaxWidth = terminalWidth(os.Stdout)
	fmt.Print(g.String())
}

// streamed takes a following session's lines: the read's and the open operations' gathered,
// then shown as one view at the first line that is neither (the reader prints the open ones
// right after the read, and its next only once written), every one after shown as it comes.
func (v *activityViewer) streamed(raw string) {
	if strings.TrimSpace(raw) == "" {
		return
	}
	e := activity.Parse(raw)
	if !v.shown {
		if raw != activityReadEnd {
			v.first = append(v.first, e)
			return
		}
		v.lines(v.first)
		return
	}
	v.line(e)
}

// printRaw prints e's bytes, quoted at a terminal, a line that does not parse as an object of
// the reader's own holding them (activity.UnparsedLine): every line --json prints parses, so a
// consumer that parses each one never stops at a line cut short.
func (v *activityViewer) printRaw(e activity.Entry) {
	raw := e.Raw
	if !e.Parsed {
		raw = activity.UnparsedLine(raw)
	}
	if term.IsTerminal(int(os.Stdout.Fd())) {
		fmt.Println(report.Copyable(raw))
	} else {
		fmt.Println(raw)
	}
}

// activityReadEnd is the line --activity-read --follow prints once it printed what it read and
// the open operations: what comes after it was written since. Never a line of the log (no JSON).
const activityReadEnd = "--"

// runActivityRead implements the hidden --activity-read <age> [--follow]: the activity log of
// the server it runs on since age, its lines as they are on stdout, what it could not read said,
// then a line per operation still open (openRecords). With --follow, then activityReadEnd and
// every line written after, until its session ends (its stdin, remote.SyncWatchEnv) or it is
// interrupted.
func runActivityRead(args []string) int {
	use := remote.ActivityReadFlag + " <age> [--follow]"
	follow := len(args) == 2 && args[1] == "--follow"
	if len(args) == 0 || len(args) > 2 || len(args) == 2 && !follow {
		return usage(nil, cli.UsageError{Flag: remote.ActivityReadFlag, Needs: "<age>", Usage: use})
	}
	if _, err := remote.ParseAge(args[0]); err != nil {
		return usage(nil, cli.UsageError{Flag: remote.ActivityReadFlag, Word: args[0], Usage: use})
	}
	if follow && asProjectUser() {
		return followRefused()
	}
	shown, rest, pos, code := activitySnapshot(args[0])
	if code >= 0 {
		return code
	}
	for _, e := range shown {
		fmt.Println(e.Raw)
	}
	if !follow {
		return 0
	}
	fmt.Println(activityReadEnd)
	for _, e := range rest {
		fmt.Println(e.Raw)
	}
	ctx, stop := interruptible()
	defer stop()
	if os.Getenv(remote.SyncWatchEnv) != "" {
		ctx = watchSession(ctx)
	}
	if err := activity.Follow(ctx, deployUserHost().path(activity.Path), pos, time.Second, func(e activity.Entry) { fmt.Println(e.Raw) }); err != nil {
		return failErr(err)
	}
	return 0
}

// activitySnapshot is what --activity shows of this server's log since age (readActivity), its
// operations still open after its lines (openRecords), then its counts not yet written
// (activity.PendingLines, and the project users' activity.DoorPendingLines), read so that no operation shows "no end
// written" by a race with its writers: the log, then the records, then the log's rest (ReadOn),
// of which only the ends of starts read and not ended, or of records listed, are shown. A record is in place before its
// start is written, and its taken name until its end is (Log.End), so a start read has its
// record listed or its end in the rest. The rest's other lines, and where it ended, are Follow's;
// a read with no follow leaves them to the next. An exit code (>= 0) where it reads none.
func activitySnapshot(age string) (shown, rest []activity.Entry, pos activity.Position, code int) {
	if asProjectUser() {
		shown, code := ownActivitySnapshot(age)
		return shown, nil, pos, code
	}
	r, code := readActivity(age)
	if code >= 0 {
		return nil, nil, pos, code
	}
	open := append(openRecords(), claimedRecords(r.Entries)...)
	more, pos, err := activity.ReadOn(deployUserHost().path(activity.Path), r.Live)
	if err != nil {
		more, pos = nil, r.Live
	}
	unended := map[opKey]bool{}
	for _, e := range r.Entries {
		switch {
		case !e.Parsed:
		case e.Line.Phase == activity.PhaseStart:
			unended[keyOf(e.Line)] = true
		case e.Line.Phase == activity.PhaseEnd:
			delete(unended, keyOf(e.Line))
		}
	}
	// An open record's operation is unended too, its start read or older than age.
	for _, e := range open {
		unended[keyOf(e.Line)] = true
	}
	shown = r.Entries
	ended := map[opKey]bool{}
	for _, e := range more {
		if e.Parsed && e.Line.Phase == activity.PhaseEnd && unended[keyOf(e.Line)] {
			shown, ended[keyOf(e.Line)] = append(shown, e), true
			continue
		}
		rest = append(rest, e)
	}
	// A record listed before its end was written is no longer open: shown once, by its end, in
	// --json as in the grid.
	for _, e := range open {
		if !ended[keyOf(e.Line)] {
			shown = append(shown, e)
		}
	}
	// Then the counts not yet written, the running hour's among them, read with no lock.
	pending := activity.PendingLines(activityLog().Counts)
	if d := remote.DoorDir(); d != "" {
		// The project users' too, from their states (activity.DoorPendingLines).
		var owners map[string]activity.DoorOwner
		if config, err := remote.ServerDoor(); err == nil {
			owners, _ = doorOwners(config, d)
		}
		pending = append(pending, activity.DoorPendingLines(filepath.Join(d, "activity"), ownersOf(owners), append(r.Entries, more...))...)
	}
	for _, p := range pending {
		shown = append(shown, activity.Parse(activity.PendingLine(p)))
	}
	return shown, rest, pos, -1
}

// openRecords are the operations open in the deploy user's environments (deployEnvBases), its
// destroys' (destroyRecords) and the server's own (serverRecords), each a directory under
// destroyRecordsRoot beside server.yaml, each as the reader prints it
// (activity.OpenLine): running while its record's lock is held, cut once it is free (its
// operation killed, the next lock-taker's sweep to end it), a taken one included (its end being
// written); a new one is none. A project user's are its own to read (claimedRecords).
func openRecords() []activity.Entry {
	settings, err := remote.ReleaseSettings()
	if err != nil {
		return nil
	}
	bases, _ := deployEnvBases(settings.Root)
	var es []activity.Entry
	for _, line := range recordsOf(bases, 0) {
		es = append(es, activity.Parse(line))
	}
	return es
}

// recordsOf are the operations open under bases (environments' bases) and in this user's
// destroys' records (destroyRecordsRoot), each as the reader prints it (activity.OpenLine), max
// at most (none for 0): openRecords' and a project user's read for the admin (ownOpenRecords).
func recordsOf(bases []string, max int) []string {
	if root := destroyRecordsRoot(); root != "" {
		dirs, _ := filepath.Glob(filepath.Join(root, "*"))
		bases = append(slices.Clip(bases), dirs...)
	}
	var lines []string
	for _, base := range bases {
		recs := activity.Records(base)
		for _, path := range slices.Sorted(maps.Keys(recs)) {
			// A taken one is still open: its end is being written, or its taker died.
			if recs[path].New {
				continue
			}
			if start, state, ok := activity.OpenRecord(path); ok {
				lines = append(lines, activity.OpenLine(state, start))
				if len(lines) == max {
					return lines
				}
			}
		}
	}
	return lines
}

// readActivity reads this server's activity log since age (ParseAge's form, read already),
// saying the rotated files it could not read, where its live file's read ended with them; an exit
// code (>= 0) where it reads none: on a server with no log. A project user's read is the door's
// (ownActivitySnapshot).
func readActivity(age string) (activity.Read, int) {
	d, _ := remote.ParseAge(age)
	r, err := activity.ReadSince(deployUserHost().path(activity.Path), time.Now().Add(-d))
	if errors.Is(err, fs.ErrNotExist) {
		report.Default().Say(report.ErrorLevel, "this server has no activity log ("+activity.Path+")", nil,
			setupFix(report.Fix, sessionServer(), "run the server's setup, which makes it:"))
		return activity.Read{}, 1
	}
	if err != nil {
		return activity.Read{}, failErr(err)
	}
	if len(r.Unread) > 0 {
		detail := "move a damaged file out of " + filepath.Dir(activity.Path) + "/; the next rotation puts back an owner or mode changed by hand"
		if admMayBeWhy(filepath.Dir(deployUserHost().path(activity.Path)), r.Unread) {
			detail = "this session is not in the " + setup.AdmGroup + " group, which reads them: --server-setup adds the deploy user to " + setup.AdmGroup + ", and its next login is in it"
		}
		report.Warn("these rotated files of the activity log could not be read, their lines left out: "+strings.Join(r.Unread, ", "), detail)
	}
	if r.Unlisted != "" {
		report.Default().Say(report.WarnLevel, "the activity log's directory could not be listed, the lines of its rotated files left out: "+r.Unlisted,
			[]string{"the deploy user lists the directory through the directory's group, which is the deploy user's own"},
			setupFix(report.Fix, sessionServer(), "run the server's setup, which puts back the directory's owner, group and mode:"))
	}
	return r, -1
}

// admMayBeWhy says whether the adm group can be why this process could not read one of the
// rotated files unread, in dir: it is not in adm, and one of them is adm's to read (unreadBy). A
// file damaged, or whose owner or mode was changed by hand, is no matter of adm's.
func admMayBeWhy(dir string, unread []string) bool {
	g, err := user.LookupGroup(setup.AdmGroup)
	if err != nil {
		return false
	}
	adm, err := strconv.Atoi(g.Gid)
	if err != nil {
		return false
	}
	groups, _ := os.Getgroups()
	return unreadBy(adm, append(groups, os.Getegid()), dir, unread)
}

// unreadBy says whether one of the files unread in dir is one group adm reads (its group, its
// group's read bit) and groups, a process's, do not hold adm.
func unreadBy(adm int, groups []int, dir string, unread []string) bool {
	if slices.Contains(groups, adm) {
		return false
	}
	for _, name := range unread {
		info, err := os.Stat(filepath.Join(dir, filepath.Base(name)))
		if err != nil {
			continue
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Gid) == adm && info.Mode().Perm()&0o040 != 0 {
			return true
		}
	}
	return false
}

// activityEntries are the lines the server printed (--activity-read), each as --activity
// reads them.
func activityEntries(out string) []activity.Entry {
	var es []activity.Entry
	for _, raw := range strings.Split(out, "\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		es = append(es, activity.Parse(raw))
	}
	return es
}

// envLines are the lines of es about the environment whose directory form is env (onEnv).
func envLines(es []activity.Entry, env string) []activity.Entry {
	var out []activity.Entry
	for _, e := range es {
		if e.Parsed && onEnv(e.Line, env) {
			out = append(out, e)
		}
	}
	return out
}

// onEnv says whether l is about the environment env: its own, or one of its levels' (a
// project's, <project>/, or an instance's, <project>/<instance>/, as a --vars-project or
// --vars-instance edit writes it), which change what the environment sees.
func onEnv(l activity.Line, env string) bool {
	return l.Env == env || strings.HasSuffix(l.Env, "/") && strings.HasPrefix(env, l.Env)
}

// activityGrid lays out es as --activity lists them, an operation a row (activityOps), oldest
// first: its time in loc, the environment (the server for its own lines), its kind, its result
// (running, cut or "no end written" for one with no end), how long it took, who claims to have
// run it (else the login) and its words; its notes under it, indented. A line that does not
// parse shows its text alone. Every cell is quoted as it shows (report.Copyable).
func activityGrid(es []activity.Entry, loc *time.Location, borders bool) *layout.Grid {
	g := newActivityGrid(borders, layout.NewWidths())
	for _, op := range activityOps(es) {
		g.Rows = append(g.Rows, layout.Row{Cells: layout.Cells(op.cells(loc)...)})
		for _, n := range op.notes {
			c := lineCells(n, loc)
			c[1], c[2] = "", "  "+c[2]
			g.Rows = append(g.Rows, layout.Row{Cells: layout.Cells(c...)})
		}
	}
	return g
}

// lineGrid is e alone as a row in widths' columns, under the header only with header (no view
// above it): a line --follow shows as it comes.
func lineGrid(e activity.Entry, loc *time.Location, borders bool, widths *layout.Widths, header bool) *layout.Grid {
	g := newActivityGrid(borders, widths)
	if !header {
		g.Rows = nil
	}
	g.Rows = append(g.Rows, layout.Row{Cells: layout.Cells(lineCells(e, loc)...)})
	return g
}

// newActivityGrid is --activity's grid with its header, laid out in widths.
func newActivityGrid(borders bool, widths *layout.Widths) *layout.Grid {
	g := &layout.Grid{Widths: widths}
	if borders {
		g.Border = layout.Box
	}
	g.Rows = append(g.Rows, layout.Row{Header: true, Cells: layout.Cells("TIME", "ENVIRONMENT", "KIND", "RESULT", "TOOK", "BY", "WHAT")})
	return g
}

// noEnd is an operation's result where its start has no end, no open record explaining it:
// its end lost (a writer killed as it wrote it, a line the log did not take).
const noEnd = "no end written"

// activityOp is one row of --activity: an operation's start and end, paired by their op, kind,
// environment and pid, or its open record's state where it has no end; a line alone (an end
// whose start is older than what was read, a note with no operation, one that does not parse);
// and its notes.
type activityOp struct {
	start, end *activity.Entry
	open       string
	notes      []activity.Entry
	// startAt and endAt are where its start and end are among the lines read, endAt -1 with
	// no end read: whether it is open where a note is (noteOwner).
	startAt, endAt int
}

// opKey pairs an operation's lines, only of one whose (whoseOf): a project user's never with
// another's, a former tenant's under the same login, or the deploy user's, a claim never with a
// fact, whatever op they carry.
type opKey struct {
	op, kind, env string
	whose         whose
	pid           int
}

func keyOf(l activity.Line) opKey { return opKey{l.Op, l.Kind, l.Env, whoseOf(l), l.Pid} }

// whose is whose a line is: the project user it is of (as), its tenant (project), and whether it
// is that user's claim or the door's fact; all empty for the deploy user's and the server's.
type whose struct {
	as, project string
	claim       bool
}

// whoseOf is l's whose. Its project names its writer only on a project user's line (its as, the
// door's and the claims'); on the deploy user's it names the line's subject, a project user an
// add gives an id while it runs (its end carrying the id, its start none), and is no whose.
func whoseOf(l activity.Line) whose {
	if l.As == "" {
		return whose{claim: l.Claim}
	}
	return whose{l.As, l.Project, l.Claim}
}

// sameWhose says whether a note n may be placed under an operation whose line is l: only one of
// the same whose, a claim never under a fact or another user's operation, whatever op it names.
func sameWhose(n, l activity.Line) bool { return whoseOf(n) == whoseOf(l) }

// activityOps are es as --activity's rows, in the order of their first line: a start with
// its end, or its open record's state (none for a record whose end the log holds, written
// after the record was listed); a note under the operation of its op (and environment)
// that has a start (noteOwner), else under a server's operation of its op open where it is
// (serverOwner), else under the nearest one-line end of its op and environment before it, else
// a row of its own (an upload whose release stopped before its start); each only under a line of
// its own whose (sameWhose).
func activityOps(es []activity.Entry) []*activityOp {
	open := map[opKey]*activityOp{} // a start, its end not yet seen
	started := map[string][]*activityOp{}
	waiting := map[opKey]*activityOp{} // where each start's end is
	for i := range es {
		e := &es[i]
		switch {
		case !e.Parsed || e.Open != "":
		case e.Line.Phase == activity.PhaseStart:
			op := &activityOp{start: e, startAt: i, endAt: -1}
			open[keyOf(e.Line)] = op
			waiting[keyOf(e.Line)] = op
			started[e.Line.Op] = append(started[e.Line.Op], op)
		case e.Line.Phase == activity.PhaseEnd:
			if op := waiting[keyOf(e.Line)]; op != nil {
				op.endAt = i
				delete(waiting, keyOf(e.Line))
			}
		}
	}
	// The one-line ends read so far, the nearest last, by op, environment and whose (sameWhose's
	// rule, kept by the key).
	type oneLineKey struct {
		op, env string
		whose   whose
	}
	oneLine := map[oneLineKey]*activityOp{}
	// Each row where its first line is.
	var rows []*activityOp
	placed := map[*activityOp]bool{}
	ended := map[opKey]bool{}
	for i := range es {
		e := &es[i]
		switch {
		case !e.Parsed:
			rows = append(rows, &activityOp{start: e})
		case e.Open != "":
			// Ended since its record was listed: the end stands.
			if ended[keyOf(e.Line)] {
				continue
			}
			if op := open[keyOf(e.Line)]; op != nil && op.end == nil {
				op.open = e.Open
				continue
			}
			// Its start older than what was read.
			op := &activityOp{start: e, open: e.Open}
			rows = append(rows, op)
		case e.Line.Phase == activity.PhaseStart:
			op := open[keyOf(e.Line)]
			if op != nil && op.start == e && !placed[op] {
				placed[op] = true
				rows = append(rows, op)
			}
		case e.Line.Phase == activity.PhaseEnd:
			ended[keyOf(e.Line)] = true
			if op := open[keyOf(e.Line)]; op != nil && op.end == nil {
				op.end = e
				delete(open, keyOf(e.Line))
				continue
			}
			row := &activityOp{end: e}
			rows = append(rows, row)
			if k, ok := activity.KindOf(e.Line.Kind); ok && k.Phase == activity.PhaseEnd {
				oneLine[oneLineKey{e.Line.Op, e.Line.Env, whoseOf(e.Line)}] = row
			}
		default:
			if rowAlone(*e) {
				rows = append(rows, &activityOp{start: e})
				continue
			}
			if op := noteOwner(started[e.Line.Op], *e, i); op != nil {
				op.notes = append(op.notes, *e)
				continue
			}
			if op := serverOwner(started[e.Line.Op], *e, i); op != nil {
				op.notes = append(op.notes, *e)
				continue
			}
			// A one-line end owns only the notes of its own process: an op may be a whole host
			// shell, each command typed there a process of its own.
			if op := oneLine[oneLineKey{e.Line.Op, e.Line.Env, whoseOf(e.Line)}]; op != nil && op.end.Line.Pid == e.Line.Pid && !openOnly(e.Line) {
				op.notes = append(op.notes, *e)
				continue
			}
			rows = append(rows, &activityOp{start: e})
		}
	}
	return rows
}

// openOnly says whether l is a note that belongs only to an operation open where it is (its
// kind's OpenOnly in the registry: a lock wait given up).
func openOnly(l activity.Line) bool {
	k, ok := activity.KindOf(l.Kind)
	return ok && k.OpenOnly
}

// rowAlone says whether e is always a row of its own, never under an operation of its op: a
// line of what devopsy ran (PhaseExec), which a host shell's or a project command's op shares
// with whatever else it ran; a line the door wrote (doorFact), whose op is its caller's word; a
// counted line (its kind's count key in the registry), which stands
// for every call of its key in its hour; and a count not yet written.
func rowAlone(e activity.Entry) bool {
	if e.Pending != "" || e.Line.Phase == activity.PhaseExec || doorFact(e.Line) {
		return true
	}
	k, ok := activity.KindOf(e.Line.Kind)
	return ok && k.CountKey != nil
}

// noteOwner is the operation among ops (one invocation's, by its op, each with a start) the note
// e, the i-th line read, belongs to: the first on its environment, and for an open-only note
// (openOnly) the first there open where it is, its start before it and its end after it or not
// read; else none. Only one of its whose (sameWhose).
func noteOwner(ops []*activityOp, e activity.Entry, i int) *activityOp {
	only := openOnly(e.Line)
	for _, op := range ops {
		if op.start.Line.Env != e.Line.Env || !sameWhose(e.Line, op.start.Line) {
			continue
		}
		if !only || op.startAt < i && (op.endAt < 0 || op.endAt > i) {
			return op
		}
	}
	return nil
}

// serverOwner is the server's operation among ops (one invocation's, by its op, each with a
// start) open where the note e at i is, its start before it and its end after it or not read,
// the first such of e's whose (sameWhose): one whose env is empty (--gc) owns the notes of its op
// on any environment it wrote while it ran (a release snapshot it pruned). Tried after
// noteOwner, whose rule stands.
func serverOwner(ops []*activityOp, e activity.Entry, i int) *activityOp {
	for _, op := range ops {
		if op.start.Line.Env == "" && sameWhose(e.Line, op.start.Line) && op.startAt < i && (op.endAt < 0 || op.endAt > i) {
			return op
		}
	}
	return nil
}

// cells are op's row: its start's time, place and kind, its end's result, took and words (a
// start's with no end, its result its open state or noEnd).
func (op *activityOp) cells(loc *time.Location) []string {
	first := op.start
	if first == nil {
		first = op.end
	}
	c := lineCells(*first, loc)
	switch {
	case op.end != nil && op.start != nil:
		end := lineCells(*op.end, loc)
		c[3], c[4], c[6] = end[3], end[4], end[6]
	case op.start != nil && op.start.Parsed && op.start.Line.Phase == activity.PhaseStart:
		c[3] = cmp.Or(op.open, noEnd)
	}
	return c
}

// lineCells are e's cells as a row of its own: its time in loc, the environment, its kind, its
// result (else its phase, or an open record's state), took, who and its words, a count's times
// in loc after them (activity.CountTimes), a claim's marked (claimedWords); a line that does
// not parse, its text alone.
func lineCells(e activity.Entry, loc *time.Location) []string {
	cells := make([]string, 7)
	if !e.Parsed {
		cells[6] = report.Copyable(e.Raw)
		return cells
	}
	l := e.Line
	if when, ok := l.When(); ok {
		cells[0] = when.In(loc).Format("2006-01-02 15:04:05")
	} else {
		cells[0] = l.T
	}
	cells[1] = cmp.Or(l.Env, projectLevel(l), "(server)")
	cells[2] = l.Kind
	cells[3] = l.Result
	if l.Phase != activity.PhaseEnd {
		cells[3] = cmp.Or(e.Open, e.Pending, l.Phase)
	}
	if l.Took != nil {
		cells[4] = report.Took(time.Duration(*l.Took) * time.Millisecond)
	}
	cells[5] = whoOf(l)
	// A count's times in loc too, its words saying the count alone.
	cells[6] = l.Msg + activity.CountTimes(l, loc)
	if e.Pending == activity.PendingSoFar {
		cells[6] += ", so far"
	}
	// A project user's devopsy's line says it is a claim, never a fact of the door's.
	if aClaim(l) {
		cells[6] = claimedWords + cells[6]
	}
	for i := range cells {
		cells[i] = report.Copyable(cells[i])
	}
	return cells
}

// claimedWords start a claim's words in the view: what a project user's devopsy says it did.
const claimedWords = "claimed: "

// aClaim says whether l is a project user's claim: claim set on any line but a not-written one,
// the door's own, whose claim says the lines it stands for were claims.
func aClaim(l activity.Line) bool { return l.Claim && l.Kind != activity.KindNotWritten }

// projectLevel is the place of a door's line of no environment that names its project (for): its
// project's level, <project>/, else none.
func projectLevel(l activity.Line) string {
	if l.As == "" || l.For == "" {
		return ""
	}
	return l.For + "/"
}

// doorFact says whether l is a line the door wrote for a project user: its as, and no claim.
func doorFact(l activity.Line) bool { return l.As != "" && !l.Claim }

// whoOf is who a line is of: a project user's (as) by its name, what it claimed of who runs it
// after it, marked as claimed, never in its place; else what the session claimed (by), else
// the login.
func whoOf(l activity.Line) string {
	switch {
	case l.As != "" && l.By != "":
		return l.As + " (claims " + l.By + ")"
	case l.As != "":
		return l.As
	}
	return cmp.Or(l.By, l.User)
}

// activityHints offers why the last release in es that did not go live cleanly failed, only
// where it is its environment's latest activation's end (a release, a rollback, a restore), none
// once a later one went through: by its log on the environment of t's address, else at the
// environment's address on the server, from its project's checkout (environmentAt).
// A claim is never one: it is what a project user's devopsy says, never the admin's failure.
func activityHints(t *remote.Target, es []activity.Entry) {
	latest := map[string]*activity.Line{}
	var order []string
	for i := range es {
		l := &es[i].Line
		if !es[i].Parsed || l.Phase != activity.PhaseEnd || l.Release == "" || l.Claim {
			continue
		}
		switch l.Kind {
		case activity.KindRelease, activity.KindRollback, activity.KindRestore:
			order = append(slices.DeleteFunc(order, func(env string) bool { return env == l.Env }), l.Env)
			latest[l.Env] = l
		}
	}
	var last *activity.Line
	for _, env := range order {
		if releaseFailed(latest[env].Result) {
			last = latest[env]
		}
	}
	if last == nil {
		return
	}
	what := last.Kind + " " + last.Release + " ended " + last.Result
	if t != nil && t.Name != "" {
		report.Say(report.InfoLevel, what, nil, remote.SeeHint(remote.HintAddress(t), "why", "--log "+last.Release))
		return
	}
	host := ""
	if t != nil {
		host = t.Host
	}
	project, _, _ := strings.Cut(last.Env, "/")
	report.Say(report.InfoLevel, what+" on "+last.Env, nil, report.Offer(report.Hint, "see why, in "+project+"'s checkout:", environmentAt(host, "", last.Env, "--log "+last.Release)))
}

// releaseFailed says whether an activation's result is one its log explains: it went wrong
// once it began, past a refusal or a cancel.
func releaseFailed(result string) bool {
	switch result {
	case activity.ResultFailed, activity.ResultLiveStepFailed, activity.ResultLiveServicesDown, activity.ResultRolledBack, activity.ResultRolledBackDown, activity.ResultNoneLive, activity.ResultCut:
		return true
	}
	return false
}

// followRefused refuses --activity --follow for a project user, before anything is asked: each
// follow would be a process of the deploy user's that never ends, behind the door's bounded
// reads.
func followRefused() int {
	report.Default().Say(report.ErrorLevel, "only the server's deploy user follows the activity log: nothing read", nil,
		report.Hint("to see the newest lines, run --activity without --follow, with --since to set how far back it reads"))
	return 1
}

// ownActivitySnapshot is a project user's --activity since age: the door's answer
// (readOwnActivity, its project's id, its lines and its counts not yet written), with its own
// open operations listed before and after it (openRecords, read as itself; ownShown); an exit
// code (>= 0) where it reads none.
func ownActivitySnapshot(age string) ([]activity.Entry, int) {
	before := openRecords()
	id, es, code := readOwnActivity(age)
	if code >= 0 {
		return nil, code
	}
	me := currentLogin()
	// The door's login, as the door's lines name it: the deploy user its sudo ran as.
	login, _ := deployUser()
	return ownShown(es, before, openRecords(), me.name, id, strconv.Itoa(me.uid), login), -1
}

// ownShown is what a project user's --activity shows: the door's answer es, its lines, then the
// open operations of who (its login, its uid uid) listed before and after it, all of them, each
// taken as the door takes a claim (claimedRecord) under id and login, the door's, its project's id as the door read
// it, the later listing's state kept and one whose end the answer holds dropped, then its
// counts not yet written.
func ownShown(es, before, after []activity.Entry, who, id, uid, login string) []activity.Entry {
	at := map[opKey]int{}
	var recs []activity.Entry
	for _, e := range slices.Concat(before, after) {
		e, ok := claimedRecord(e, who, door.ProjectOfUser(who), id, uid, login)
		if !ok {
			continue
		}
		if i, ok := at[keyOf(e.Line)]; ok {
			recs[i] = e
			continue
		}
		at[keyOf(e.Line)] = len(recs)
		recs = append(recs, e)
	}
	ended := map[opKey]bool{}
	var lines, pending []activity.Entry
	for _, e := range es {
		switch {
		case e.Pending != "":
			pending = append(pending, e)
			continue
		case e.Parsed && e.Line.Phase == activity.PhaseEnd:
			ended[keyOf(e.Line)] = true
		}
		lines = append(lines, e)
	}
	recs = slices.DeleteFunc(recs, func(e activity.Entry) bool { return ended[keyOf(e.Line)] })
	return slices.Concat(lines, recs, pending)
}

// readOwnActivity is a project user's read of the activity log since age, the door's
// (--door activity-read), one wait said as an ask's is (waitedFor): its project's id, the
// answer's first line, and its lines as --activity reads the log, the door's notices said as the
// door says them; an exit code (>= 0) where it reads none, the door's refusal said by the door,
// its time run out said here.
func readOwnActivity(age string) (string, []activity.Entry, int) {
	out, err := waitedFor("the server's activity log", activityReadAsk, false, func() ([]byte, error) {
		return doorAnswered(true, activityReadCap, activityReadAsk, doorActivityReadRequest, age)
	})
	var ee *exec.ExitError
	switch {
	case doorRefusedIt(err):
		return "", nil, 1
	case errors.As(err, &ee) && ee.ExitCode() == doorWaitRanOut:
		return "", nil, failErr(errors.New("the door ended its read of the activity log after " + boundWords(activityReadStop)))
	case err != nil:
		return "", nil, failErr(fmt.Errorf("the door gave no lines of the activity log: %w", err))
	}
	first, rest, _ := strings.Cut(string(out), "\n")
	id := ""
	if activity.Fits("project", first) {
		id = first
	}
	return id, activityEntries(rest), -1
}
