package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// activityHost is a server set up (its setup record) with an empty activity log under a host
// root, and the environment that runs this devopsy as its deploy user: what the writer needs.
func activityHost(t *testing.T) (env []string, host string) {
	t.Helper()
	home, host := t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	return []string{"PATH=/usr/bin:/bin", "HOME=" + home, "DEVOPSY_HOME=" + home, remote.HostRootEnv + "=" + host, "DEVOPSY_INTERNAL_OP=1764597611.3fa2c1"}, host
}

// activityWrite runs --activity-write with args in env, its exit code and what it said.
func activityWrite(t *testing.T, env []string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(binary, append([]string{remote.ActivityWriteFlag}, args...)...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

// sweepOf runs the sweep on base in env as a script holding its lock does
// (remote.ActivitySweep), which reads what --status reads of a cut there itself
// (remote.SweepState). Its exit code and what it said.
func sweepOf(t *testing.T, env []string, base string) (string, int) {
	t.Helper()
	cmd := exec.Command("sh", "-c", remote.ActivitySweep)
	cmd.Env = append(slices.Clone(env), "base="+base)
	for i, e := range cmd.Env {
		if p, ok := strings.CutPrefix(e, "PATH="); ok {
			cmd.Env[i] = "PATH=" + filepath.Dir(binary) + ":" + p
		}
	}
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

// An operation's lines through the writer: its start fills the record opened under its new
// name and renames it, then writes the start, the script's pid its pid; a set changes what its
// end carries; the end is written once, silent, from the record, a field off its form dropped
// (activity.Forms); and with no log, the start exits ActivityOffExit with no record made.
func TestActivityWriteAnOperation(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	base := t.TempDir()
	record := filepath.Join(base, activity.RecordName(activity.KindRollback, 4242))
	write(t, record+activity.NewSuffix, "", 0o600)
	steps := [][]string{
		{"start", activity.KindRollback, "--record", record, "--pid", "4242", "--env", "shop/prod"},
		{"set", "release", "20261201140023", "--record", record},
		{"end", "--record", record, "--result", activity.ResultFailed, "--step", "prepare", "--exit", "3", "--prev", "yesterday", "--down", "web db;rm"},
		{"end", "--record", record, "--result", activity.ResultCut},
		// A field off its form is dropped, the line still written (activity.Forms).
		{"note", activity.KindLockGaveUp, "--env", "shop/prod", "--pid", "4242", "--lock", activity.Locks[0], "--asked", "--" + strings.Repeat("a", 70)},
	}
	for _, args := range steps {
		if out, code := activityWrite(t, env, args...); code != 0 || out != "" {
			t.Fatalf("%v (%d): %q", args, code, out)
		}
	}
	ls := activityLines(t, host)
	if len(ls) != 3 || ls[0].Phase != activity.PhaseStart || ls[0].Pid != 4242 || ls[0].Op != "1764597611.3fa2c1" || ls[0].V != binaryVersion(t) ||
		ls[1].Phase != activity.PhaseEnd || ls[1].Result != activity.ResultFailed || ls[1].Release != "20261201140023" || ls[1].Step != "prepare" ||
		ls[1].Exit == nil || *ls[1].Exit != 3 || ls[1].Pid != 4242 || ls[1].Took == nil || ls[1].Prev != "" || !slices.Equal(ls[1].Down, []string{"web"}) ||
		ls[2].Kind != activity.KindLockGaveUp || ls[2].Asked != "" {
		t.Errorf("%+v", ls)
	}
	if entries, _ := os.ReadDir(base); len(entries) != 0 {
		t.Errorf("left %v", entries)
	}
	off := []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "DEVOPSY_HOME=" + t.TempDir()}
	write(t, record+activity.NewSuffix, "", 0o600)
	if _, code := activityWrite(t, off, "start", activity.KindRelease, "--record", record, "--pid", "4242", "--env", "shop/prod"); code != remote.ActivityOffExit || fileExists(record) {
		t.Errorf("a server never set up (%d)", code)
	}
}

// The sweep ends as cut each record whose lock is free, where --status finds it (the lines it
// reads, remote.CutLines): past its switch by the cut activation of its release, current, in
// the restart after it; else, its release not current, in its data where a mark it left is
// (ownMark: by the mark's op, the record's), with what it stopped down, or before its
// switch; a record still locked stays, and so does a new or
// taken name whose lock is held, while those whose lock is free go with no line.
func TestActivityWriteSweep(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	dead := goneProcess(t)
	// A sync's mark: the release's own, by its op, or an earlier operation's.
	mark := remote.IncompleteLine("2026-11-30 09:00:00", "prod", remote.IncompleteCopy, "its copy was cut", "1764597611.3fa2c1")
	another := remote.IncompleteLine("2026-11-30 09:00:00", "prod", remote.IncompleteCopy, "its copy was cut", "1764500000.000001")
	for _, c := range []struct {
		release, activating, current string
		file, text                   string // another file of the environment's
		at, prev                     string
	}{
		{"r2", "r2\trelease\tr1\t\n", "r2", "", "", activity.AtSwitch, ""},
		{"r2", "r1\trestart\tr2\t\n", "r1", "", "", activity.AtRestart, "r1"},
		{"r2", "", "r1", "", "", activity.AtBefore, ""},
		// Current with no activating mark: past its complete, cut in what follows its switch.
		{"r2", "", "r2", "", "", activity.AtLive, ""},
		{"r2", "r0\trollback\tr1\t\n", "r2", "", "", "", ""},
		// A sync's holder's mark on its release names no activation's switch.
		{"r2", "r2\tsync\tvm1:prod\t\n", "r2", "", "", "", ""},
		// A mark whose release never became current is no cut past a switch (--status says none):
		// killed between the mark and its switch, or the restart's mark and the switch back.
		{"r2", "r2\trelease\tr1\t\n", "r1", "", "", activity.AtBefore, ""},
		{"r2", "r1\trestart\tr2\t\n", "r2", "", "", "", ""},
		// Before its switch, its data left marked, or what it stopped left down.
		{"r2", "", "r1", remote.SyncIncompleteFile, mark, activity.AtData, ""},
		{"r2", "", "r1", remote.SyncIncompleteFile, another, activity.AtBefore, ""},
		// Its own stop lines name its record (<by>); another's are no stop of its own.
		{"r2", "", "r1", remote.SyncStateFile, "stop app <by>\n", activity.AtStopped, ""},
		{"r2", "", "r1", remote.SyncStateFile, "stop app export.1\n", activity.AtBefore, ""},
		// What a finish could not make (make lines) was stopped by nobody.
		{"r2", "", "r1", remote.SyncStateFile, "make app\n", activity.AtBefore, ""},
	} {
		base := t.TempDir()
		if c.activating != "" {
			write(t, filepath.Join(base, remote.ActivatingFile), c.activating, 0o600)
		}
		if c.file != "" {
			write(t, filepath.Join(base, c.file), strings.ReplaceAll(c.text, "<by>", activity.RecordID(activity.KindRelease, dead)), 0o600)
		}
		if err := os.Symlink(filepath.Join("releases", c.current, remote.CodeDir), filepath.Join(base, "current")); err != nil {
			t.Fatal(err)
		}
		record := filepath.Join(base, activity.RecordName(activity.KindRelease, dead))
		write(t, record, `{"t":"2026-12-01T14:02:11.412Z","op":"1764597611.3fa2c1","kind":"release","phase":"start","release":"`+c.release+`","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
		before := len(activityLines(t, host))
		if out, code := sweepOf(t, env, base); code != 0 || out != "" {
			t.Fatalf("(%d): %q", code, out)
		}
		ls := activityLines(t, host)
		if len(ls) != before+1 {
			t.Fatalf("%+v: %d lines, want one more", c, len(ls)-before)
		}
		l := ls[len(ls)-1]
		if l.Result != activity.ResultCut || l.At != c.at || l.Prev != c.prev || l.Took != nil || l.Release != c.release || fileExists(record) {
			t.Errorf("%+v: %+v", c, l)
		}
	}
	base := t.TempDir()
	held := filepath.Join(base, activity.RecordName(activity.KindReload, os.Getpid()))
	write(t, held, `{"kind":"reload","phase":"start"}`+"\n", 0o600)
	f, err := os.Open(held)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	// A taken record whose script holds its lock stays; one whose lock is free, or a start's new
	// name left so, goes.
	mine := filepath.Join(base, activity.RecordName(activity.KindRelease, os.Getpid())+activity.TakenInfix+strconv.Itoa(os.Getpid()))
	left := filepath.Join(base, activity.RecordName(activity.KindRelease, dead)+activity.TakenInfix+strconv.Itoa(dead))
	newLeft := filepath.Join(base, activity.RecordName(activity.KindRelease, dead)+activity.NewSuffix)
	newYoung := filepath.Join(base, activity.RecordName(activity.KindSync, dead)+activity.NewSuffix)
	for _, p := range []string{mine, left, newLeft, newYoung} {
		write(t, p, "", 0o600)
	}
	then := time.Now().Add(-2 * activity.NewAge)
	if err := os.Chtimes(newLeft, then, then); err != nil {
		t.Fatal(err)
	}
	m, err := os.Open(mine)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := syscall.Flock(int(m.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	before := len(activityLines(t, host))
	if _, code := sweepOf(t, env, base); code != 0 {
		t.Fatalf("(%d)", code)
	}
	if !fileExists(held) || !fileExists(mine) || fileExists(left) || fileExists(newLeft) || !fileExists(newYoung) || len(activityLines(t, host)) != before {
		t.Errorf("held %v, a live taker's %v, a gone taker's %v, a gone start's %v, a start's new name of moments ago %v; %d lines more",
			fileExists(held), fileExists(mine), fileExists(left), fileExists(newLeft), fileExists(newYoung), len(activityLines(t, host))-before)
	}
}

// A sync's operations are swept where --status finds them, all by id: a holder in its copy (its
// files no holder settled, by the id their first line names, or a mark it wrote, by its op), a
// reset in its wipe, either past its copy (the last sync that completed its own), with what it
// stopped itself left down (its own lines, by its op),
// mark or not, the mark's code then on its end, which says the mark keeps them down, else
// before anything was copied (another sync's files or mark: a holder queued behind it); a push
// with its own stop lines on the parent left, else before. The script's own record, passed as --self, is
// never swept, though its lock is free here. The sweep writes the counts of the hours past.
func TestActivitySweepSyncs(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	importMark := remote.IncompleteLine("2026-11-30 09:00:00", "db", remote.IncompleteImport, "it failed or was cut after its first write: its data may be partial", "1764400000.000001")
	for _, c := range []struct {
		kind, more string
		files      map[string]string
		at, mark   string
	}{
		{activity.KindSync, `,"parent":"vm1:prod"`, map[string]string{remote.SyncStartedFile: "vm1:prod 1764597611.3fa2c1\n"}, activity.AtData, ""},
		{activity.KindSync, `,"parent":"vm1:prod"`, map[string]string{remote.SyncIncompleteFile: remote.IncompleteLine("2026-11-30 09:00:00", "vm1:prod", remote.IncompleteCopy, "the copy was cut", "1764597611.3fa2c1")}, activity.AtData, ""},
		// Another sync's files or mark: this holder waited behind it, and copied nothing.
		{activity.KindSync, `,"parent":"vm1:prod"`, map[string]string{remote.SyncStartedFile: "vm1:prod 1764500000.000001\n"}, activity.AtBefore, ""},
		{activity.KindSync, `,"parent":"vm1:prod"`, map[string]string{remote.SyncIncompleteFile: remote.IncompleteLine("2026-11-30 09:00:00", "vm1:prod", remote.IncompleteCopy, "the copy was cut", "1764500000.000001")}, activity.AtBefore, ""},
		// Its own files under another's mark (an earlier holder's, kept by its settle).
		{activity.KindSync, `,"parent":"vm1:prod"`, map[string]string{remote.SyncTakenFile: "vm1:prod 1764597611.3fa2c1\n", remote.SyncIncompleteFile: remote.IncompleteLine("2026-11-30 09:00:00", "vm1:prod", remote.IncompleteCopy, "the copy was cut", "1764500000.000001")}, activity.AtData, ""},
		{activity.KindReset, `,"parent":"vm1:prod"`, map[string]string{remote.SyncStartedFile: "vm1:prod 1764597611.3fa2c1\n", remote.SyncWipingFile: "1764597611.3fa2c1\n"}, activity.AtWipe, ""},
		// Past its complete copy, its finish accepted, in its run step (a sync's mark on current, r1):
		// the last sync is its own, by id, never another's. Past its run step, its mark cleared,
		// it left nothing.
		{activity.KindSync, `,"parent":"vm1:prod"`, map[string]string{remote.SyncedFile: "2026-12-01 14:02:12\tvm1:prod\tsame\t1764597611.3fa2c1\n", remote.ActivatingFile: "r1\tsync\tvm1:prod\t\n"}, activity.AtCopied, ""},
		{activity.KindReset, `,"parent":"vm1:prod"`, map[string]string{remote.SyncedFile: "2026-12-01 14:02:12\tvm1:prod\tsame\t1764597611.3fa2c1\n", remote.ActivatingFile: "r1\treset\tvm1:prod\t\n"}, activity.AtCopied, ""},
		{activity.KindSync, `,"parent":"vm1:prod"`, map[string]string{remote.SyncedFile: "2026-12-01 14:02:12\tvm1:prod\tsame\t1764597611.3fa2c1\n"}, activity.AtBefore, ""},
		{activity.KindSync, `,"parent":"vm1:prod"`, map[string]string{remote.SyncedFile: "2026-12-01 14:02:12\tvm1:prod\tsame\t1764500000.000001\n"}, activity.AtBefore, ""},
		{activity.KindSync, `,"parent":"vm1:prod"`, map[string]string{remote.SyncStateFile: "stop db <by>\nown 1764597611.3fa2c1 db\n"}, activity.AtStopped, ""},
		// Under an import's mark, which a sync runs on to complete it: what the holder stopped
		// itself stays down, the mark keeping it so.
		{activity.KindSync, `,"parent":"vm1:prod"`, map[string]string{remote.SyncIncompleteFile: importMark, remote.SyncStateFile: "stop db import.1\nstop app <by>\nown 1764597611.3fa2c1 app\n"}, activity.AtStopped, remote.IncompleteImport},
		// Another sync's own lines are no stop of this one's.
		{activity.KindSync, `,"parent":"vm1:prod"`, map[string]string{remote.SyncStateFile: "stop db sync.1\nown 1764500000.000001 db\n"}, activity.AtBefore, ""},
		{activity.KindReset, `,"parent":"vm1:prod"`, nil, activity.AtBefore, ""},
		// Its own stop lines name its record (<by>); a hook's export's, under the push's op, are
		// its export's.
		{activity.KindPush, `,"child":"vm2:dev"`, map[string]string{remote.SyncStateFile: "stop db <by>\n"}, activity.AtStopped, ""},
		{activity.KindPush, `,"child":"vm2:dev"`, map[string]string{remote.SyncStateFile: "stop db export.1\n"}, activity.AtBefore, ""},
		{activity.KindPush, `,"child":"vm2:dev"`, map[string]string{remote.SyncStateFile: "make db\n"}, activity.AtBefore, ""},
		{activity.KindPush, `,"child":"vm2:dev"`, nil, activity.AtBefore, ""},
	} {
		base := t.TempDir()
		for name, text := range c.files {
			write(t, filepath.Join(base, name), text, 0o600)
		}
		l := sweptRecord(t, env, host, base, c.kind, time.Now().Add(-time.Minute), `,"op":"1764597611.3fa2c1"`+c.more)
		if l.At != c.at || l.Mark != c.mark || l.Msg != activity.CutWords(l) {
			t.Errorf("a %s cut over %v: at %q, mark %q, %q; want %q, mark %q", c.kind, c.files, l.At, l.Mark, l.Msg, c.at, c.mark)
		}
	}
	base := t.TempDir()
	self := filepath.Join(base, activity.RecordName(activity.KindSync, 4242))
	write(t, self, `{"kind":"sync","phase":"start","pid":4242}`+"\n", 0o600)
	before := len(activityLines(t, host))
	if out, code := activityWrite(t, env, "sweep", base, "--self", self); code != 0 || out != "" || !fileExists(self) || len(activityLines(t, host)) != before {
		t.Errorf("the sweep's own record (%d, %q): there %v, %d lines more", code, out, fileExists(self), len(activityLines(t, host))-before)
	}
	// By its name, never its pid: another kind's record of the same pid is swept.
	other := filepath.Join(base, activity.RecordName(activity.KindRelease, 4242))
	write(t, other, `{"kind":"release","phase":"start","pid":4242}`+"\n", 0o600)
	if out, code := activityWrite(t, env, "sweep", base, "--self", self); code != 0 || out != "" || !fileExists(self) || fileExists(other) || len(activityLines(t, host)) != before+1 {
		t.Errorf("another's record of the self's pid (%d, %q): self there %v, other there %v, %d lines more", code, out, fileExists(self), fileExists(other), len(activityLines(t, host))-before)
	}
	// A count whose hour has passed is written by the sweep, though nothing counted came since;
	// the running hour's stays.
	var home string
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "DEVOPSY_HOME="); ok {
			home = v
		}
	}
	now := time.Now().UTC()
	write(t, filepath.Join(home, activityCounts), fmt.Sprintf(`{"a":{"line":{"kind":"compose","phase":"exec","env":"shop/prod","verb":"exec","service":"app"},"hour":%q,"count":2,"last":%q},`+
		`"b":{"line":{"kind":"compose","phase":"exec","env":"shop/prod","verb":"exec","service":"db"},"hour":%q,"count":3}}`,
		now.Add(-2*time.Hour).Format(activity.HourFormat), now.Add(-2*time.Hour).Format(time.RFC3339), now.Format(activity.HourFormat)), 0o600)
	before = len(activityLines(t, host))
	if out, code := activityWrite(t, env, "sweep", base, "--self", self); code != 0 || out != "" {
		t.Fatalf("the sweep (%d): %q", code, out)
	}
	if ls := activityLines(t, host)[before:]; len(ls) != 1 || ls[0].Service != "app" || ls[0].Count != 2 || !strings.Contains(readString(filepath.Join(home, activityCounts)), `"db"`) {
		t.Errorf("the sweep's flush: %+v\n%s", ls, readString(filepath.Join(home, activityCounts)))
	}
}

// What an operation cut off left stopped is read per owner (remote.CutLines' left lines): the
// sweep reads the record's stop lines by their stopper, a take's and each sync's own apart,
// --status them joined, each service once.
func TestCutLinesLeftByOwner(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	write(t, filepath.Join(base, remote.SyncStateFile), "stop db sync.7\nstop app import.8\nstop web sync.7\nown 1764597611.3fa2c1 db\nown 1764500000.000001 app\nsnapshot 20261201000000 web\nsnapshot 20261201000000 db\n", 0o600)
	h := sweepState(base)
	if strings.Join(h.leftStops, " ") != "db app web" || len(h.leftOwn) != 2 || strings.Join(h.leftOwn["1764597611.3fa2c1"], " ") != "db" || strings.Join(h.leftOwn["1764500000.000001"], " ") != "app" ||
		len(h.leftBy) != 2 || strings.Join(h.leftBy["sync.7"], " ") != "db web" || strings.Join(h.leftBy["import.8"], " ") != "app" ||
		h.leftSnapID != "20261201000000" || strings.Join(h.leftSnaps, " ") != "web db" || h.left != "db app web" {
		t.Errorf("%+v", h)
	}
}

// A note is a line alone, in its script's operation (its pid): an upload's carries what the
// release's record says of its checkout; a mark's its code and what it is from. A start names
// a sync's parent, and an --inherit's one line is an end with no start, its keys its changed; a
// parent that is no address is dropped, its line still written. A start never replaces a record:
// one under its name is ended first, cut.
func TestActivityWriteNotes(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	rel := filepath.Join(t.TempDir(), "20261201140023")
	write(t, filepath.Join(rel, remote.RecordFile), `{"mode":"build","time":"x","by":"me","commit":"0123456789abcdef","branch":"main","dirty":true}`, 0o644)
	if out, code := activityWrite(t, env, "note", activity.KindUpload, "--env", "shop/prod", "--pid", "77", "--release-dir", rel); code != 0 || out != "" {
		t.Fatalf("(%d): %q", code, out)
	}
	ls := activityLines(t, host)
	if len(ls) != 1 || ls[0].Phase != activity.PhaseNote || ls[0].Release != "20261201140023" || ls[0].Pid != 77 || ls[0].Branch != "main" || !ls[0].Dirty || ls[0].Mode != "build" ||
		!strings.Contains(ls[0].Msg, "from main at 0123456789,") {
		t.Errorf("%+v", ls)
	}
	base := t.TempDir()
	record := filepath.Join(base, activity.RecordName(activity.KindSync, 4242))
	write(t, record+activity.NewSuffix, "", 0o600)
	// An earlier process's record of the same pid (a reboot): the start ends it first, cut.
	write(t, record, `{"t":"2026-12-01T14:02:11.412Z","op":"1764500000.000001","kind":"sync","phase":"start","env":"shop/dev","pid":4242}`+"\n", 0o600)
	for _, args := range [][]string{
		{"note", activity.KindMarked, "--env", "shop/dev", "--pid", "4242", "--mark", activity.MarkCopy, "--parent", "vm1:prod"},
		{"start", activity.KindSync, "--record", record, "--pid", "4242", "--env", "shop/dev", "--parent", "vm1:prod"},
		{"line", activity.KindInherit, "--env", "shop/dev", "--pid", "4243", "--result", activity.ResultOK, "--exit", "0", "--parent", "vm1:prod", "--changed", "A B"},
		{"line", activity.KindInherit, "--env", "shop/dev", "--pid", "4243", "--result", activity.ResultBusy, "--exit", "75", "--parent", "vm1:prod\n{\"x\":1}"},
		// A --vars edit's names are variables' names: a word that is none (a value) is dropped.
		{"line", activity.KindVarsSet, "--env", "shop/", "--pid", "4244", "--result", activity.ResultOK, "--exit", "0", "--changed", "A s3cr=t", "--same", "B 'x'"},
	} {
		if out, code := activityWrite(t, env, args...); code != 0 || out != "" {
			t.Fatalf("%v (%d): %q", args, code, out)
		}
	}
	ls = activityLines(t, host)[1:]
	if len(ls) != 6 || ls[1].Op != "1764500000.000001" || ls[1].Result != activity.ResultCut || ls[1].At != "" {
		t.Fatalf("the earlier record under the start's name: %+v", ls)
	}
	ls = append(ls[:1], ls[2:]...)
	if len(ls) != 5 || ls[0].Msg != "marked: the copy from vm1:prod did not complete" || ls[0].Pid != 4242 ||
		ls[1].Phase != activity.PhaseStart || ls[1].Parent != "vm1:prod" || ls[1].Msg != "the sync from vm1:prod started" ||
		ls[2].Phase != activity.PhaseEnd || ls[2].Pid != 4243 || ls[2].Exit != nil || strings.Join(ls[2].Changed, " ") != "A B" || ls[2].Msg != "inherited from vm1:prod: A, B" ||
		ls[3].Result != activity.ResultBusy || ls[3].Exit == nil || *ls[3].Exit != 75 || ls[3].Parent != "" ||
		ls[4].Kind != activity.KindVarsSet || ls[4].Phase != activity.PhaseEnd || ls[4].Env != "shop/" || strings.Join(ls[4].Changed, " ") != "A" || strings.Join(ls[4].Same, " ") != "B" ||
		ls[4].Msg != "variables set: A; B left as it was" {
		t.Errorf("%+v", ls)
	}
	for _, args := range [][]string{{}, {"later"}, {"start", "nothing", "--record", "x", "--pid", "2"}, {"end", "--record", "x", "--result", "maybe"}, {"note", activity.KindRelease}, {"set", "step", "x", "--record", "y"},
		{"line", activity.KindSync, "--env", "e", "--result", activity.ResultOK}, {"line", activity.KindInherit, "--env", "e", "--result", "maybe"}} {
		if out, code := activityWrite(t, env, args...); code != 2 {
			t.Errorf("%v (%d): %s", args, code, out)
		}
	}
}

// A mark the swept operation could not have left (an import's under a full restore, a restore's
// under a syncing release, both of which run on a marked environment) is no cut in its data: it
// was there before it, and --status words it as its maker's (ownMark).
func TestActivitySweepLeavesAnothersMark(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	dead := goneProcess(t)
	for _, c := range []struct{ kind, more, mark, from string }{
		{activity.KindRestore, `,"snapshot":"20261130090000"`, remote.IncompleteImport, "db"},
		{activity.KindRelease, "", remote.IncompleteRestore, "20261101000000"},
	} {
		base := t.TempDir()
		write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", c.from, c.mark, "it failed or was cut after its first write: its data may be partial", ""), 0o600)
		if err := os.Symlink(filepath.Join("releases", "r1", remote.CodeDir), filepath.Join(base, "current")); err != nil {
			t.Fatal(err)
		}
		record := filepath.Join(base, activity.RecordName(c.kind, dead))
		write(t, record, `{"t":"2026-12-01T14:02:11.412Z","kind":"`+c.kind+`","phase":"start","release":"r2"`+c.more+`,"pid":`+strconv.Itoa(dead)+"}\n", 0o600)
		before := len(activityLines(t, host))
		if out, code := sweepOf(t, env, base); code != 0 || out != "" {
			t.Fatalf("(%d): %q", code, out)
		}
		ls := activityLines(t, host)
		if len(ls) != before+1 || ls[len(ls)-1].Result != activity.ResultCut {
			t.Fatalf("a %s killed on a mark of %s: %d lines more, want its cut", c.kind, c.mark, len(ls)-before)
		}
		if l := ls[len(ls)-1]; l.At == activity.AtData {
			t.Errorf("a %s killed before its switch, on a mark an earlier %s of %s left: cut at %q, %q", c.kind, c.mark, c.from, l.At, l.Msg)
		}
	}
}

// goneProcess is a pid whose process is gone, for a record a killed script left.
func goneProcess(t *testing.T) int {
	t.Helper()
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	return gone.Process.Pid
}

// sweptRecord sweeps base, where a killed operation of kind left its record (started at
// start, its release r2, current r1: cut before its switch), and returns its end.
func sweptRecord(t *testing.T, env []string, host, base, kind string, start time.Time, more string) activity.Line {
	t.Helper()
	dead := goneProcess(t)
	if err := os.Symlink(filepath.Join("releases", "r1", remote.CodeDir), filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	// A stop line staged as the record's own names it by <by>, its pid known only here.
	if rec := filepath.Join(base, remote.SyncStateFile); fileExists(rec) {
		write(t, rec, strings.ReplaceAll(readString(rec), "<by>", activity.RecordID(kind, dead)), 0o600)
	}
	record := filepath.Join(base, activity.RecordName(kind, dead))
	write(t, record, `{"t":"`+activity.Time(start)+`","kind":"`+kind+`","phase":"start"`+more+`,"pid":`+strconv.Itoa(dead)+"}\n", 0o600)
	before := len(activityLines(t, host))
	if out, code := sweepOf(t, env, base); code != 0 || out != "" {
		t.Fatalf("(%d): %q", code, out)
	}
	ls := activityLines(t, host)
	if len(ls) != before+1 || ls[len(ls)-1].Result != activity.ResultCut {
		t.Fatalf("a %s killed: %d lines more, want its cut", kind, len(ls)-before)
	}
	return ls[len(ls)-1]
}

// A full restore cut in its data over a mark there before it (an earlier restore's, whose fix
// runs it again, or an import's) is cut in its data, as --status says: its first write rewrote
// the mark, keeping the first mark's since (markIncomplete), and the mark is its own by its op
// (ownMark).
func TestActivitySweepRestoreOverAnEarlierMark(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	earlier := time.Now().UTC().Add(-time.Hour).Format("2006-01-02 15:04:05")
	for _, c := range []struct{ what, code, from string }{
		{"an earlier restore's mark of the same snapshot", remote.IncompleteRestore, "20261130090000"},
		{"an import's mark", remote.IncompleteImport, "db"},
	} {
		base := t.TempDir()
		write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine(earlier, c.from, c.code, "it failed or was cut after its first write: its data may be partial", ""), 0o600)
		start := time.Now().Add(-time.Minute)
		// The restore's first write marks the environment as its own (snapshot_restore.go), then
		// the restore is killed outright (a reboot) in its data, before its switch.
		if err := markIncomplete(base, "20261130090000", remote.IncompleteRestore, "it failed or was cut after its first write: its data may be partial", "1764597611.3fa2c1", false); err != nil {
			t.Fatal(err)
		}
		mark := remote.ParseMark(readString(filepath.Join(base, remote.SyncIncompleteFile)))
		l := sweptRecord(t, env, host, base, activity.KindRestore, start, `,"op":"1764597611.3fa2c1","release":"r2","snapshot":"20261130090000"`)
		if l.At != activity.AtData {
			t.Errorf("a restore cut in its data over %s (its mark now %s, since %s): cut at %q, %q; want %q", c.what, mark.Code, mark.Since, l.At, l.Msg, activity.AtData)
		}
	}
}

// A --no-code restore killed with its own restore mark left, or with what its stopped pass
// stopped left down, is swept at data or stopped, in words of its own, as --status reads it.
func TestActivitySweepRestoreDataCutWhereStatusSays(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	for _, c := range []struct {
		file, at, words string
	}{
		{remote.SyncIncompleteFile, activity.AtData, "until a restore completes"},
		{remote.SyncStateFile, activity.AtStopped, "with what it stopped down"},
	} {
		base := t.TempDir()
		start := time.Now().Add(-time.Minute)
		switch c.file {
		case remote.SyncIncompleteFile:
			if err := markIncomplete(base, "20261130090000", remote.IncompleteRestore, "it failed or was cut after its first write: its data may be partial", "1764597611.3fa2c1", false); err != nil {
				t.Fatal(err)
			}
		default:
			write(t, filepath.Join(base, c.file), "stop app <by>\n", 0o600)
		}
		l := sweptRecord(t, env, host, base, activity.KindRestoreData, start, `,"op":"1764597611.3fa2c1","release":"r1","snapshot":"20261130090000"`)
		if l.At != c.at || !strings.Contains(l.Msg, c.words) {
			t.Errorf("a --no-code restore cut, %s left: cut at %q, %q; want %q, words with %q", c.file, l.At, l.Msg, c.at, c.words)
		}
	}
}

// A first release killed with nothing current and its activating mark left is swept by its
// failure: taken down past its switch once marked failed (its run step failed, what it started
// down, current removed), before its switch without (killed between its mark and its switch).
func TestActivitySweepFirstReleaseWithNothingCurrent(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	for _, failed := range []bool{true, false} {
		dead := goneProcess(t)
		base := t.TempDir()
		write(t, filepath.Join(base, remote.ActivatingFile), "r1\trelease\t\t\n", 0o600)
		if err := os.MkdirAll(filepath.Join(base, "releases", "r1"), 0o755); err != nil {
			t.Fatal(err)
		}
		if failed {
			write(t, filepath.Join(base, "releases", "r1", remote.FailedFile), "", 0o600)
		}
		record := filepath.Join(base, activity.RecordName(activity.KindRelease, dead))
		write(t, record, `{"t":"2026-12-01T14:02:11.412Z","kind":"release","phase":"start","release":"r1","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
		before := len(activityLines(t, host))
		if out, code := sweepOf(t, env, base); code != 0 || out != "" {
			t.Fatalf("(%d): %q", code, out)
		}
		ls := activityLines(t, host)
		want := activity.AtBefore
		if failed {
			want = activity.AtDown
		}
		if len(ls) != before+1 || ls[len(ls)-1].Result != activity.ResultCut || ls[len(ls)-1].At != want {
			t.Errorf("a first release killed with nothing current (failed %v): %+v, want cut at %q", failed, ls[len(ls)-1], want)
		}
	}
}

// A Go operation's end and its exit are one reading (resultOf) of its error, before its first
// change (a refusal refused, an interrupt cancelled, a wait that gave up busy, whatever its site
// marked, the door's too), and failed in the phase it was in for any other, and for every one
// past its first change: busy exits remote.LockGaveUpExit and nothing else does, whatever exit
// its caller made of the error (failErr's 1 for a wait no site marked, a check's 75).
func TestResultOf(t *testing.T) {
	t.Parallel()
	refusal := report.Refused(errors.New("labels differ"))
	interrupt := fmt.Errorf("%w: nothing copied", errInterrupted)
	busy := lockGaveUp(waitEnded("the release lock"))
	unmarked := fmt.Errorf("%w: nothing copied", waitEnded("the release lock"))
	// A project's load whose ask for the uids ran out, as setUIDs returns it (exitOf), in a
	// load after the check phase's (an import's uid map, the ps a stop starts with).
	load := fmt.Errorf("docker compose ps: %w: nothing imported", &cli.ExitError{Code: 1, Err: fmt.Errorf("the uids of shop/prod: %w", doorSaid("the door gave none", waitRanOut))})
	other := errors.New("docker failed")
	for _, c := range []struct {
		err          error
		changed      bool
		code         int
		result, step string
		exit         int
	}{
		{nil, false, 0, activity.ResultOK, "", 0},
		{nil, true, 0, activity.ResultOK, "", 0},
		{refusal, false, 1, activity.ResultRefused, "", 1},
		// The start gate's failure, as checkStartBinds makes it, marked by the gate (gateBeforeStop).
		{fmt.Errorf("the parent: %w", gateRefusal(&report.Failure{Msg: "nothing started: app's bind leads out"})), false, 1, activity.ResultRefused, "", 1},
		{interrupt, false, 130, activity.ResultCancelled, "", 130},
		// The session's end said in its own words, exit 1 (sessionEnded).
		{fmt.Errorf("%w: nothing imported", sessionEnded{errors.New("the data stopped before its end")}), false, 1, activity.ResultCancelled, "", 1},
		{busy, false, remote.LockGaveUpExit, activity.ResultBusy, "", remote.LockGaveUpExit},
		{unmarked, false, 1, activity.ResultBusy, "", remote.LockGaveUpExit},
		{load, false, 1, activity.ResultBusy, "", remote.LockGaveUpExit},
		// The door's answers, told by its exit and marked again (doorMarked): a refusal of either
		// kind refused, a wait that ran out busy.
		{doorMarked(errors.New("a vet refused"), refusedForNow), false, remote.CheckStartAgain, activity.ResultRefused, "", remote.CheckStartAgain},
		{doorMarked(errors.New("a vet refused"), refusedToFix), false, remote.CheckRefusedExit, activity.ResultRefused, "", remote.CheckRefusedExit},
		{doorMarked(errors.New("the vets' wait"), waitRanOut), false, remote.LockGaveUpExit, activity.ResultBusy, "", remote.LockGaveUpExit},
		{other, false, 1, activity.ResultFailed, "copy", 1},
		{refusal, true, 1, activity.ResultFailed, "copy", 1},
		{interrupt, true, 130, activity.ResultFailed, "copy", 130},
		// Past its first change a wait that gave up is no "nothing changed".
		{busy, true, remote.LockGaveUpExit, activity.ResultFailed, "copy", 1},
		{load, true, 1, activity.ResultFailed, "copy", 1},
	} {
		if r, s, exit := resultOf(c.err, c.changed, "copy", c.code); r != c.result || s != c.step || exit != c.exit {
			t.Errorf("%v (changed %v, exit %d): %s %q exit %d, want %s %q exit %d", c.err, c.changed, c.code, r, s, exit, c.result, c.step, c.exit)
		}
	}
}

// An apply's result: busy where another setup held its lock (nothing applied, whatever else),
// ok with no refusal or failure, refused where refusals stopped it before any change, else
// failed.
func TestApplyResult(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		busy, refused bool
		failures      int
		changed       []string
		want          string
	}{
		{true, false, 0, nil, activity.ResultBusy},
		{false, false, 0, nil, activity.ResultOK},
		{false, false, 0, []string{"space"}, activity.ResultOK},
		{false, true, 0, nil, activity.ResultRefused},
		{false, true, 0, []string{"space"}, activity.ResultFailed},
		{false, false, 1, nil, activity.ResultFailed},
	} {
		if got := applyResult(c.busy, c.refused, c.failures, c.changed); got != c.want {
			t.Errorf("busy %v, refused %v, %d failures, changed %q: %s, want %s", c.busy, c.refused, c.failures, c.changed, got, c.want)
		}
	}
}

// A reset is swept in its wipe only when the wipe's file names it (its sync's id): beside
// another reset's wipe, whose files or mark name that one, it was cut before its claim.
func TestActivitySweepOfAResetBesideAnothersWipe(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	const other = "1764500000.000001"
	for _, c := range []struct {
		what  string
		files map[string]string
	}{
		{"another reset's files", map[string]string{remote.SyncWipingFile: other + "\n", remote.SyncStartedFile: "vm1:prod " + other + "\n"}},
		{"another reset's mark, its files settled", map[string]string{remote.SyncWipingFile: other + "\n", remote.SyncIncompleteFile: remote.IncompleteLine("2026-11-30 09:00:00", "vm1:prod", remote.IncompleteCopy, "the reset from vm1:prod was cut in its wipe", other)}},
		{"another reset's settled mark", map[string]string{remote.SyncWipingFile: other + "\n", remote.SyncIncompleteFile: remote.IncompleteLine("2026-11-30 09:00:00", "vm1:prod", remote.IncompleteSettled, "a sync's holder ended before it decided: the data may be anything from untouched to complete", other)}},
	} {
		base := t.TempDir()
		for name, text := range c.files {
			write(t, filepath.Join(base, name), text, 0o600)
		}
		l := sweptRecord(t, env, host, base, activity.KindReset, time.Now().Add(-time.Minute), `,"op":"1764597611.3fa2c1","parent":"vm1:prod"`)
		if l.At != activity.AtBefore {
			t.Errorf("a reset killed before its claim beside %s: swept at %q (%q), want %q", c.what, l.At, l.Msg, activity.AtBefore)
		}
	}
}

// A start never replaces a record: one under its name already, an earlier process's of the same
// pid, is ended cut with no place first, for a script's start and a Go operation's alike
// (endEarlier); with none there, nothing is written.
func TestEndEarlierRecord(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	g := activity.Log{Path: filepath.Join(dir, "activity.log")}
	write(t, g.Path, "", 0o600)
	pid := goneProcess(t)
	record := filepath.Join(dir, activity.RecordName(activity.KindSnapshotRemove, pid))
	endEarlier(g, record)
	if got := readString(g.Path); got != "" {
		t.Fatalf("no record, yet the log has %q", got)
	}
	write(t, record, "", 0o600)
	if err := activity.WriteRecord(record, activity.Line{T: activity.Time(time.Now()), Op: "1764597611.000001", Kind: activity.KindSnapshotRemove, Phase: activity.PhaseStart, Env: "shop/prod", Pid: pid}); err != nil {
		t.Fatal(err)
	}
	endEarlier(g, record)
	var ends []activity.Line
	for _, raw := range strings.Split(strings.TrimSpace(readString(g.Path)), "\n") {
		if e := activity.Parse(raw); e.Parsed && e.Line.Phase == activity.PhaseEnd {
			ends = append(ends, e.Line)
		}
	}
	if len(ends) != 1 || ends[0].Result != activity.ResultCut || ends[0].At != "" || ends[0].Op != "1764597611.000001" || fileExists(record) {
		t.Errorf("an earlier record under the name: ends %+v, record left %v", ends, fileExists(record))
	}
}

// An export, an import, a push or a release killed outright on a partly synced child, having
// stopped nothing, is swept before: the stop lines left name the sync's holder's record, never
// the cut's, whether the sync owns them by its own lines or not (a partial's endWriters writes
// none), and, a data hook's export or a push, whatever its op (a hook's operation shares its
// sync's; a release that syncs does too, and that sync's mark is its own).
func TestActivitySweepACutUnderASyncsMarkOwnsNoStopOfThatSync(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	const sync = "1764500000.000001"
	for _, c := range []struct {
		kind, more string
		hook       bool
	}{
		{activity.KindExport, `,"service":"db"`, true},
		{activity.KindImport, `,"service":"db"`, true},
		{activity.KindPush, `,"child":"vm2:dev"`, true},
		{activity.KindRelease, `,"release":"r2"`, false},
	} {
		ops := []string{"1764597611.3fa2c1"}
		if c.hook {
			ops = append(ops, sync)
		}
		for _, record := range []string{
			"stop db sync.1\nstop app sync.1\nown " + sync + " db\nown " + sync + " app\n",
			"stop db sync.1\nstop app sync.1\n",
		} {
			for _, op := range ops {
				base := t.TempDir()
				// What a sync whose copy failed leaves, as its own end writes it.
				write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "vm1:prod", remote.IncompleteCopy, "the copy from vm1:prod was cut: the data is partly the parent's, partly what it was", sync), 0o600)
				write(t, filepath.Join(base, remote.SyncStateFile), record, 0o600)
				l := sweptRecord(t, env, host, base, c.kind, time.Now().Add(-time.Minute), `,"op":"`+op+`"`+c.more)
				if l.At != activity.AtBefore || l.Mark != "" {
					t.Errorf("a %s of op %s killed where a partial sync's stops stay down under its mark (%q): at %q, mark %q, %q; want %q, the stops the sync's by their stopper", c.kind, op, record, l.At, l.Mark, l.Msg, activity.AtBefore)
				}
			}
		}
	}
}

// A removal's cut says what went, from its record's ids removed so far, as its other ends do:
// "nothing removed", or "after it removed <ids>".
func TestActivitySweepARemovalsCutSaysWhatWent(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	for _, c := range []struct{ more, want string }{
		{``, "nothing removed"},
		{`,"changed":["20261201000000"]`, "removed 20261201000000"},
	} {
		l := sweptRecord(t, env, host, t.TempDir(), activity.KindSnapshotRemove, time.Now().Add(-time.Minute), `,"op":"1764597611.3fa2c1"`+c.more)
		if strings.Contains(l.Msg, "  ") || !strings.Contains(l.Msg, c.want) {
			t.Errorf("a removal killed with %q in its record says %q; want it to say %q, as its other ends do", c.more, l.Msg, c.want)
		}
	}
}

// The server's own operations keep their records beside server.yaml, in a directory of their
// own: the sweep of any environment's lock holder ends one whose process is gone as cut, worded
// from its record alone with the server's empty env, and leaves one still running and the
// directory.
func TestActivitySweepServerRecords(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	var home string
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "DEVOPSY_HOME="); ok {
			home = v
		}
	}
	dir := filepath.Join(home, destroyRecordsDir, serverRecordsDir)
	// A sweep where no server operation ever started makes no directory: the destroys' records'
	// one goes once empty.
	if out, code := sweepOf(t, env, t.TempDir()); code != 0 || out != "" || fileExists(filepath.Dir(dir)) {
		t.Fatalf("a sweep with no records (%d): %q, %s made", code, out, filepath.Dir(dir))
	}
	dead := goneProcess(t)
	write(t, filepath.Join(dir, activity.RecordName(activity.KindGC, dead)), `{"t":"2026-12-01T14:00:00.000Z","op":"1.a","kind":"gc","phase":"start","pid":`+strconv.Itoa(dead)+`,"changed":["3 one-offs"]}`+"\n", 0o600)
	// One running: its lock held by this test.
	live := filepath.Join(dir, activity.RecordName(activity.KindProjectUserAdd, os.Getpid()))
	write(t, live, `{"kind":"project-user-add","phase":"start","pid":`+strconv.Itoa(os.Getpid())+`,"for":"shop"}`+"\n", 0o600)
	f, err := os.Open(live)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if out, code := sweepOf(t, env, t.TempDir()); code != 0 || out != "" {
		t.Fatalf("(%d): %q", code, out)
	}
	ls := activityLines(t, host)
	if len(ls) != 1 || ls[0].Kind != activity.KindGC || ls[0].Result != activity.ResultCut || ls[0].Env != "" ||
		ls[0].Msg != "the server's clean-up was cut off, after it removed 3 one-offs" {
		t.Errorf("the sweep's lines: %+v", ls)
	}
	if !fileExists(live) || !fileExists(dir) {
		t.Errorf("the running record or its directory went")
	}
}

// records makes and prints where a destroy of an environment keeps its record, beside
// server.yaml, one directory per environment, kept from other users, and with --pid the
// destroy's own record in it, under its .new name, so no rmdir takes the directory away before
// the destroy's start; with no log, it prints nothing; an environment of another form is a
// usage error. A set of a destroy's place takes its places only, and an end the one place an end
// gives, made-again.
func TestActivityWriteRecords(t *testing.T) {
	t.Parallel()
	env, _ := activityHost(t)
	var home string
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "DEVOPSY_HOME="); ok {
			home = v
		}
	}
	for env2, want := range map[string]string{"shop/prod": "shop.prod", "shop/eu/prod": "shop.eu.prod"} {
		out, code := activityWrite(t, env, "records", "--env", env2)
		dir := filepath.Join(home, destroyRecordsDir, want)
		if fi, err := os.Stat(dir); code != 0 || out != dir+"\n" || err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("records of %s (%d): %q, want %s made", env2, code, out, dir)
		}
	}
	if out, code := activityWrite(t, env, "records", "--env", "shop/prod", "--pid", "4242"); code != 0 ||
		!fileExists(filepath.Join(strings.TrimSpace(out), activity.RecordName(activity.KindDestroy, 4242)+activity.NewSuffix)) {
		t.Errorf("records with its pid (%d): %q, its .new record not made", code, out)
	}
	if err := os.Remove(filepath.Join(home, destroyRecordsDir, "shop.prod")); err == nil {
		t.Errorf("the records' directory, holding the destroy's .new record, was removable")
	}
	for _, bad := range []string{"shop", "shop/../prod", "a/b/c/d", "shop/.prod", "Shop/prod"} {
		if out, code := activityWrite(t, env, "records", "--env", bad); code != 2 {
			t.Errorf("records of %q (%d): %q", bad, code, out)
		}
	}
	off := []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "DEVOPSY_HOME=" + t.TempDir()}
	if out, code := activityWrite(t, off, "records", "--env", "shop/prod"); code != 0 || out != "" {
		t.Errorf("records with no log (%d): %q", code, out)
	}
	record := filepath.Join(t.TempDir(), activity.RecordName(activity.KindDestroy, 4242))
	write(t, record, `{"kind":"destroy","phase":"start","env":"shop/prod","pid":4242}`+"\n", 0o600)
	if _, code := activityWrite(t, env, "set", "at", activity.AtDestroying, "--record", record); code != 0 {
		t.Errorf("set at %s (%d)", activity.AtDestroying, code)
	}
	if l, _ := activity.ReadRecord(record); l.At != activity.AtDestroying {
		t.Errorf("the record after its set: %+v", l)
	}
	if _, code := activityWrite(t, env, "set", "at", activity.AtSwitch, "--record", record); code != 2 {
		t.Errorf("set at %s (%d)", activity.AtSwitch, code)
	}
	for _, at := range []string{activity.AtRemoving, activity.AtRemoved} {
		if _, code := activityWrite(t, env, "set", "at", at, "--record", record); code != 0 {
			t.Errorf("set at %s (%d)", at, code)
		}
	}
	if _, code := activityWrite(t, env, "end", "--record", record, "--result", activity.ResultOK, "--at", activity.AtRemoved); code != 2 {
		t.Errorf("end at %s (%d)", activity.AtRemoved, code)
	}
}

// A project user's start is asked of the door once its record is made (startOn, through
// Log.Ask): where there is no door or no log (activity.ErrNoLog) the record goes and the
// writer exits ActivityOffExit, its script then ending nothing; any other failure keeps the
// record for its end to ask, and an answer writes nothing more here.
func TestProjectUsersStartAsksTheDoor(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		answer error
		code   int
		kept   bool
	}{
		{nil, 0, true},
		{activity.ErrNoLog, remote.ActivityOffExit, false},
		{errors.New("the door's turn ran out"), 0, true},
	} {
		record := filepath.Join(t.TempDir(), activity.RecordName(activity.KindRelease, 4242))
		write(t, record+activity.NewSuffix, "", 0o600)
		var asked []activity.Line
		g := activity.Log{Ask: func(b []byte) error {
			var l activity.Line
			if err := json.Unmarshal(b, &l); err != nil {
				t.Error(err)
			}
			asked = append(asked, l)
			return c.answer
		}}
		code := startOn(g, activity.KindRelease, map[string]string{"record": record, "pid": "4242", "env": "shop/prod"})
		if code != c.code || fileExists(record) != c.kept || len(asked) != 1 || asked[0].Phase != activity.PhaseStart || asked[0].Env != "shop/prod" || asked[0].Pid != 4242 {
			t.Errorf("answered %v: exit %d, record kept %v, asked %+v", c.answer, code, fileExists(record), asked)
		}
	}
}

// A line names the login that wrote it, whatever login the server's deploy user has: the deploy
// user's record takes any login an address takes (setup.ParseDeployUser, remote.LoginName), and a
// script's lines are that user's.
func TestALineKeepsItsWritersLogin(t *testing.T) {
	t.Parallel()
	for _, login := range []string{"deploy", "Deploy", "deploy.User", "1deploy", "déploy", strings.Repeat("d", 40)} {
		if name, err := setup.ParseDeployUser(setup.DeployUserText(login), remote.LoginName); err != nil || name != login {
			t.Fatalf("the deploy user's record refuses %q: %v", login, err)
		}
		l := activity.Formed(activity.Line{Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod", User: login})
		if l.User != login {
			t.Errorf("a line the deploy user %q wrote has user %q", login, l.User)
		}
	}
}

// A line keeps the environment it is of, whatever names its owners take: a project's, an
// instance's and an environment's name have no cap of their own (remote.ValidName,
// remote.ValidEnvName), only their whole, a claim's file name (uids.EnvOwner, 255 bytes).
func TestALineKeepsALongNamesEnvironment(t *testing.T) {
	t.Parallel()
	long := "feature-" + strings.Repeat("a", 60)
	if _, err := uids.EnvOwner("shop", "", long); err != nil || !remote.ValidEnvName(long) {
		t.Fatalf("an environment's name of %d bytes is refused by its owners: %v", len(long), err)
	}
	env := "shop/" + long
	if l := activity.Formed(activity.Line{Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: env}); l.Env != env {
		t.Errorf("a deploy user's line of an environment whose name has %d bytes has env %q", len(long), l.Env)
	}
	if _, err := activity.Claimed(activity.Line{Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: env}, "shop"); err != nil {
		t.Errorf("a project user's line of an environment whose name has %d bytes: %v", len(long), err)
	}
}
