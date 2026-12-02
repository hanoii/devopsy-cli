package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/layout"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// defaultActivityAge is how far back --activity reads without --since.
const defaultActivityAge = "1d"

// activityArgs is --activity's arguments: since, the age as typed; json, the lines as they
// are; borders as given.
type activityArgs struct {
	since   string
	json    bool
	borders bordersArg
}

// parseActivityArgs reads --activity's arguments, a usage error's exit when they do not read
// (-1 else).
func parseActivityArgs(t *remote.Target, args []string) (activityArgs, int) {
	a := activityArgs{since: defaultActivityAge}
	for i := 0; i < len(args); i++ {
		switch w := args[i]; w {
		case "--since":
			if i+1 >= len(args) {
				return a, usage(t, cli.UsageError{Flag: "--activity --since", Needs: "<age>"})
			}
			if _, err := remote.ParseAge(args[i+1]); err != nil {
				return a, usage(t, cli.UsageError{Flag: "--activity --since", Word: args[i+1], Details: []string{"it takes " + err.Error()}})
			}
			a.since = args[i+1]
			i++
		case "--json":
			if a.borders.given != "" {
				return a, usage(t, cli.UsageError{Flag: "--activity " + a.borders.given, Word: w})
			}
			a.json = true
		case "--borders", "--no-borders":
			if a.json {
				return a, usage(t, cli.UsageError{Flag: "--activity --json", Word: w})
			}
			if !a.borders.take(w) {
				return a, usage(t, cli.UsageError{Flag: "--activity " + a.borders.given, Word: w})
			}
		default:
			return a, usage(t, cli.UsageError{Flag: "--activity", Word: w})
		}
	}
	return a, -1
}

// runActivity implements [@<server>|@<target>] --activity [--since <age>] [--json]: the
// server's activity log since age (a day by default), its rotated files read where age
// reaches them, by the server's --activity-read. With an environment's address, that
// environment's lines; with none, the log of the server it runs on. --json prints the lines
// as they are, on stdout.
func runActivity(t *remote.Target, args []string) int {
	a, code := parseActivityArgs(t, args)
	if code >= 0 {
		return code
	}
	var lines []activity.Entry
	if t == nil {
		if runtime.GOOS != "linux" {
			report.Default().Say(report.ErrorLevel, "--activity without a server reads the log of the Linux server it runs on, and this is "+runtime.GOOS, nil,
				report.Fix("name the server before it "+report.Example("@vm1:")))
			return 1
		}
		r, code := readActivity(a.since)
		if code >= 0 {
			return code
		}
		lines = r
	} else {
		var out bytes.Buffer
		code, err := remote.Call{Target: t, Script: remote.ActivityScript(t, a.since), Stdin: bytes.NewReader(nil), Stdout: &out}.Run(context.Background())
		if err != nil {
			return failErr(err)
		}
		if code != 0 {
			return code
		}
		lines = activityEntries(out.String())
		// An environment's address: its lines alone, by its directory's form.
		if t.Name != "" && !strings.Contains(t.Path, "<") {
			lines = envLines(lines, t.Path)
		}
	}
	if a.json {
		for _, e := range lines {
			fmt.Println(e.Raw)
		}
		return 0
	}
	if len(lines) == 0 {
		report.Info("no activity in the log since " + a.since + " ago")
		return 0
	}
	boxed, err := a.borders.on(os.Stdout)
	if err != nil {
		return failErr(err)
	}
	g := activityGrid(lines, time.Local, boxed)
	g.MaxWidth = terminalWidth(os.Stdout)
	fmt.Print(g.String())
	return 0
}

// runActivityRead implements the hidden --activity-read <age>: the activity log of the server
// it runs on since age, its lines as they are on stdout, what it could not read said.
func runActivityRead(args []string) int {
	if len(args) != 1 {
		return usage(nil, cli.UsageError{Flag: remote.ActivityReadFlag, Needs: "<age>", Usage: remote.ActivityReadFlag + " <age>"})
	}
	if _, err := remote.ParseAge(args[0]); err != nil {
		return usage(nil, cli.UsageError{Flag: remote.ActivityReadFlag, Word: args[0], Usage: remote.ActivityReadFlag + " <age>"})
	}
	lines, code := readActivity(args[0])
	if code >= 0 {
		return code
	}
	for _, e := range lines {
		fmt.Println(e.Raw)
	}
	return 0
}

// readActivity reads this server's activity log since age (ParseAge's form, read already),
// saying the rotated files it could not read; an exit code (>= 0) where it reads none: for a
// project user, whose reads are not open yet, and on a server with no log.
func readActivity(age string) ([]activity.Entry, int) {
	if asProjectUser() {
		report.Error("the activity log is not open to project users yet: its lines are the server's admin's to read")
		return nil, 1
	}
	d, _ := remote.ParseAge(age)
	r, err := activity.ReadSince(deployUserHost().path(activity.Path), time.Now().Add(-d))
	if errors.Is(err, fs.ErrNotExist) {
		report.Default().Say(report.ErrorLevel, "this server has no activity log ("+activity.Path+"): --server-setup makes it", nil,
			report.Fix("run --server-setup for this server, as its deploy user"))
		return nil, 1
	}
	if err != nil {
		return nil, failErr(err)
	}
	if len(r.Unread) > 0 {
		report.Warn("the activity log's rotated files that could not be read, their lines left out: "+strings.Join(r.Unread, ", "),
			"the deploy user reads them as a member of the "+setup.AdmGroup+" group, which --server-setup adds it to, from its next login")
	}
	return r.Entries, -1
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

// envLines are the lines of es about the environment whose directory form is env.
func envLines(es []activity.Entry, env string) []activity.Entry {
	var out []activity.Entry
	for _, e := range es {
		if e.Parsed && e.Line.Env == env {
			out = append(out, e)
		}
	}
	return out
}

// activityGrid lays out es as --activity lists them, oldest first, a row each: its time in
// loc, the environment (the server for its own lines), its kind, its result (or its phase),
// who claims to have run it (else the login) and its words; a line that does not parse shows
// its text alone. Every cell is quoted as it shows (report.Copyable).
func activityGrid(es []activity.Entry, loc *time.Location, borders bool) *layout.Grid {
	g := &layout.Grid{Widths: layout.NewWidths()}
	if borders {
		g.Border = layout.Box
	}
	g.Rows = append(g.Rows, layout.Row{Header: true, Cells: layout.Cells("TIME", "ENVIRONMENT", "KIND", "RESULT", "BY", "WHAT")})
	for _, e := range es {
		cells := make([]string, 6)
		if !e.Parsed {
			cells[5] = e.Raw
		} else {
			l := e.Line
			if when, ok := l.When(); ok {
				cells[0] = when.In(loc).Format("2006-01-02 15:04:05")
			} else {
				cells[0] = l.T
			}
			cells[1] = l.Env
			if cells[1] == "" {
				cells[1] = "(server)"
			}
			cells[2] = l.Kind
			cells[3] = l.Result
			if l.Phase != activity.PhaseEnd {
				cells[3] = l.Phase
			}
			cells[4] = l.By
			if cells[4] == "" {
				cells[4] = l.User
			}
			cells[5] = l.Msg
		}
		for i := range cells {
			cells[i] = report.Copyable(cells[i])
		}
		g.Rows = append(g.Rows, layout.Row{Cells: layout.Cells(cells...)})
	}
	return g
}
