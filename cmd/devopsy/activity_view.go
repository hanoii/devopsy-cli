package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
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

// parseActivityArgs reads --activity's arguments: the age (a day by default) and how it prints
// (reportArgs), a usage error's exit when they do not read (-1 else).
func parseActivityArgs(t *remote.Target, args []string) (since string, mode reportMode, code int) {
	since = defaultActivityAge
	mode, code = reportArgs(t, "--activity", args, os.Stdout, func(word string, rest []string) (int, int) {
		if word != "--since" {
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
	return since, mode, code
}

// runActivity implements [@<server>|@<target>] --activity [--since <age>] [--json]: the
// server's activity log since age (a day by default), its rotated files read where age
// reaches them, by the server's --activity-read. With an environment's address, that
// environment's lines; with none, the log of the server it runs on. --json prints the lines
// as they are, on stdout, quoted at a terminal as every line devopsy prints (report.Copyable).
func runActivity(t *remote.Target, args []string) int {
	since, mode, code := parseActivityArgs(t, args)
	if code >= 0 {
		return code
	}
	var lines []activity.Entry
	if t == nil {
		if refusedOffLinux("--activity", "the log of the Linux server it runs on") {
			return 1
		}
		r, code := readActivity(since)
		if code >= 0 {
			return code
		}
		lines = r
	} else {
		if err := remote.InstanceMissing(t); err != nil {
			return failErr(err)
		}
		var out bytes.Buffer
		code, err := remote.Call{Target: t, Script: remote.ActivityScript(t, since), Stdin: bytes.NewReader(nil), Stdout: &out}.Run(context.Background())
		if err != nil {
			return failErr(err)
		}
		if code != 0 {
			return code
		}
		lines = activityEntries(out.String())
		// An environment's address: its lines alone, by its directory's form.
		if t.Name != "" {
			lines = envLines(lines, t.Path)
		}
	}
	if mode == jsonReport {
		tty := term.IsTerminal(int(os.Stdout.Fd()))
		for _, e := range lines {
			if tty {
				fmt.Println(report.Copyable(e.Raw))
			} else {
				fmt.Println(e.Raw)
			}
		}
		return 0
	}
	if len(lines) == 0 {
		report.Info("no activity in the log since " + since + " ago")
		return 0
	}
	g := activityGrid(lines, time.Local, mode == boxedReport)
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
