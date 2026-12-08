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
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// destroysOf is where the destroys of s's env keep their records, beside server.yaml.
func destroysOf(s *syncSetup, env string) string {
	for _, e := range s.env {
		if v, ok := strings.CutPrefix(e, "DEVOPSY_HOME="); ok {
			return filepath.Join(v, destroyRecordsDir, "shop."+env)
		}
	}
	s.t.Fatal("no DEVOPSY_HOME")
	return ""
}

// A destroy writes its start and its end, its record beside server.yaml, whose directory goes
// once its end is written; nothing at the environment is an end ok too (its uid freed). A plain
// devopsy directory where the environment would be is refused, nothing changed, and a failure in
// its data step failed in it, never cancelled or "nothing changed".
func TestActivityOfADestroy(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	before := len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code != 0 {
		t.Fatalf("destroy (%d):\n%s", code, out)
	}
	if got := opsSummary(t, activityLines(t, host), before); strings.Join(got, "\n") != "destroy start | destroy end ok" {
		t.Errorf("a destroy's lines: %q", got)
	}
	ls := activityLines(t, host)
	if l := ls[len(ls)-1]; l.Env != "shop/prod" || l.Msg != "the environment destroyed" {
		t.Errorf("its end %+v", l)
	}
	if dir := destroysOf(s, "prod"); fileExists(dir) {
		t.Errorf("its records' directory %s stayed", dir)
	}
	before = len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code != 0 {
		t.Fatalf("destroy of nothing (%d):\n%s", code, out)
	}
	if e := syncEnd(activityLines(t, host)[before:], activity.KindDestroy, "shop/prod"); e == nil || e.Result != activity.ResultOK {
		t.Errorf("a destroy of nothing ends %+v", e)
	}
	write(t, filepath.Join(s.root, "shop", "prod", ".devopsy", "config.yaml"), "", 0o644)
	before = len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code == 0 {
		t.Fatalf("a destroy of a plain directory went through:\n%s", out)
	}
	if e := syncEnd(activityLines(t, host)[before:], activity.KindDestroy, "shop/prod"); e == nil || e.Result != activity.ResultRefused {
		t.Errorf("a destroy of a plain directory ends %+v", e)
	}
	if err := os.RemoveAll(filepath.Join(s.root, "shop", "prod")); err != nil {
		t.Fatal(err)
	}
	s.releaseProd(nil)
	before = len(activityLines(t, host))
	if out, code := s.run([]string{"FAIL_DESTROY=1"}, "@prod", "--destroy", "--yes"); code == 0 {
		t.Fatalf("a destroy whose data step fails went through:\n%s", out)
	}
	if e := syncEnd(activityLines(t, host)[before:], activity.KindDestroy, "shop/prod"); e == nil || e.Result != activity.ResultFailed || e.Step != "data" || strings.Contains(e.Msg, "nothing changed") {
		t.Errorf("a destroy whose data step fails ends %+v", e)
	}
}

// A destroy killed outright leaves its record beside server.yaml, locked by nothing: the next
// destroy of the environment ends it as cut, where it was by what it left (the environment
// there, before its gate or past it, its record's at; moved aside by its pid; or gone), before
// its own start, and what it left moved aside goes as a note in the next one's operation.
func TestActivityOfACutDestroy(t *testing.T) {
	t.Parallel()
	for _, at := range []string{activity.AtBefore, activity.AtDestroying, activity.AtRemoving, activity.AtRemoved} {
		t.Run(at, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			s.releaseProd(nil)
			base := filepath.Join(s.root, "shop", "prod")
			dead := goneProcess(t)
			gated := `,"at":"` + activity.AtDestroying + `"`
			switch at {
			case activity.AtBefore:
				gated = ""
			case activity.AtRemoving:
				if err := os.Rename(base, base+".rm."+strconv.Itoa(dead)); err != nil {
					t.Fatal(err)
				}
			case activity.AtRemoved:
				if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code != 0 {
					t.Fatalf("destroy (%d):\n%s", code, out)
				}
			}
			dir := destroysOf(s, "prod")
			write(t, filepath.Join(dir, activity.RecordName(activity.KindDestroy, dead)),
				`{"t":"`+activity.Time(time.Now().Add(-time.Minute))+`","op":"1764597611.3fa2c1","kind":"destroy","phase":"start","env":"shop/prod"`+gated+`,"pid":`+strconv.Itoa(dead)+"}\n", 0o600)
			before := len(activityLines(t, host))
			if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code != 0 {
				t.Fatalf("the next destroy (%d):\n%s", code, out)
			}
			ls := activityLines(t, host)[before:]
			if len(ls) < 3 || ls[0].Pid != dead || ls[0].Result != activity.ResultCut || ls[0].At != at || ls[0].Op != "1764597611.3fa2c1" {
				t.Fatalf("the cut destroy's end, before the next one's start: %+v", ls)
			}
			if nothing := strings.Contains(ls[0].Msg, "nothing changed"); nothing != (at == activity.AtBefore) {
				t.Errorf("a destroy cut %s says %q", at, ls[0].Msg)
			}
			moved := notesOf(ls, activity.KindMovedRemoved, "shop/prod")
			if (at == activity.AtRemoving) != (len(moved) == 1) || len(moved) == 1 && moved[0].Pid != ls[1].Pid {
				t.Errorf("cut %s: moved-removed notes %+v, the next destroy's pid %d", at, moved, ls[1].Pid)
			}
			if e := syncEnd(ls, activity.KindDestroy, "shop/prod"); e == nil || e.Result != activity.ResultOK || e.Pid != ls[1].Pid || e.At != "" {
				t.Errorf("the next destroy ends %+v", e)
			}
			if fileExists(dir) {
				t.Errorf("the records' directory %s stayed", dir)
			}
		})
	}
}

// --activity lists a destroy's record beside server.yaml as it lists any open operation: cut,
// its process gone.
func TestActivityViewListsADestroysRecord(t *testing.T) {
	t.Parallel()
	s, _ := activitySetup(t)
	s.releaseProd(nil)
	dead := goneProcess(t)
	write(t, filepath.Join(destroysOf(s, "prod"), activity.RecordName(activity.KindDestroy, dead)),
		`{"t":"`+activity.Time(time.Now().Add(-time.Minute))+`","op":"1764597611.3fa2c1","kind":"destroy","phase":"start","env":"shop/prod","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
	out, code := s.run(nil, "@prod", "--activity", "--json")
	if code != 0 || !strings.Contains(out, `"kind":"destroy"`) {
		t.Errorf("--activity (%d) lists no destroy's record:\n%s", code, out)
	}
}

// A destroy whose session went while it waited for its locks changed nothing: its gate's go
// never came. Its end says so, cancelled, or, its script gone with the session (as sshd's
// hangup ends one), the next destroy's sweep does, cut before it held its locks.
func TestActivityOfADestroyCancelledAtItsGate(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	// A release lock held by another session: flock -n 9 fails, and the wait lasts until the
	// busy file goes.
	busy := filepath.Join(t.TempDir(), "busy")
	write(t, busy, "", 0o644)
	s.fake("flock", "#!/bin/sh\n"+testfile.Waits+"if [ -e \"$FAKE_LOCK_BUSY\" ]; then\n  case \"$*\" in\n    '-n 9') exit 1 ;;\n    '-w '*' 9') waitGone \"$FAKE_LOCK_BUSY\" ;;\n  esac\nfi\nexit 0\n")
	before := len(activityLines(t, host))
	cmd, said := s.start([]string{"FAKE_LOCK_BUSY=" + busy}, nil, "@prod", "--destroy", "--yes")
	defer os.Remove(busy)
	for start := time.Now(); !strings.Contains(said.String(), "waiting for the release running on"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the destroy never waited for the release lock:\n%s", said.String())
		}
	}
	records, _ := filepath.Glob(filepath.Join(destroysOf(s, "prod"), activity.RecordPrefix+activity.KindDestroy+".*[0-9]"))
	if len(records) != 1 {
		t.Fatalf("the destroy's record: %v", records)
	}
	pid, _ := strconv.Atoi(records[0][strings.LastIndex(records[0], ".")+1:])
	_ = cmd.Process.Signal(syscall.SIGINT)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(startWait):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("the interrupted destroy went on:\n%s", said.String())
	}
	os.Remove(busy)
	for start := time.Now(); syscall.Kill(pid, 0) == nil; time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the destroy's script %d went on", pid)
		}
	}
	if e := syncEnd(activityLines(t, host)[before:], activity.KindDestroy, "shop/prod"); e == nil {
		if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code != 0 {
			t.Fatalf("the next destroy (%d):\n%s", code, out)
		}
	}
	ls := activityLines(t, host)[before:]
	var e *activity.Line
	for i, l := range ls {
		if l.Phase == activity.PhaseEnd && l.Pid == pid {
			e = &ls[i]
		}
	}
	if e == nil || !(e.Result == activity.ResultCancelled || e.Result == activity.ResultCut && e.At == activity.AtBefore) || !strings.Contains(e.Msg, "nothing changed") {
		t.Errorf("a destroy whose session went at its gate ends %+v:\n%s", e, said.String())
	}
}

// --destroy --purge notes the project's directory it removes once no environment is left in it,
// in the destroy's op, with what that level held (its .env, the images its removals left); one
// in a directory the deploy user cannot change is emptied and stays, a note of its own.
func TestActivityOfAPurge(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	purge := func(held func(), want activity.Line) {
		t.Helper()
		s.releaseProd(nil)
		held()
		before := len(activityLines(t, host))
		if out, code := s.run(nil, "@prod", "--destroy", "--yes", "--purge"); code != 0 {
			t.Fatalf("--destroy --purge (%d):\n%s", code, out)
		}
		ls := activityLines(t, host)[before:]
		notes := notesOf(ls, want.Kind, "shop/")
		if len(notes) != 1 || notes[0].Op != ls[0].Op || !slices.Equal(notes[0].Changed, want.Changed) || notes[0].Msg != want.Msg {
			t.Errorf("the purge's %s notes %+v, the destroy's start %+v", want.Kind, notes, ls[0])
		}
	}
	project := filepath.Join(s.root, "shop")
	purge(func() { write(t, filepath.Join(project, ".env"), "REGION=eu\n", 0o600) },
		activity.Line{Kind: activity.KindLeftoverRemoved, Changed: []string{activity.LeftoverEnv}, Msg: "shop/ removed with its .env: no environment is left in it"})
	if fileExists(project) {
		t.Fatalf("--purge left %s", project)
	}
	purge(func() { write(t, filepath.Join(project, remote.ImagesLeftFile), "x\tshop\tprod\tshop-gone:1\n", 0o600) },
		activity.Line{Kind: activity.KindLeftoverRemoved, Changed: []string{activity.LeftoverImages}, Msg: "shop/ removed with its list of images left for a later pruning: no environment is left in it"})
	purge(func() {
		write(t, filepath.Join(project, ".env"), "REGION=eu\n", 0o600)
		if err := os.Chmod(s.root, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(s.root, 0o755) })
	}, activity.Line{Kind: activity.KindLeftoverEmptied, Changed: []string{activity.LeftoverEnv}, Msg: "shop/ emptied of its .env: no environment is left in it, and it stays, in a directory not this user's"})
	if !fileExists(project) || fileExists(filepath.Join(project, ".env")) {
		t.Errorf("--purge in a directory not the deploy user's did not empty %s and keep it", project)
	}
}

// A --releases remove writes its start, the ids asked, and its end, the ids removed; a removal
// the server's check refuses (a release current by the time it holds the image lock) is refused
// by the code the script reads, its record naming nothing removed, and the ids that went are
// its record's as each goes, so a cut names them.
func TestActivityOfAReleasesRemoval(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	first := strings.TrimPrefix(s.current("prod"), "releases/")
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	before := len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--releases", "remove", first, "--yes"); code != 0 {
		t.Fatalf("--releases remove (%d):\n%s", code, out)
	}
	ls := activityLines(t, host)[before:]
	if got := strings.Join(opsSummary(t, ls, 0), "\n"); got != "releases-remove start | releases-remove end ok" {
		t.Errorf("a removal's lines: %q", got)
	}
	if len(ls) != 2 || strings.Join(ls[0].Changed, " ") != first || strings.Join(ls[1].Changed, " ") != first || ls[1].Msg != "releases "+first+" removed" {
		t.Errorf("its start and end: %+v", ls)
	}
	// The server's own check, as the script runs it: its record's, made once no release's sweep
	// would end it.
	old := strings.TrimPrefix(s.current("prod"), "releases/")
	s.releaseProd(nil)
	cur := strings.TrimPrefix(s.current("prod"), "releases/")
	record := filepath.Join(base, activity.RecordName(activity.KindReleasesRemove, 4242))
	write(t, record, `{"kind":"releases-remove","phase":"start","env":"shop/prod","pid":4242}`+"\n", 0o600)
	imgs := func(ids ...string) int {
		cmd := exec.Command(binary, append([]string{imagesFlag, "--name", "shop-prod", "remove-releases", base}, ids...)...)
		cmd.Dir = filepath.Join(base, "current")
		cmd.Env = append(append([]string{}, s.env...), remote.CheckCodesEnv+"=1", remote.StopperEnv+"="+activity.RecordID(activity.KindReleasesRemove, 4242))
		_ = cmd.Run()
		return cmd.ProcessState.ExitCode()
	}
	if code := imgs(cur); code != remote.CheckRefusedExit {
		t.Errorf("a removal of the current release exits %d, want %d", code, remote.CheckRefusedExit)
	}
	if l, _ := activity.ReadRecord(record); len(l.Changed) != 0 {
		t.Errorf("a refused removal's record: %+v", l)
	}
	if code := imgs(old); code != 0 {
		t.Fatalf("a removal of %s (%d)", old, code)
	}
	if l, _ := activity.ReadRecord(record); strings.Join(l.Changed, " ") != old {
		t.Errorf("the record after %s went: %+v", old, l)
	}
}

// An activation's pruning notes each release it removes past keep as it goes, in the release's
// op and pid, so a pruning cut midway leaves the notes of what went; a release whose fetch was
// cut off, recovered by the next script that takes the image lock, is a note too.
func TestActivityOfPruningAndRecovery(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	var old []string
	for range 2 {
		s.releaseProd(nil)
		old = append(old, strings.TrimPrefix(s.current("prod"), "releases/"))
	}
	s.envConfig("prod", "{releases: {keep: 1}}")
	before := len(activityLines(t, host))
	s.releaseProd(nil)
	ls := activityLines(t, host)[before:]
	pruned := notesOf(ls, activity.KindPruned, "shop/prod")
	start := ls[slices.IndexFunc(ls, func(l activity.Line) bool { return l.Kind == activity.KindRelease })]
	var went []string
	for _, n := range pruned {
		if len(n.Changed) != 1 || n.Op != start.Op || n.Pid != start.Pid {
			t.Errorf("a pruning's note %+v, the release's start %+v", n, start)
		}
		went = append(went, n.Changed...)
	}
	slices.Sort(went)
	if !slices.Equal(went, old) {
		t.Errorf("the pruning noted %v, want %v", went, old)
	}
	base := filepath.Join(s.root, "shop", "prod")
	cut := filepath.Join(base, "releases", "29991231235959")
	write(t, filepath.Join(cut, images.FetchingFile), "", 0o644)
	before = len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--releases", "remove", "29991231235959", "--yes"); code != 0 {
		t.Fatalf("--releases remove (%d):\n%s", code, out)
	}
	ls = activityLines(t, host)[before:]
	recovered := notesOf(ls, activity.KindFetchRecovered, "shop/prod")
	if len(recovered) != 1 || recovered[0].Release != "29991231235959" || recovered[0].Pid != ls[0].Pid {
		t.Errorf("the recovery's notes %+v, the removal's start %+v", recovered, ls[0])
	}
}
