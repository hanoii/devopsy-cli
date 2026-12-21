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
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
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
// operations still open after its lines (openRecords), read so that no operation shows "no end
// written" by a race with its writers: the log, then the records, then the log's rest (ReadOn),
// of which only the ends of starts read and not ended, or of records listed, are shown. A record is in place before its
// start is written, and its taken name until its end is (Log.End), so a start read has its
// record listed or its end in the rest. The rest's other lines, and where it ended, are Follow's;
// a read with no follow leaves them to the next. An exit code (>= 0) where it reads none.
func activitySnapshot(age string) (shown, rest []activity.Entry, pos activity.Position, code int) {
	r, code := readActivity(deployUserHost(), age, asProjectUser())
	if code >= 0 {
		return nil, nil, pos, code
	}
	open := openRecords()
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
	return shown, rest, pos, -1
}

// openRecords are the operations open in the deploy user's environments (deployEnvBases), its
// destroys' (destroyRecords) and the server's own (serverRecords), each a directory under
// destroyRecordsRoot beside server.yaml, each as the reader prints it
// (activity.OpenLine): running while its record's lock is held, cut once it is free (its
// operation killed, the next lock-taker's sweep to end it), a taken one included (its end being
// written); a new one is none.
func openRecords() []activity.Entry {
	settings, err := remote.ReleaseSettings()
	if err != nil {
		return nil
	}
	bases, _ := deployEnvBases(settings.Root)
	var es []activity.Entry
	for _, line := range recordsOf(bases) {
		es = append(es, activity.Parse(line))
	}
	return es
}

// recordsOf are the operations open under bases (environments' bases) and in this user's
// destroys' records (destroyRecordsRoot), each as the reader prints it (activity.OpenLine).
func recordsOf(bases []string) []string {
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
			}
		}
	}
	return lines
}

// readActivity reads the activity log of h, this server, since age (ParseAge's form, read
// already), with the projects' files, saying the files it could not read, where its live file's
// read ended with them; an exit code (>= 0) where it reads none: for a project user (projectUser,
// asProjectUser), refused before anything is read, and on a server with no log.
func readActivity(h setupHost, age string, projectUser bool) (activity.Read, int) {
	if projectUser {
		report.Say(report.ErrorLevel, "only the server's admin reads the activity log: nothing read", []string{"ask the server's admin for this project's lines"})
		return activity.Read{}, 1
	}
	d, _ := remote.ParseAge(age)
	dir := h.path(activity.ProjectsDir)
	r, err := activity.ReadAll(h.path(activity.Path), dir, time.Now().Add(-d))
	if errors.Is(err, fs.ErrNotExist) {
		report.Default().Say(report.ErrorLevel, "this server has no activity log ("+activity.Path+")", nil,
			setupFix(report.Fix, sessionServer(), "run the server's setup, which makes it:"))
		return activity.Read{}, 1
	}
	if err != nil {
		return activity.Read{}, failErr(err)
	}
	// The projects' files said apart: the deploy user's own, which adm has nothing to do with.
	var projects []string
	r.Unread = slices.DeleteFunc(r.Unread, func(f string) bool {
		in := f == dir || strings.HasPrefix(f, dir+"/")
		if in {
			projects = append(projects, f)
		}
		return in
	})
	if len(projects) > 0 {
		report.Default().Say(report.WarnLevel, "these projects' activity files could not be read, their lines left out: "+strings.Join(projects, ", "),
			[]string{"the directory and each file in it must be the deploy user's alone"},
			setupFix(report.Fix, sessionServer(), "to give the directory back to the deploy user, run the server's setup:"),
			report.Fix("for a damaged file, move it out of "+activity.ProjectsDir+"/"))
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
	for _, op := range foldRuns(activityOps(es), loc) {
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
	// last and runs are a run's folded into this row (foldRuns): its last line, and how many
	// lines it stands for, 0 for one.
	last *activity.Entry
	runs int
	// startAt and endAt are where its start and end are among the lines read, endAt -1 with
	// no end read: whether it is open where a note is (noteOwner).
	startAt, endAt int
}

// opKey pairs an operation's lines, only of one whose (whoseOf): a project user's never with
// another's, a former tenant's under the same login, or the deploy user's, whatever op they
// carry.
type opKey struct {
	op, kind, env string
	whose         whose
	pid           int
}

func keyOf(l activity.Line) opKey { return opKey{l.Op, l.Kind, l.Env, whoseOf(l), l.Pid} }

// whose is whose a line is: the project user it is of (as) and its tenant (project); both empty
// for the deploy user's and the server's.
type whose struct{ as, project string }

// whoseOf is l's whose. Its project names its writer only on a project user's line (its as, the
// door's); on the deploy user's it names the line's subject, a project user an add gives an id
// while it runs (its end carrying the id, its start none), and is no whose.
func whoseOf(l activity.Line) whose {
	if l.As == "" {
		return whose{}
	}
	return whose{l.As, l.Project}
}

// sameWhose says whether a note n may be placed under an operation whose line is l: only one of
// the same whose, never under another user's operation, whatever op it names.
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
// with whatever else it ran, and a line the door wrote (its as), whose op is its caller's word.
func rowAlone(e activity.Entry) bool {
	return e.Line.Phase == activity.PhaseExec || e.Line.As != ""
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
	if op.runs > 1 {
		// The last one's time alone where it is on the first one's day.
		last := lineCells(*op.last, loc)[0]
		day, _, _ := strings.Cut(c[0], " ")
		if d, t, ok := strings.Cut(last, " "); ok && d == day {
			last = t
		}
		c[6] += fmt.Sprintf(", %d times, the last at %s", op.runs, last)
	}
	return c
}

// lone is op's one line where op is a row of one line with no notes, a start's aside (whose end
// may follow); nil for any other.
func (op *activityOp) lone() *activity.Entry {
	if len(op.notes) > 0 || op.open != "" || (op.start == nil) == (op.end == nil) {
		return nil
	}
	e := cmp.Or(op.start, op.end)
	if !e.Parsed || e.Line.Phase == activity.PhaseStart {
		return nil
	}
	return e
}

// foldRuns folds each run of rows next to each other, each one line alone (lone), whose cells but
// the time are the same into its first row, with its last line and how many there were: a job
// that runs devopsy exec every minute is one row an hour, every line still in the log.
func foldRuns(rows []*activityOp, loc *time.Location) []*activityOp {
	var out []*activityOp
	for _, op := range rows {
		if n := len(out); n > 0 {
			prev := out[n-1]
			if a, b := prev.lone(), op.lone(); a != nil && b != nil && slices.Equal(lineCells(*a, loc)[1:], lineCells(*b, loc)[1:]) {
				prev.last, prev.runs = b, max(prev.runs, 1)+1
				continue
			}
		}
		out = append(out, op)
	}
	return out
}

// placeOf is env as the view shows it: a project's level (<project>/) its project alone; an
// instance's keeps its slash, which tells it from an environment.
func placeOf(env string) string {
	if p, ok := strings.CutSuffix(env, "/"); ok && !strings.Contains(p, "/") {
		return p
	}
	return env
}

// lineCells are e's cells as a row of its own: its time in loc, the environment, its kind, its
// result (else its phase, or an open record's state), took, who and its words; a line that does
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
	cells[1] = cmp.Or(placeOf(l.Env), "(server)")
	cells[2] = l.Kind
	cells[3] = l.Result
	if l.Phase != activity.PhaseEnd {
		cells[3] = cmp.Or(e.Open, l.Phase)
	}
	if l.Took != nil {
		cells[4] = report.Took(time.Duration(*l.Took) * time.Millisecond)
	}
	cells[5] = whoOf(l)
	cells[6] = l.Msg
	for i := range cells {
		cells[i] = report.Copyable(cells[i])
	}
	return cells
}

// whoOf is who a line is of: a project user's (as) by its name, else what the session claimed
// (by), else the login.
func whoOf(l activity.Line) string { return cmp.Or(l.As, l.By, l.User) }

// activityHints offers why the last release in es that did not go live cleanly failed, only
// where it is its environment's latest activation's end (a release, a rollback, a restore), none
// once a later one went through: by its log on the environment of t's address, else at the
// environment's address on the server, from its project's checkout (environmentAt).
func activityHints(t *remote.Target, es []activity.Entry) {
	latest := map[string]*activity.Line{}
	var order []string
	for i := range es {
		l := &es[i].Line
		if !es[i].Parsed || l.Phase != activity.PhaseEnd || l.Release == "" {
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
