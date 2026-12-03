package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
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
// (remote.ActivitySweep): given what --status reads of a cut there (remote.CutLines). Its exit
// code and what it said.
func sweepOf(t *testing.T, env []string, base string) (string, int) {
	t.Helper()
	cmd := exec.Command("sh", "-c", "{\n"+remote.CutLines("false")+"} 2>/dev/null | \"$0\" "+remote.ActivityWriteFlag+` sweep "$base"`, binary)
	cmd.Env = append(slices.Clone(env), "base="+base)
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
// end carries; the end is written once, silent, from the record; and with no log, the start
// exits ActivityOffExit with no record made.
func TestActivityWriteAnOperation(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	base := t.TempDir()
	record := filepath.Join(base, activity.RecordName(activity.KindRollback, 4242))
	write(t, record+activity.NewSuffix, "", 0o600)
	steps := [][]string{
		{"start", activity.KindRollback, "--record", record, "--pid", "4242", "--env", "shop/prod"},
		{"set", "release", "20261201140023", "--record", record},
		{"end", "--record", record, "--result", activity.ResultFailed, "--step", "prepare", "--exit", "3"},
		{"end", "--record", record, "--result", activity.ResultCut},
	}
	for _, args := range steps {
		if out, code := activityWrite(t, env, args...); code != 0 || out != "" {
			t.Fatalf("%v (%d): %q", args, code, out)
		}
	}
	ls := activityLines(t, host)
	if len(ls) != 2 || ls[0].Phase != activity.PhaseStart || ls[0].Pid != 4242 || ls[0].Op != "1764597611.3fa2c1" || ls[0].V != binaryVersion(t) ||
		ls[1].Phase != activity.PhaseEnd || ls[1].Result != activity.ResultFailed || ls[1].Release != "20261201140023" || ls[1].Step != "prepare" ||
		ls[1].Exit == nil || *ls[1].Exit != 3 || ls[1].Pid != 4242 || ls[1].Took == nil {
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
// (ownMark: its kind's, written since it started), with what it stopped down, or before its
// switch; a record still locked stays, and so does a new or
// taken name whose lock is held, while those whose lock is free go with no line.
func TestActivityWriteSweep(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	dead := gone.Process.Pid
	// A sync's mark, written since the release started, and one from before it.
	mark := remote.IncompleteLine("2026-12-01 14:02:11", "prod", remote.IncompleteCopy, "its copy was cut")
	older := remote.IncompleteLine("2026-11-30 09:00:00", "prod", remote.IncompleteCopy, "its copy was cut")
	for _, c := range []struct {
		release, activating, current string
		file, text                   string // another file of the environment's
		at, prev                     string
	}{
		{"r2", "r2\trelease\tr1\t\n", "r2", "", "", activity.AtSwitch, ""},
		{"r2", "r1\trestart\tr2\t\n", "r1", "", "", activity.AtRestart, "r1"},
		{"r2", "", "r1", "", "", activity.AtBefore, ""},
		{"r2", "r0\trollback\tr1\t\n", "r2", "", "", "", ""},
		// A mark whose release never became current is no cut past a switch (--status says none):
		// killed between the mark and its switch, or the restart's mark and the switch back.
		{"r2", "r2\trelease\tr1\t\n", "r1", "", "", activity.AtBefore, ""},
		{"r2", "r1\trestart\tr2\t\n", "r2", "", "", "", ""},
		// Before its switch, its data left marked, or what it stopped left down.
		{"r2", "", "r1", remote.SyncIncompleteFile, mark, activity.AtData, ""},
		{"r2", "", "r1", remote.SyncIncompleteFile, older, activity.AtBefore, ""},
		{"r2", "", "r1", remote.SyncStateFile, "stop app\n", activity.AtStopped, ""},
	} {
		base := t.TempDir()
		if c.activating != "" {
			write(t, filepath.Join(base, remote.ActivatingFile), c.activating, 0o600)
		}
		if c.file != "" {
			write(t, filepath.Join(base, c.file), c.text, 0o600)
		}
		if err := os.Symlink(filepath.Join("releases", c.current, remote.CodeDir), filepath.Join(base, "current")); err != nil {
			t.Fatal(err)
		}
		record := filepath.Join(base, activity.RecordName(activity.KindRelease, dead))
		write(t, record, `{"t":"2026-12-01T14:02:11.412Z","kind":"release","phase":"start","release":"`+c.release+`","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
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
	for _, p := range []string{mine, left, newLeft} {
		write(t, p, "", 0o600)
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
	if !fileExists(held) || !fileExists(mine) || fileExists(left) || fileExists(newLeft) || len(activityLines(t, host)) != before {
		t.Errorf("held %v, a live taker's %v, a gone taker's %v, a gone start's %v; %d lines more", fileExists(held), fileExists(mine), fileExists(left), fileExists(newLeft), len(activityLines(t, host))-before)
	}
}

// A note is a line alone, in its script's operation (its pid): an upload's carries what the
// release's record says of its checkout.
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
		!strings.Contains(ls[0].Msg, "from main at 0123456789ab") {
		t.Errorf("%+v", ls)
	}
	for _, args := range [][]string{{}, {"later"}, {"start", "nothing", "--record", "x", "--pid", "2"}, {"end", "--record", "x", "--result", "maybe"}, {"note", activity.KindRelease}, {"set", "step", "x", "--record", "y"}} {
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
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	dead := gone.Process.Pid
	for _, c := range []struct{ kind, more, mark, from string }{
		{activity.KindRestore, `,"snapshot":"20261130090000"`, remote.IncompleteImport, "db"},
		{activity.KindRelease, "", remote.IncompleteRestore, "20261101000000"},
	} {
		base := t.TempDir()
		write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", c.from, c.mark, "it failed or was cut after its first write: its data may be partial"), 0o600)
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
