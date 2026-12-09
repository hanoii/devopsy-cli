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
	"github.com/hanoii/devopsy-cli/internal/cli"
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

// destroyEndOf is the end among ls of the destroy pid ran, nil with none.
func destroyEndOf(ls []activity.Line, pid int) *activity.Line {
	for i, l := range ls {
		if l.Kind == activity.KindDestroy && l.Phase == activity.PhaseEnd && l.Pid == pid {
			return &ls[i]
		}
	}
	return nil
}

// destroyRecordPid is the pid of the one destroy whose record is beside s's server.yaml for env,
// its script's.
func destroyRecordPid(t *testing.T, s *syncSetup, env string) int {
	t.Helper()
	records, _ := filepath.Glob(filepath.Join(destroysOf(s, env), activity.RecordPrefix+activity.KindDestroy+".*[0-9]"))
	if len(records) != 1 {
		t.Fatalf("the destroy's record: %v", records)
	}
	pid, _ := strconv.Atoi(records[0][strings.LastIndex(records[0], ".")+1:])
	return pid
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
// destroy of the environment ends it as cut once it holds its locks (or at once with no
// environment to lock), where it was by its own progress, its record's at, whatever another
// did to the directory since (here removed it), the one place read from the disk its own move
// aside still there; what it left moved aside goes as a note in the next one's operation.
func TestActivityOfACutDestroy(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, at, want string
		gone, moved    bool
	}{
		{name: "before", want: activity.AtBefore},
		{name: "before, removed since", want: activity.AtBefore, gone: true},
		{name: "destroying", at: activity.AtDestroying, want: activity.AtDestroying},
		{name: "removing", at: activity.AtRemoving, want: activity.AtRemoving},
		{name: "moved aside", at: activity.AtRemoving, want: activity.AtMovedAside, moved: true},
		{name: "removed", at: activity.AtRemoved, want: activity.AtRemoved, gone: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			s.releaseProd(nil)
			base := filepath.Join(s.root, "shop", "prod")
			dead := goneProcess(t)
			switch {
			case c.moved:
				if err := os.Rename(base, base+".rm."+strconv.Itoa(dead)); err != nil {
					t.Fatal(err)
				}
			case c.gone:
				if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code != 0 {
					t.Fatalf("destroy (%d):\n%s", code, out)
				}
			}
			at := ""
			if c.at != "" {
				at = `,"at":"` + c.at + `"`
			}
			dir := destroysOf(s, "prod")
			write(t, filepath.Join(dir, activity.RecordName(activity.KindDestroy, dead)),
				`{"t":"`+activity.Time(time.Now().Add(-time.Minute))+`","op":"1764597611.3fa2c1","kind":"destroy","phase":"start","env":"shop/prod"`+at+`,"pid":`+strconv.Itoa(dead)+"}\n", 0o600)
			before := len(activityLines(t, host))
			if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code != 0 {
				t.Fatalf("the next destroy (%d):\n%s", code, out)
			}
			ls := activityLines(t, host)[before:]
			if len(ls) < 3 || ls[0].Phase != activity.PhaseStart || ls[1].Pid != dead || ls[1].Result != activity.ResultCut || ls[1].At != c.want || ls[1].Op != "1764597611.3fa2c1" {
				t.Fatalf("the next destroy's start, then the cut one's end at %s: %+v", c.want, ls)
			}
			if nothing := strings.Contains(ls[1].Msg, "nothing changed"); nothing != (c.want == activity.AtBefore) {
				t.Errorf("a destroy cut %s says %q", c.want, ls[1].Msg)
			}
			moved := notesOf(ls, activity.KindMovedRemoved, "shop/prod")
			if c.moved != (len(moved) == 1) || len(moved) == 1 && moved[0].Pid != ls[0].Pid {
				t.Errorf("cut %s: moved-removed notes %+v, the next destroy's pid %d", c.want, moved, ls[0].Pid)
			}
			if e := syncEnd(ls, activity.KindDestroy, "shop/prod"); e == nil || e.Result != activity.ResultOK || e.Pid != ls[0].Pid || e.At != "" {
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
// never came. Its end says so, cancelled, or failed with no step where a line it says once the
// lock came cannot reach the session, or, its script gone with the session (as sshd's hangup
// ends one), cut before its gate by the sweep of whatever takes the release lock next: here the
// environment's next release, since it lives on, and no record is left.
func TestActivityOfADestroyLeftAtItsLockWait(t *testing.T) {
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
	pid := destroyRecordPid(t, s, "prod")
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
	if !fileExists(filepath.Join(s.root, "shop", "prod", "current")) {
		t.Fatalf("the abandoned destroy removed the environment:\n%s", said.String())
	}
	s.releaseProd(nil)
	e := destroyEndOf(activityLines(t, host)[before:], pid)
	if e == nil || !(e.Result == activity.ResultCancelled || e.Result == activity.ResultFailed && e.Step == "" || e.Result == activity.ResultCut && e.At == activity.AtBefore) || !strings.Contains(e.Msg, "nothing changed") && !strings.Contains(e.Msg, "before anything changed") {
		t.Errorf("a destroy whose session went at its lock wait ends %+v:\n%s", e, said.String())
	}
	if left, _ := filepath.Glob(filepath.Join(destroysOf(s, "prod"), activity.RecordPrefix+"*")); len(left) != 0 {
		t.Errorf("its records left once the environment was released again: %v", left)
	}
}

// A destroy whose gate's go never comes (its session's input gone once it holds its locks) ends
// cancelled by its own script, nothing changed, its records' directory gone with its end.
func TestActivityOfADestroyCancelledByItsGate(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	// The destroy's session gets no input: its gate reads an end, never the go.
	s.fake("fakessh", "#!/bin/sh\ncase \"$*\" in *"+cli.DestroyDataFlag+"*) exec "+remote.Quote(filepath.Join(shared, "fakessh"))+" \"$@\" </dev/null ;; esac\nexec "+remote.Quote(filepath.Join(shared, "fakessh"))+" \"$@\"\n")
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@prod", "--destroy", "--yes")
	if code == 0 || !fileExists(filepath.Join(s.root, "shop", "prod", "current")) {
		t.Fatalf("a destroy whose gate saw no go (%d) went through:\n%s", code, out)
	}
	e := syncEnd(activityLines(t, host)[before:], activity.KindDestroy, "shop/prod")
	if e == nil || e.Result != activity.ResultCancelled || !strings.Contains(e.Msg, "before anything changed") {
		t.Errorf("a destroy cancelled at its gate ends %+v:\n%s", e, out)
	}
	if dir := destroysOf(s, "prod"); fileExists(dir) {
		t.Errorf("its records' directory %s stayed", dir)
	}
}

// A destroy that fails before its gate (here Docker not answering its take of the image lock)
// took nothing down and says so to its operator; its end is failed with no step, worded as
// nothing changed, never as what it took down may be gone.
func TestActivityOfADestroyFailedBeforeItsGate(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	// Docker not answering the image lock's check: the destroy stops before its gate.
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "docker"), "#!/bin/sh\n[ \"$*\" != version ] || { echo 'Cannot connect to the Docker daemon' >&2; exit 1; }\nexec "+remote.Quote(filepath.Join(shared, "docker"))+" \"$@\"\n")
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@prod", "--destroy", "--yes")
	if code == 0 || !strings.Contains(out, "stays as it was") || !fileExists(filepath.Join(s.root, "shop", "prod", "current")) {
		t.Fatalf("the destroy did not stop before its gate (%d):\n%s", code, out)
	}
	e := syncEnd(activityLines(t, host)[before:], activity.KindDestroy, "shop/prod")
	if e == nil || e.Result != activity.ResultFailed {
		t.Fatalf("a destroy that failed before its gate ends %+v", e)
	}
	if e.Step != "" || !strings.Contains(e.Msg, "nothing changed") || strings.Contains(e.Msg, "may be gone") {
		t.Errorf("a destroy that failed before its gate, nothing taken down (its operator was told %q), ends with step %q and says %q", "stays as it was", e.Step, e.Msg)
	}
}

// A destroy killed outright while what it started still runs (its --destroy-data holding its
// record's lock and the release lock, inherited) is cut by the next destroy's sweep under the
// release lock, which waits for those children, then removes the environment: its end is
// written and no record is left beside server.yaml.
func TestActivityOfADestroyKilledWhileItsChildrenRun(t *testing.T) {
	t.Parallel()
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("no flock")
	}
	s, host := activitySetup(t)
	s.releaseProd(nil)
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	// The first emptying of mnt holds until the test lets it go.
	hold := filepath.Join(t.TempDir(), "hold")
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "docker"), "#!/bin/sh\n"+testfile.Waits+
		"case \"$*\" in \"run --rm --name devopsy-destroy-\"*) if [ ! -e \"$FAKE_HOLD_DESTROY.go\" ]; then : >\"$FAKE_HOLD_DESTROY\"; waitFor \"$FAKE_HOLD_DESTROY.go\"; fi ;; esac\n"+
		"exec "+remote.Quote(filepath.Join(shared, "docker"))+" \"$@\"\n")
	env := []string{"FAKE_REAL_FLOCK=" + flock, "FAKE_HOLD_DESTROY=" + hold}
	before := len(activityLines(t, host))
	first, firstSaid := s.start(env, nil, "@prod", "--destroy", "--yes")
	firstDone := make(chan struct{})
	go func() { _ = first.Wait(); close(firstDone) }()
	let := func() { write(t, hold+".go", "", 0o644) }
	defer let()
	for start := time.Now(); !fileExists(hold); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the destroy never emptied its mnt:\n%s", firstSaid.String())
		}
	}
	// Its script killed outright, its --destroy-data left running.
	pid := destroyRecordPid(t, s, "prod")
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	// The next destroy, while what the first started still runs: it waits for the release lock.
	second, secondSaid := s.start(env, nil, "@prod", "--destroy", "--yes")
	secondDone := make(chan struct{})
	go func() { _ = second.Wait(); close(secondDone) }()
	for start := time.Now(); !strings.Contains(secondSaid.String(), "waiting for the release running on"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			let()
			<-secondDone
			t.Fatalf("the next destroy never waited for the release lock the first's children hold:\n%s", secondSaid.String())
		}
	}
	let()
	for _, c := range []struct {
		name string
		done chan struct{}
		cmd  *exec.Cmd
	}{{"the next destroy", secondDone, second}, {"the first destroy's session", firstDone, first}} {
		select {
		case <-c.done:
		case <-time.After(startWait):
			_ = c.cmd.Process.Kill()
			<-c.done
			t.Fatalf("%s never ended:\n%s\n---\n%s", c.name, firstSaid.String(), secondSaid.String())
		}
	}
	if second.ProcessState.ExitCode() != 0 || fileExists(filepath.Join(s.root, "shop", "prod")) {
		t.Fatalf("the next destroy (%d):\n%s", second.ProcessState.ExitCode(), secondSaid.String())
	}
	e := destroyEndOf(activityLines(t, host)[before:], pid)
	left, _ := filepath.Glob(filepath.Join(destroysOf(s, "prod"), activity.RecordPrefix+"*"))
	if e == nil || e.Result != activity.ResultCut || len(left) != 0 {
		t.Errorf("a destroy killed outright, the next destroy run while its children still ran: its end %+v, its records left %v; want it cut, by the destroy that then removed the environment, and no record", e, left)
	}
}

// A destroy killed once it removed the environment, in its uid step, is swept by the
// environment's next release, which made the directory again before its sweep: its place is
// its own progress, removed, never read from the new directory.
func TestActivityOfADestroyCutInItsUIDStepSweptByARelease(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(s.root, "shop", "prod")
	// Once the environment's directory is gone, the first docker call (--free-uids' listing of
	// what is left of the compose name) holds until the test lets it go.
	hold := filepath.Join(t.TempDir(), "hold")
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "docker"), "#!/bin/sh\n"+testfile.Waits+
		"if [ -n \"${FAKE_HOLD_GONE:-}\" ] && [ ! -d \"$FAKE_BASE\" ] && [ ! -e \"$FAKE_HOLD_GONE.go\" ]; then : >\"$FAKE_HOLD_GONE\"; waitFor \"$FAKE_HOLD_GONE.go\"; fi\n"+
		"exec "+remote.Quote(filepath.Join(shared, "docker"))+" \"$@\"\n")
	let := func() { write(t, hold+".go", "", 0o644) }
	defer let()
	cmd, said := s.start([]string{"FAKE_BASE=" + base, "FAKE_HOLD_GONE=" + hold}, nil, "@prod", "--destroy", "--yes")
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	for start := time.Now(); !fileExists(hold); time.Sleep(50 * time.Millisecond) {
		select {
		case <-done:
			t.Fatalf("the destroy ended before its uid step called docker:\n%s", said.String())
		default:
		}
		if time.Since(start) > startWait {
			t.Fatalf("the destroy never reached its uid step:\n%s", said.String())
		}
	}
	if fileExists(base) {
		t.Fatalf("held before the environment went")
	}
	// Its script killed outright in its uid step, the environment gone.
	pid := destroyRecordPid(t, s, "prod")
	record := filepath.Join(destroysOf(s, "prod"), activity.RecordName(activity.KindDestroy, pid))
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	let()
	select {
	case <-done:
	case <-time.After(startWait):
		_ = cmd.Process.Kill()
		<-done
	}
	// Its --free-uids, which held the record's lock, ended: the record is a cut one's.
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		f, err := os.Open(record)
		if err != nil {
			t.Fatalf("the cut destroy's record: %v", err)
		}
		free := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
		f.Close()
		if free {
			break
		}
		if time.Since(start) > startWait {
			t.Fatalf("the cut destroy's record stayed locked")
		}
	}
	before := len(activityLines(t, host))
	s.releaseProd(nil)
	e := destroyEndOf(activityLines(t, host)[before:], pid)
	if e == nil || e.Result != activity.ResultCut {
		t.Fatalf("the destroy cut in its uid step, swept by the next release: %+v", e)
	}
	if e.At != activity.AtRemoved || strings.Contains(e.Msg, "--destroy") {
		t.Errorf("a destroy cut once the environment was removed, swept by the release that made it again, ends at %q: %q", e.At, e.Msg)
	}
}

// An edit of the project's variables takes the project's own lock, which names no environment
// and runs no sweep, then checks each environment there under that environment's lock
// (va_apply), whose sweep ends its cut destroys: one cut past its gate, prod still there, ends
// at destroying, and the directory the sweep emptied goes. A destroy of prod cut while it
// removed prod's directory, or once it went (prod destroyed whole), has no environment for the
// edit to check: prod's next lock taker ends it (here a release, which made prod again), at its
// own progress, moved aside, its move still there, or removed, its words offering no --destroy,
// which would remove that release.
func TestActivityOfAVariablesEditSweepsDestroys(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ at, want string }{
		{activity.AtDestroying, activity.AtDestroying},
		{activity.AtRemoving, activity.AtMovedAside},
		{activity.AtRemoved, activity.AtRemoved},
	} {
		t.Run(c.want, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			s.releaseProd(nil)
			base := filepath.Join(s.root, "shop", "prod")
			dead := goneProcess(t)
			switch c.at {
			case activity.AtRemoving:
				if err := os.Rename(base, base+".rm."+strconv.Itoa(dead)); err != nil {
					t.Fatal(err)
				}
			case activity.AtRemoved:
				if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code != 0 {
					t.Fatalf("destroy (%d):\n%s", code, out)
				}
			}
			write(t, filepath.Join(destroysOf(s, "prod"), activity.RecordName(activity.KindDestroy, dead)),
				`{"t":"`+activity.Time(time.Now().Add(-time.Minute))+`","op":"1764597611.3fa2c1","kind":"destroy","phase":"start","env":"shop/prod","at":"`+c.at+`","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
			before := len(activityLines(t, host))
			if out, code := s.run([]string{"X=1"}, "@prod", "--vars-project", "set", "X"); code != 0 {
				t.Fatalf("--vars-project set (%d):\n%s", code, out)
			}
			e := destroyEndOf(activityLines(t, host)[before:], dead)
			if c.at == activity.AtDestroying {
				if e == nil || e.Result != activity.ResultCut || e.At != c.want {
					t.Errorf("an edit of the project's variables, checking prod under prod's lock, ends its destroy cut past its gate with %+v", e)
				}
			} else {
				if e != nil {
					t.Errorf("an edit of the project's variables, with no prod to check, ended prod's cut destroy: %+v", e)
				}
				s.releaseProd(nil)
				e = destroyEndOf(activityLines(t, host)[before:], dead)
				if e == nil || e.Result != activity.ResultCut || e.At != c.want || !fileExists(filepath.Join(base, "current")) {
					t.Errorf("prod's next release ends its destroy cut at %s with %+v", c.at, e)
				}
			}
			if e != nil && strings.Contains(e.Msg, "--destroy") {
				t.Errorf("a destroy cut at %s offers a --destroy, which would remove what is there now: %q", c.want, e.Msg)
			}
			// The sweep ended the directory's last record: the directory goes with it.
			if dir := destroysOf(s, "prod"); fileExists(dir) {
				t.Errorf("the destroys' directory %s stayed once the sweep emptied it", dir)
			}
		})
	}
}

// A --releases remove whose operator is interrupted while it waits for the server's images,
// its start written and its record in place, removed nothing: its gate finds the session gone
// and its own script ends it, cancelled (or failed at a line it could not say), no record left.
func TestActivityOfAReleasesRemovalLeftAtItsImageLockWait(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	first := strings.TrimPrefix(s.current("prod"), "releases/")
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	// The server's image lock held by another session: flock -n 8 fails, and the wait lasts until
	// the busy file goes.
	busy := filepath.Join(t.TempDir(), "busy")
	write(t, busy, "", 0o644)
	s.fake("flock", "#!/bin/sh\n"+testfile.Waits+"if [ -e \"$FAKE_LOCK_BUSY\" ]; then\n  case \"$*\" in\n    '-n 8') exit 1 ;;\n    '-w 600 8') waitGone \"$FAKE_LOCK_BUSY\" ;;\n  esac\nfi\nexit 0\n")
	before := len(activityLines(t, host))
	cmd, said := s.start([]string{"FAKE_LOCK_BUSY=" + busy}, nil, "@prod", "--releases", "remove", first, "--yes")
	defer os.Remove(busy)
	for start := time.Now(); !strings.Contains(said.String(), "waiting for the server's images"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the removal never waited for the server's images:\n%s", said.String())
		}
	}
	records, _ := filepath.Glob(filepath.Join(base, activity.RecordPrefix+activity.KindReleasesRemove+".*[0-9]"))
	if len(records) != 1 {
		t.Fatalf("the removal's record: %v", records)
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
		t.Fatalf("the interrupted removal went on:\n%s", said.String())
	}
	os.Remove(busy)
	for start := time.Now(); syscall.Kill(pid, 0) == nil; time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the removal's script %d went on", pid)
		}
	}
	if !fileExists(filepath.Join(base, "releases", first)) {
		t.Fatalf("the abandoned removal removed release %s:\n%s", first, said.String())
	}
	var end *activity.Line
	for _, l := range activityLines(t, host)[before:] {
		if l.Kind == activity.KindReleasesRemove && l.Phase == activity.PhaseEnd && l.Pid == pid {
			end = &l
		}
	}
	left, _ := filepath.Glob(filepath.Join(base, activity.RecordPrefix+activity.KindReleasesRemove+".*"))
	if end == nil || end.Result != activity.ResultCancelled && end.Result != activity.ResultFailed || len(end.Changed) != 0 || len(left) != 0 {
		t.Errorf("a removal of releases whose session went at its wait for the server's images, its script gone: its end %+v, its records left %v; want its own end, cancelled, nothing removed, and no record", end, left)
	}
}

// A destroy whose snapshots are under the server's snapshot root, outside the environment's
// directory, that fails removing them ends failed in its snapshots step, worded "--destroy
// again removes the rest", which holds: a destroy again, with no environment left, removes
// them, its own failure there failed in the same step, never "nothing changed", and once what
// stopped it is fixed (as an admin would) it removes them and ends ok.
func TestActivityOfADestroyWhoseSnapshotsStay(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	snapRoot := filepath.Join(filepath.Dir(s.root), "snaps")
	for _, e := range s.env {
		if v, ok := strings.CutPrefix(e, "DEVOPSY_HOME="); ok {
			write(t, filepath.Join(v, "config.yaml"), "releases:\n  root: "+s.root+"\nsnapshots:\n  root: "+snapRoot+"\n", 0o644)
		}
	}
	s.releaseProd(nil)
	snaps := filepath.Join(snapRoot, "shop", "prod")
	// A directory the deploy user cannot empty, hidden from the images' glob ($snaps/*), so only
	// the snapshots' own rm -rf meets it.
	stuck := filepath.Join(snaps, ".stuck")
	write(t, filepath.Join(stuck, "f"), "", 0o644)
	if err := os.Chmod(stuck, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stuck, 0o755) })
	for _, run := range []string{"the destroy", "the destroy again, no environment left"} {
		before := len(activityLines(t, host))
		if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code == 0 {
			t.Fatalf("%s, its snapshots not all removable, went through:\n%s", run, out)
		}
		e := syncEnd(activityLines(t, host)[before:], activity.KindDestroy, "shop/prod")
		if e == nil || e.Result != activity.ResultFailed || e.Step != "snapshots" || !strings.Contains(e.Msg, "--destroy again removes the rest") || strings.Contains(e.Msg, "nothing changed") {
			t.Errorf("%s, failing to remove its snapshots, ends %+v", run, e)
		}
	}
	if err := os.Chmod(stuck, 0o755); err != nil {
		t.Fatal(err)
	}
	before := len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code != 0 {
		t.Fatalf("the destroy again (%d):\n%s", code, out)
	}
	if e := syncEnd(activityLines(t, host)[before:], activity.KindDestroy, "shop/prod"); e == nil || e.Result != activity.ResultOK || fileExists(snaps) {
		t.Errorf("the destroy again ends %+v, its snapshots there %t", e, fileExists(snaps))
	}
}

// heldRm replaces s's rm with one that, asked to remove what a destroy moved aside
// (<base>.rm.<pid>), makes FAKE_RM_HOLD and holds until its .go: before it removes anything
// (FAKE_RM_CUT=during, and then it removes nothing), or once it removed it all (after).
func heldRm(s *syncSetup) {
	s.t.Helper()
	s.fake("rm", "#!/bin/sh\n"+testfile.Waits+`case "$*" in
  "-rf $FAKE_BASE.rm."*)
    if [ "$FAKE_RM_CUT" = during ]; then : >"$FAKE_RM_HOLD"; waitFor "$FAKE_RM_HOLD.go"; exit 1; fi
    /bin/rm "$@"; s=$?
    : >"$FAKE_RM_HOLD"; waitFor "$FAKE_RM_HOLD.go"; exit "$s" ;;
esac
exec /bin/rm "$@"
`)
}

// A destroy's record carries its progress where it happens: removing is set before its move
// aside and removed only once its rm -rf ended. One killed outright while its rm -rf ran, its
// move aside left, is swept by the release that made the environment again at moved-aside; one
// killed once its rm -rf ended, before it set removed, at removing, nothing of it left aside.
func TestActivityOfADestroyKilledAroundItsRemoval(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ cut, want string }{
		{"during", activity.AtMovedAside},
		{"after", activity.AtRemoving},
	} {
		t.Run(c.cut, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			s.releaseProd(nil)
			base := filepath.Join(s.root, "shop", "prod")
			heldRm(s)
			hold := filepath.Join(t.TempDir(), "hold")
			let := func() { write(t, hold+".go", "", 0o644) }
			defer let()
			cmd, said := s.start([]string{"FAKE_BASE=" + base, "FAKE_RM_HOLD=" + hold, "FAKE_RM_CUT=" + c.cut}, nil, "@prod", "--destroy", "--yes")
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			for start := time.Now(); !fileExists(hold); time.Sleep(50 * time.Millisecond) {
				select {
				case <-done:
					t.Fatalf("the destroy ended before its rm -rf of what it moved aside:\n%s", said.String())
				default:
				}
				if time.Since(start) > startWait {
					t.Fatalf("the destroy never removed what it moved aside:\n%s", said.String())
				}
			}
			pid := destroyRecordPid(t, s, "prod")
			moved := base + ".rm." + strconv.Itoa(pid)
			if fileExists(base) || fileExists(moved) != (c.cut == "during") {
				t.Fatalf("held %s its rm -rf: the environment there %t, its move aside there %t", c.cut, fileExists(base), fileExists(moved))
			}
			// Its script killed outright, where its rm -rf was held.
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			let()
			select {
			case <-done:
			case <-time.After(startWait):
				_ = cmd.Process.Kill()
				<-done
			}
			before := len(activityLines(t, host))
			s.releaseProd(nil)
			e := destroyEndOf(activityLines(t, host)[before:], pid)
			if e == nil || e.Result != activity.ResultCut || e.At != c.want {
				t.Errorf("a destroy killed %s its rm -rf of the environment, swept by the release that made it again: %+v, want cut at %s", c.cut, e, c.want)
			}
		})
	}
}

// A destroy whose uid step finds the environment there again (a release made it once the rm -rf
// of what the destroy moved aside ended) leaves it its uid: the destroy removed all it was asked
// to, and ends ok at made-again, warning the operator with --status to see what runs there, and
// with no --destroy offered.
func TestActivityOfADestroyWhoseEnvironmentWasMadeAgain(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	// A release's first lock makes the directory again (its mkdir -p) once the destroy's rm -rf
	// of what it moved aside ended.
	s.fake("rm", `#!/bin/sh
/bin/rm "$@"; s=$?
case "$*" in "-rf $FAKE_BASE.rm."*) mkdir -p "$FAKE_BASE/releases" ;; esac
exit "$s"
`)
	before := len(activityLines(t, host))
	out, code := s.run([]string{"FAKE_BASE=" + base}, "@prod", "--destroy", "--yes")
	if code != 0 || !fileExists(base) || !strings.Contains(out, "warning: "+base+" was made again while this destroy ran, a release since: it keeps its uid") || !strings.Contains(out, "$ devopsy @prod --status") {
		t.Fatalf("the destroy whose environment was made again (%d):\n%s", code, out)
	}
	e := syncEnd(activityLines(t, host)[before:], activity.KindDestroy, "shop/prod")
	if e == nil || e.Result != activity.ResultOK || e.At != activity.AtMadeAgain || e.Msg != "the environment destroyed, then made again while the destroy ran, which keeps its uid" {
		t.Errorf("a destroy whose environment was made again before its uid step ends %+v", e)
	}
}

// Every script with a gate taking an ack (a destroy, a removal of releases) whose session is
// gone by its gate, its stderr a pipe no one reads and its stdin at its end, writes its own end,
// cancelled, and leaves no record: it ignores SIGPIPE from its start to its gate
// (untilAckGate), so its lines fail rather than kill it, and the gate finds no go.
func TestActivityOfAGateWithItsSessionGone(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, kind string
		args       func(first string) []string
	}{
		{"a destroy", activity.KindDestroy, func(string) []string { return []string{"--destroy", "--yes"} }},
		{"a removal of releases", activity.KindReleasesRemove, func(first string) []string { return []string{"--releases", "remove", first, "--yes"} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			s.releaseProd(nil)
			first := strings.TrimPrefix(s.current("prod"), "releases/")
			s.releaseProd(nil)
			base := filepath.Join(s.root, "shop", "prod")
			// The gated session's script (it holds the gate's read) runs with its stderr and stdout a
			// pipe whose reader is gone, its stdin at its end.
			bin := filepath.Join(filepath.Dir(s.root), "bin")
			gone := filepath.Join(t.TempDir(), "ssh-gone")
			write(t, gone, "#!/bin/sh\nfor a; do s=$a; done\ncase \"$s\" in *lg_ack=*) ;; *) exec "+remote.Quote(filepath.Join(bin, "fakessh"))+" \"$@\" ;; esac\n"+
				"d=$(mktemp -d) && mkfifo \"$d/p\" && exec 8<>\"$d/p\" 7>\"$d/p\" 8<&- || exit 99\nrm -rf \"$d\"\n"+
				remote.Quote(filepath.Join(bin, "fakessh"))+" \"$@\" </dev/null >&7 2>&7\nexit 255\n", 0o755)
			before := len(activityLines(t, host))
			out, _ := s.run([]string{"DEVOPSY_SSH_COMMAND=" + gone}, append([]string{"@prod"}, c.args(first)...)...)
			e := syncEnd(activityLines(t, host)[before:], c.kind, "shop/prod")
			if e == nil || e.Result != activity.ResultCancelled {
				t.Errorf("%s whose session was gone at its gate ends %+v:\n%s", c.name, e, out)
			}
			left, _ := filepath.Glob(filepath.Join(base, activity.RecordPrefix+"*"))
			if fileExists(destroysOf(s, "prod")) || len(left) != 0 || !fileExists(filepath.Join(base, "releases", first)) {
				t.Errorf("%s whose session was gone at its gate left records %v, its destroys' directory there %t, or removed release %s", c.name, left, fileExists(destroysOf(s, "prod")), first)
			}
		})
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
