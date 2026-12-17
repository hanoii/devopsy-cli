package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Review 1 (Opus), a bug: a one-line end owns every later note of its op and environment, with
// no bound, and a --shell-host shell gives every command typed in it one op. So in one host
// shell a project user's end that a later command made hangs under an earlier key's removal of
// another project's user, and an upload whose release stopped before its start (a row of its
// own in step 2, which the plan says no new owner moves) hangs under an earlier --vars set on
// the same environment. The plan's decided 43 rules this out for an ended operation with a
// start; a one-line end is always ended.
func TestReview1OpusOneLineEndOwnsLaterCommands(t *testing.T) {
	t.Parallel()
	line := func(op, kind, phase, env string, pid int, more string) string {
		return fmt.Sprintf(`{"t":"2026-12-01T14:00:00.000Z","op":%q,"kind":%q,"phase":%q,"env":%q,"pid":%d%s}`, op, kind, phase, env, pid, more)
	}
	es := activityEntries(strings.Join([]string{
		// One host shell's op: a key of project a's user removed, its end.
		line("8.h", "ssh-key-removed", "end", "", 80, `,"result":"ok","for":"a"`),
		line("8.h", "project-user-ended", "note", "", 81, `,"for":"a"`),
		// An hour later in that shell, project b's user ended by another command.
		line("8.h", "project-user-ended", "note", "", 95, `,"for":"b"`),
		// The same shell sets a variable of prod, then a release of prod stops before its start.
		line("8.h", "vars-set", "end", "shop/prod", 100, `,"result":"ok","changed":["A"]`),
		line("8.h", "upload", "note", "shop/prod", 110, `,"release":"r9"`),
	}, "\n"))
	var got []string
	for _, op := range activityOps(es) {
		c := op.cells(time.UTC)
		row := c[1] + " " + c[2] + " " + c[3]
		for _, n := range op.notes {
			row += " +" + n.Line.Kind + "(" + n.Line.For + n.Line.Release + ")"
		}
		got = append(got, strings.TrimSpace(row))
	}
	want := []string{
		"(server) ssh-key-removed ok +project-user-ended(a)",
		"(server) project-user-ended note",
		"shop/prod vars-set ok",
		"shop/prod upload note",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
