package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/layout"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// statusWarned is --status's exit code when something needs attention,
// as --server-info's.
const statusWarned = serverInfoWarned

// statusRunningEnv is the services running, space-separated, for the
// status capability's show.
const statusRunningEnv = "DEVOPSY_STATUS_RUNNING"

// statusShowFormat is the line the status capability's show prints.
const statusShowFormat = `<level>\t<key>\t<value>[\t<fix>]`

// runStatus implements devopsy --status in a project: its containers
// (docker compose ps, every one, state and health, and the services with
// none), then the project's own entries (capabilities/status/show). In a
// release on a server, its images and the server's disks too.
func runStatus(cwd string, args []string) int {
	mode, code := reportArgs(nil, "--status", args, os.Stdout, nil)
	if code >= 0 {
		return code
	}
	projectDir, err := cli.FindProjectDir(cwd)
	if err != nil {
		return failErr(err)
	}
	facts, err := statusFacts(cwd, projectDir, cli.InRelease(projectDir))
	if err != nil {
		return failErr(err)
	}
	var r statusReport
	r.addFacts(facts, "")
	// A release on a server is meant to run; a checkout's project may be down.
	if cli.InRelease(projectDir) {
		// With no address known, the command at the release: a shell there runs it as it is.
		reload := report.Cmd("devopsy --reload")
		if h := sessionHint(cwd); h.Address != "" {
			reload = h.On("--reload")
		}
		r.judgeRunning(reload)
	}
	return r.print(os.Stdout, styleFor(os.Stdout), "", mode)
}

// runStatusFacts implements the hidden --status-facts on a server: the
// facts of the project at cwd, or with --no-project the server's disks
// alone, as one JSON document on stdout (remote.StatusFacts).
func runStatusFacts(cwd string, args []string) int {
	var facts remote.StatusFacts
	switch {
	case len(args) == 1 && args[0] == remote.StatusNoProject:
		facts.Containers = []remote.StatusContainer{}
		facts.Disks, facts.SnapshotRoot = serverDisks()
	case len(args) > 0:
		return usage(nil, cli.WordsError(remote.StatusFactsFlag, args, "["+remote.StatusNoProject+"]"))
	default:
		projectDir, err := cli.FindProjectDir(cwd)
		if err != nil {
			return failErr(err)
		}
		if facts, err = statusFacts(cwd, projectDir, true); err != nil {
			return failErr(err)
		}
	}
	out, err := json.Marshal(facts)
	if err != nil {
		return failErr(err)
	}
	fmt.Println(string(out))
	return 0
}

// runRemoteStatus implements devopsy @<target> --status: the release on
// the server (its record, how many are kept, the last sync, what is cut
// or running), then the facts of its current release there, formatted
// here.
func runRemoteStatus(t *remote.Target, args []string) int {
	mode, code := reportArgs(t, "--status", args, os.Stdout, nil)
	if code >= 0 {
		return code
	}
	var out bytes.Buffer
	code, err := remote.Call{Target: t, Script: remote.StatusScript(t), Stdin: bytes.NewReader(nil), Stdout: &out}.Run(context.Background())
	if err != nil {
		return failErr(err)
	}
	if code != 0 {
		return code
	}
	header, rest, ok := strings.Cut(out.String(), "\n---\n")
	var facts remote.StatusFacts
	if ok {
		err = json.Unmarshal([]byte(rest), &facts)
	}
	if !ok || err != nil {
		return fail("the server's devopsy answered what this one cannot read: " + report.OnOneLine(out.String()))
	}
	r := statusReport{Target: targetRef(t), Server: t.Host + ":" + t.Path}
	h := parseStatus(header)
	r.addHeader(h, t)
	r.addFacts(facts, remote.ServerRef(t))
	if h.id != "" && !h.stopSaid() {
		r.judgeRunning(report.Cmd("devopsy @" + targetRef(t) + " --reload"))
	}
	return r.print(os.Stdout, styleFor(os.Stdout), fmt.Sprintf("@%s (%s:%s)", targetRef(t), t.Host, t.Path), mode)
}

// statusFacts are the facts of the project at cwd (projectDir its
// .devopsy): its containers, the services with none, its images in a
// release, the status capability's entries, and with disks the server's.
func statusFacts(cwd, projectDir string, disks bool) (remote.StatusFacts, error) {
	facts := remote.StatusFacts{Project: composeName(cwd), Containers: []remote.StatusContainer{}}
	var out bytes.Buffer
	if err := compose(cwd, &out, "ps", "--all", "--format", "json"); err != nil {
		return facts, fmt.Errorf("docker compose ps: %w", err)
	}
	// Never a one-off (a run, an import's run --rm): no service's
	// container.
	entries, err := serviceEntries(out.Bytes())
	if err != nil {
		return facts, fmt.Errorf("docker compose ps: %w", err)
	}
	has := map[string]bool{}
	var running []string
	for _, e := range entries {
		facts.Containers = append(facts.Containers, remote.StatusContainer{Service: e.Service, State: e.State, Health: e.Health, Status: e.Status, ExitCode: e.ExitCode})
		has[e.Service] = true
		if e.State == "running" && !slices.Contains(running, e.Service) {
			running = append(running, e.Service)
		}
	}
	// The services with none, of the active profiles.
	for _, svc := range strings.Fields(composeServices(cwd)) {
		if !has[svc] {
			facts.Containers = append(facts.Containers, remote.StatusContainer{Service: svc, State: remote.StatusNoContainer})
		}
	}
	// In a release, the images held by digest and those a plain up moved
	// off what their activation gave them.
	if cli.InRelease(projectDir) {
		for _, l := range images.StatusLines(images.CLI{Door: behindDoor()}, facts.Project, remote.ReleaseFile(projectDir, "")) {
			level := remote.StatusInfo
			if l.Warn {
				level = remote.StatusWarning
			}
			facts.Entries = append(facts.Entries, remote.StatusEntry{Level: level, Key: "images", Lines: []string{l.Text}})
		}
	}
	facts.Entries = append(facts.Entries, statusShow(cwd, projectDir, running)...)
	if disks {
		facts.Disks, facts.SnapshotRoot = serverDisks()
	}
	return facts, nil
}

// composeServices is compose config --services of the project at cwd,
// empty when compose cannot read the project: what it says then is the
// project's own commands' to say (a variable missing, say), and --status
// lists the containers all the same. It runs the real docker, never the
// door's: config needs no daemon, and the door's would make the binds'
// entries, where --status changes nothing.
func composeServices(cwd string) string {
	plan, err := cli.Build(cwd, []string{"--", "config", "--services"}, os.Environ())
	if err != nil {
		return ""
	}
	trace(plan.Args)
	cmd := exec.Command(realDocker(), plan.Args[1:]...)
	cmd.Env = plan.Env
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(out)
}

// statusShow runs the project's status capability, when it has one, with
// the services running in statusRunningEnv: its entries, and a warning
// when it failed or printed a line that is not statusShowFormat.
func statusShow(cwd, projectDir string, running []string) []remote.StatusEntry {
	show := filepath.Join(projectDir, "capabilities", "status", "show")
	if fi, err := os.Stat(show); err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
		return nil
	}
	problem := func(lines ...string) remote.StatusEntry {
		return remote.StatusEntry{Level: remote.StatusWarning, Key: "capability", Lines: lines}
	}
	plan, err := cli.Build(cwd, []string{"--capability", "status", "show"}, os.Environ())
	if err != nil {
		return []remote.StatusEntry{problem("the status capability: " + err.Error())}
	}
	trace(plan.Args)
	var out bytes.Buffer
	cmd := exec.Command(plan.Path, plan.Args[1:]...)
	cmd.Env = append(plan.Env, statusRunningEnv+"="+strings.Join(running, " "))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, &out, os.Stderr
	runErr := cmd.Run()
	entries, bad := parseStatusShow(out.String())
	addressCommands(entries, sessionHint(cwd))
	if len(bad) > 0 {
		lines := []string{"the status capability printed lines that are not " + statusShowFormat + ":"}
		for _, b := range bad {
			lines = append(lines, strconv.Quote(b))
		}
		entries = append(entries, problem(lines...))
	}
	if runErr != nil {
		entries = append(entries, problem("the status capability failed: "+runErr.Error()))
	}
	return entries
}

// addressCommands gives each devopsy command a capability's entries offer (devopsy gc) the
// address h has, the one typed in the session, else the release's: a command is copied on
// the operator's machine, where devopsy gc alone runs the checkout's. One that names an
// address already, or with no address (no target), stays as written.
func addressCommands(entries []remote.StatusEntry, h remote.Session) {
	for i := range entries {
		for j := range entries[i].Remedies {
			cmds := entries[i].Remedies[j].Cmds
			for k, c := range cmds {
				if args, ok := strings.CutPrefix(c, "devopsy "); ok && !strings.HasPrefix(args, "@") && h.Address != "" {
					cmds[k] = h.On(args).Line
				}
			}
		}
	}
}

// statusLevels are the status capability's levels, lowest first.
var statusLevels = []string{remote.StatusInfo, remote.StatusHighlight, remote.StatusWarning}

// parseStatusShow reads the status capability's lines, statusShowFormat
// each (empty lines skipped): consecutive lines of one key are one entry
// of several lines, its level the highest of theirs (info, highlight,
// warning), with every fix they give. bad are the lines that are not.
func parseStatusShow(out string) (entries []remote.StatusEntry, bad []string) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 3 || len(f) > 4 || !slices.Contains(statusLevels, f[0]) || f[1] == "" {
			bad = append(bad, line)
			continue
		}
		var fix []report.Remedy
		if len(f) == 4 && f[3] != "" {
			// A warning's command is its fix; any other line's a hint.
			if f[0] == remote.StatusWarning {
				fix = []report.Remedy{report.Fix("", f[3])}
			} else {
				fix = []report.Remedy{report.Hint("", f[3])}
			}
		}
		if n := len(entries); n > 0 && entries[n-1].Key == f[1] {
			e := &entries[n-1]
			e.Lines = append(e.Lines, f[2])
			if slices.Index(statusLevels, f[0]) > slices.Index(statusLevels, e.Level) {
				e.Level = f[0]
			}
			// A command is kept once, a fix if any line made it one.
			for _, x := range fix {
				i := slices.IndexFunc(e.Remedies, func(y report.Remedy) bool { return slices.Equal(x.Cmds, y.Cmds) })
				if i < 0 {
					e.Remedies = append(e.Remedies, x)
				} else if !x.Hint {
					e.Remedies[i].Hint = false
				}
			}
			continue
		}
		entries = append(entries, remote.StatusEntry{Level: f[0], Key: f[1], Lines: []string{f[2]}, Remedies: fix})
	}
	return entries, bad
}

// serverDisks are the filesystems of this server's release root,
// Docker's data (unless Docker is behind the door, whose docker info is
// the admin's), containerd's and the snapshot root, and /, with no
// reflink tried: --status writes nothing.
func serverDisks() ([]remote.Disk, string) {
	r, err := remote.ReleaseSettings()
	if err != nil {
		return []remote.Disk{{Paths: []string{"releases=(unknown)"}, Error: err.Error()}}, ""
	}
	docker, containerd := "", ""
	if !behindDoor() {
		d := dockerInfo()
		docker, containerd = d.RootDir, containerdRoot(d)
	}
	return diskFacts(r.Root, docker, containerd, r.Snapshots.Root, false), r.Snapshots.Root
}

// statusReport is what --status shows and --status --json prints.
type statusReport struct {
	// Target is the address as typed, Server where it is, both empty
	// without a target.
	Target  string         `json:"target,omitempty"`
	Server  string         `json:"server,omitempty"`
	Project string         `json:"project,omitempty"`
	Release *statusRelease `json:"release,omitempty"`
	// Containers are the project's, each with its level.
	Containers []remote.StatusContainer `json:"containers"`
	Disks      []remote.Disk            `json:"disks,omitempty"`
	// Entries are every other line, in order: the release's state, the
	// disks, the images, the status capability's.
	Entries []remote.StatusEntry `json:"entries"`
	// Attention says something is at StatusWarning: --status exits 3.
	Attention bool `json:"attention"`
	// head is how many of Entries come before the containers.
	head int
}

// statusRelease is the current release on a server: its id, its record,
// how many releases are kept.
type statusRelease struct {
	ID string `json:"id"`
	*remote.Record
	Kept int `json:"kept"`
}

// addHeader adds the environment's state on the server (remote.EnvStatus,
// read, envState.entries) and its current release, for JSON.
func (r *statusReport) addHeader(h envState, t *remote.Target) {
	if h.id != "" {
		r.Release = &statusRelease{ID: h.id, Record: h.record}
		r.Release.Kept, _ = strconv.Atoi(h.kept)
	}
	r.Entries = append(r.Entries, h.entries(envAt{hint: remote.HintAddress(t), ref: targetRef(t), parent: t.Parent})...)
}

// releaseHint is the release of an environment not released yet, at, as a hint: none
// without its address (--server-info's rows, which name it otherwise).
func releaseHint(at envAt) []report.Remedy {
	if at.hint == "" {
		return nil
	}
	return []report.Remedy{report.Hint("to release it:", "devopsy @"+at.hint+" --release")}
}

// envAt is how an environment's entries name it in their fixes: hint as
// a release's hint does (remote.HintAddress), ref as typed (targetRef);
// and parent is its parent, "" for none.
type envAt struct{ hint, ref, parent string }

// entries are an environment's state, as --status and --server-info
// judge it: its release, its parent and its last sync, and what is
// running, cut or partial on it, each warning with the commands that
// finish it.
func (h envState) entries(at envAt) []remote.StatusEntry {
	var es []remote.StatusEntry
	info := func(key, line string) {
		es = append(es, remote.StatusEntry{Level: remote.StatusInfo, Key: key, Lines: []string{line}})
	}
	// warn adds a warning with its fixes.
	warn := func(key, line string, fixes ...report.Remedy) {
		es = append(es, remote.StatusEntry{Level: remote.StatusWarning, Key: key, Lines: []string{line}, Remedies: fixes})
	}
	switch {
	case h.plain:
		info("release", "none: a plain devopsy directory")
	case h.none && h.failed != "":
		warn("release", "nothing live: "+h.failed+" failed", remote.LogHint(at.ref))
	case h.none:
		es = append(es, remote.StatusEntry{Level: remote.StatusInfo, Key: "release", Lines: []string{"none: not released yet"}, Remedies: releaseHint(at)})
	}
	if h.id != "" {
		line := h.id
		if h.record != nil {
			if h.record.Commit != "" {
				line += "  " + h.record.CommitWords()
				if h.record.Dirty {
					line += "+dirty"
				}
			}
			if when, err := time.Parse(time.RFC3339, h.record.Time); err == nil {
				line += "  " + ago(when)
			}
			if h.record.By != "" {
				line += "  by " + h.record.By
			}
		}
		// The releases kept but the current one: what --rollback can go back to.
		if n, err := strconv.Atoi(h.kept); err == nil && n > 1 {
			line += fmt.Sprintf("  (%d earlier kept for --rollback)", n-1)
		} else if err == nil {
			line += "  (none earlier kept for --rollback)"
		}
		info("release", line)
	}
	if h.cut != nil {
		// A key of its own, as every warning of the header has: under release's facts it would
		// sit apart, under no key.
		what, fixes := h.cut.Cut(at.hint, at.hint, h.partial != "" && !h.mark.IsImport() && !h.mark.IsRestore())
		warn("cut", what, fixes...)
	}
	if at.parent != "" {
		line := at.parent
		if h.synced != "" {
			if when, err := time.Parse("2006-01-02 15:04:05", h.synced); err == nil {
				line += "  last synced " + ago(when.UTC())
			}
		} else {
			line += "  never synced"
		}
		info("parent", line)
	}
	if h.syncing {
		info("data", "a sync into it is running")
	}
	if h.source {
		info("data", "a sync or an export from it is running")
	}
	if h.snapshotting {
		info("data", "a snapshot of it is being taken")
	}
	child := at.parent != ""
	switch {
	case h.mark.IsImport() && h.importing:
		warn("data", "importing "+h.mark.From+": what it stopped stays down until it completes")
	case h.importing:
		info("data", "an import into it is running")
	case h.mark.IsImport():
		warn("data", "the import of "+h.mark.From+" did not complete: "+h.partial+": nothing runs on it until one does", remote.ImportFixes(at.hint, h.mark.From, child)...)
	case h.mark.IsRestore() && h.busy:
		// Its mark is there from its first write to its run step, the
		// release lock held all along.
		warn("data", "restoring snapshot "+h.mark.From+": what it stopped stays down until it completes")
	case h.mark.IsRestore():
		warn("data", "the restore of snapshot "+h.mark.From+" did not complete: "+h.partial+": nothing runs on it until one does", remote.RestoreFixes(at.hint, h.mark.From, child)...)
	case h.partial != "" && h.wiping:
		warn("data", "a reset was cut while it wiped it: "+remote.WipingLeft, remote.ResetFix(at.hint))
	case h.partial != "":
		fixes := []report.Remedy{report.Fix("sync it again:", "devopsy @"+at.hint+" --sync"), remote.ResetFix(at.hint)}
		if h.id == "" {
			fixes = []report.Remedy{report.Fix("release it: a first release syncs", "devopsy @"+at.hint+" --release")}
		}
		warn("data", "from a sync that did not complete: "+h.partial+": nothing runs on it until one does", fixes...)
	case h.left != "" || len(h.leftMake) > 0:
		if left := report.Names(strings.Fields(h.left)); len(left) > 0 {
			warn("data", "an earlier operation left "+left.String()+" stopped: the next release, sync, import or snapshot here starts "+left.Pick("it if it is still down", "those still down"))
		}
		if unmade := report.Names(h.leftMake); len(unmade) > 0 {
			warn("data", "an earlier operation did not create "+unmade.String()+": the next release, sync, import or snapshot here creates "+unmade.Pick("it if it does not run", "those that do not run"))
		}
	}
	return es
}

// addFacts adds a project's facts: the server's disks, judged as
// --server-info judges them (ref the server as typed, for their fixes,
// empty without a target), its containers, judged, and its entries.
func (r *statusReport) addFacts(facts remote.StatusFacts, ref string) {
	r.Project = facts.Project
	r.Disks = facts.Disks
	for _, d := range facts.Disks {
		r.Entries = append(r.Entries, judgeDisk(d, facts.SnapshotRoot, ref).entries("", "", true)...)
	}
	r.head = len(r.Entries)
	r.Containers = []remote.StatusContainer{}
	for _, c := range facts.Containers {
		c.Level = containerLevel(c)
		r.Containers = append(r.Containers, c)
	}
	r.Entries = append(r.Entries, facts.Entries...)
}

// judgeRunning warns, before the entries after the containers, when a live release has
// services and none of them runs (a stop, a crash: every site behind a proxy down with it),
// with reload, the command that starts them again.
func (r *statusReport) judgeRunning(reload report.Offered) {
	line := noneRunning(len(r.Containers), countRunning(r.Containers))
	if line == "" {
		return
	}
	e := remote.StatusEntry{Level: remote.StatusWarning, Key: "services", Lines: []string{line}, Remedies: []report.Remedy{report.Offer(report.Fix, "start them again:", reload)}}
	r.Entries = slices.Insert(r.Entries, r.head, e)
}

// countRunning is how many of cs run.
func countRunning(cs []remote.StatusContainer) int {
	n := 0
	for _, c := range cs {
		if c.State == "running" {
			n++
		}
	}
	return n
}

// noneRunning is the trouble of a live release with all services (or containers) of which
// none runs, for --status and --server-info, else empty.
func noneRunning(all, running int) string {
	if all == 0 || running > 0 {
		return ""
	}
	return fmt.Sprintf("none of %d running", all)
}

// containerLevel is a container's level: a warning when it needs
// attention (containerTrouble).
func containerLevel(c remote.StatusContainer) string {
	if containerTrouble(c.State, c.Health, c.ExitCode) != "" {
		return remote.StatusWarning
	}
	return remote.StatusInfo
}

// containerTrouble is what is wrong with a container, for --status and
// --server-info, else empty: restarting, paused (devopsy never pauses:
// Traefik drops a paused container's router), dead, unhealthy while it
// runs (Docker says unhealthy of a stopped one's health too), or exited
// on an error of its own (a stop ends it with 0, or a signal's 137 or
// 143).
func containerTrouble(state, health string, exitCode int) string {
	switch {
	case state == "restarting", state == "paused", state == "dead":
		return state
	case state == "running" && health == "unhealthy":
		return "unhealthy"
	case state == "exited" && !slices.Contains([]int{0, 137, 143}, exitCode):
		return "exited " + strconv.Itoa(exitCode)
	}
	return ""
}

// print shows r on w in st under heading (none without a target), or
// prints it as JSON: statusWarned when something needs attention.
func (r *statusReport) print(w io.Writer, st style, heading string, mode reportMode) int {
	r.Attention = entriesWarn(r.Entries) || slices.ContainsFunc(r.Containers, func(c remote.StatusContainer) bool { return c.Level == remote.StatusWarning })
	code := 0
	if r.Attention {
		code = statusWarned
	}
	if mode == jsonReport {
		// In the order the text prints them (ordered), each half apart:
		// none moves across the containers.
		r.Entries = copyableEntries(append(orderWarnings(r.Entries[:r.head:r.head]), orderWarnings(r.Entries[r.head:])...))
		if err := printJSON(w, r); err != nil {
			return failErr(err)
		}
		return code
	}
	// One grid, so the facts before the containers and after them share
	// their key column.
	tab := newEntryTable(w, st)
	tab.borders, tab.wide = mode == boxedReport, terminalWidth(w)
	var rows []layout.Row
	if heading != "" {
		rows = append(rows, layout.Row{Cells: []layout.Cell{{Text: report.Copyable(heading), Span: true, Paint: st.name}}})
	} else {
		rows = append(rows, tab.row("project", r.Project))
	}
	before, pending := tab.rows(r.Entries[:r.head])
	if len(before) > 0 && heading != "" {
		// Nothing breaks right under the heading; the project's row is no
		// heading, and the key after it breaks as any.
		before[0].Break = false
	}
	rows = append(rows, before...)
	switch {
	case r.Project == "":
		// An environment with no release live: no project to list.
	case len(r.Containers) == 0:
		row := tab.row("containers", "none")
		row.Break = pending || tab.borders
		rows = append(rows, row)
		pending = false
	default:
		// The containers a table under their key: the service, its state,
		// compose's status (or the health alone); a blank line around it
		// when it has more than one row.
		sub := &layout.Grid{}
		for _, c := range r.Containers {
			state := c.State
			switch {
			case c.State == remote.StatusNoContainer:
				state = st.dim("no container")
			case c.Level == remote.StatusWarning:
				state = st.warn(state)
			case c.State == "running":
				state = st.ok(state)
			}
			// compose's Status already ends in the health, when there is
			// one: "Up 3 hours (healthy)".
			status := c.Health
			if c.Status != "" {
				status = strings.ToLower(c.Status[:1]) + c.Status[1:]
			}
			sub.Rows = append(sub.Rows, layout.Row{Cells: layout.Cells(c.Service, state, status)})
		}
		many := len(r.Containers) > 1
		rows = append(rows, layout.Row{Widths: tab.flat, Break: pending || many || tab.borders, Cells: []layout.Cell{{Text: "containers"}, {Grid: sub}}})
		pending = many
	}
	after, _ := tab.rows(r.Entries[r.head:])
	if len(after) > 0 && pending {
		after[0].Break = true
	}
	rows = append(rows, after...)
	tab.write(rows)
	return code
}

// envState is an environment's state lines (remote.EnvStatus), read.
type envState struct {
	plain, none                              bool
	failed                                   string // none: the first release that failed
	id                                       string // the current release
	record                                   *remote.Record
	kept, synced, partial, left              string
	target, parent                           string // the release's address and its parent's
	syncedFrom, syncedWhere                  string // the last sync's parent, and "same" when on this server
	syncedID                                 string // the last sync's id (remote.SyncedID)
	cut                                      *remote.Activating
	syncing, source, importing, snapshotting bool
	busy                                     bool // its release lock held
	wiping                                   bool // a reset cut in its wipe (remote.SyncWipingFile)
	mark                                     *remote.Incomplete
	filesID                                  string // the sync whose files no holder settled
	// What an operation cut off left stopped, by who stopped it (remote.CutLines' left lines):
	// the record's stop lines, each stopper's (leftBy, by its record id), a take's (its id), each
	// sync's own (by its id); leftMake what a
	// finish could not make (its make lines), down but stopped by nobody, which --status words
	// apart. left joins the stops and the take's, each service once.
	leftStops, leftMake []string
	leftSnapID          string
	leftSnaps           []string
	leftOwn             map[string][]string
	leftBy              map[string][]string
}

// stopSaid says what the environment's state already says of services stopped: a mark, a
// partial copy, a cut activation or reset, or an operation under way, whose own entry is
// the one to read (a reload refuses a marked one, and starting them is what a mark forbids).
func (h envState) stopSaid() bool {
	return h.mark != nil || h.partial != "" || h.cut != nil || h.wiping || h.busy || h.syncing || h.source || h.importing || h.snapshotting
}

// parseStatus reads remote.EnvStatus's lines.
func parseStatus(header string) envState {
	var h envState
	for _, line := range strings.Split(header, "\n") {
		key, value, _ := strings.Cut(strings.TrimRight(line, "\r"), "\t")
		switch key {
		case "none":
			h.none, h.failed, h.id = true, value, ""
		case "plain":
			h.plain = true
		case "release":
			var r remote.Record
			h.id, value, _ = strings.Cut(value, "\t")
			if json.Unmarshal([]byte(value), &r) == nil && r.Mode != "" {
				h.record = &r
			}
		case "kept":
			h.kept = value
		case "synced":
			h.synced = value
		case "synced-from":
			h.syncedFrom, h.syncedWhere, _ = strings.Cut(value, "\t")
		case "synced-id":
			h.syncedID = value
		case "target", "parent":
			// Each only as an address, as remote.PlaceIn takes a release's: the lines are a
			// config's env's to set, and both are named in commands.
			if !remote.IsAddress(value) {
				value = ""
			}
			if key == "target" {
				h.target = value
			} else {
				h.parent = value
			}
		case "partial":
			// The mark (remote.IncompleteLine), or nothing for a sync's
			// files no holder settled yet.
			h.partial = "a sync was cut"
			h.mark = remote.ParseMark(value)
			if h.mark.IsImport() || h.mark.IsRestore() {
				h.partial = h.mark.Why + " (since " + h.mark.Since + " UTC)"
			} else if h.mark.Why != "" {
				h.partial = h.mark.Why + " (since " + h.mark.Since + " UTC, from @" + h.mark.From + ")"
			}
		case "left":
			h.leftStops = strings.Fields(value)
		case "left-by":
			by, names, _ := strings.Cut(value, "\t")
			if h.leftBy == nil {
				h.leftBy = map[string][]string{}
			}
			h.leftBy[by] = strings.Fields(names)
		case "left-make":
			h.leftMake = strings.Fields(value)
		case "left-snapshot":
			id, names, _ := strings.Cut(value, "\t")
			h.leftSnapID, h.leftSnaps = id, strings.Fields(names)
		case "files":
			h.filesID = value
		case "left-own":
			id, names, _ := strings.Cut(value, "\t")
			if h.leftOwn == nil {
				h.leftOwn = map[string][]string{}
			}
			h.leftOwn[id] = strings.Fields(names)
		case "cut":
			h.cut = remote.ParseActivating(value)
		case "syncing":
			h.syncing = true
		case "importing":
			h.importing = true
		case "source":
			h.source = true
		case "snapshot":
			h.snapshotting = true
		case "busy":
			h.busy = true
		case "wiping":
			h.wiping = true
		}
	}
	var left []string
	for _, name := range slices.Concat(h.leftStops, h.leftSnaps) {
		if !slices.Contains(left, name) {
			left = append(left, name)
		}
	}
	h.left = strings.Join(left, " ")
	return h
}

// ago says how long ago t was, roughly.
func ago(t time.Time) string { return agoAt(t, time.Now()) }

// agoAt says how long before now t was, roughly.
func agoAt(t, now time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
}
