package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// activitySetup is a sync setup whose server is set up (its setup record) with an empty
// activity log under a host root: its scripts write their lines there.
func activitySetup(t *testing.T) (*syncSetup, string) {
	t.Helper()
	s := newSyncSetup(t)
	host := filepath.Join(filepath.Dir(s.root), "host")
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	for _, e := range s.env {
		if v, ok := strings.CutPrefix(e, "DEVOPSY_HOME="); ok {
			write(t, filepath.Join(v, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
		}
	}
	s.env = append(s.env, remote.HostRootEnv+"="+host)
	return s, host
}

// releasedID is the release an upload or a restore made, as it says it.
var releasedID = regexp.MustCompile(`(?:uploaded|as release) ([0-9]{14})`)

// opsSummary are the log's lines since the first from, each as its kind, phase and what an end
// says (result, step, exit, release, prev), "|" between the lines of one op; a start and its end
// (an operation's kind on its environment: one op may hold several, a sync's holder and push)
// must share their pid, and a note its op.
func opsSummary(t *testing.T, ls []activity.Line, from int) []string {
	t.Helper()
	var ops []string
	at := map[string]int{}
	pids := map[string]int{}
	for _, l := range ls[from:] {
		w := l.Kind + " " + l.Phase
		if l.Phase == activity.PhaseEnd {
			w += " " + l.Result
			if l.Step != "" {
				w += " step=" + l.Step
			}
			if l.Exit != nil {
				w += fmt.Sprintf(" exit=%d", *l.Exit)
			}
			if l.Prev != "" {
				w += " prev=" + l.Prev
			}
		}
		if l.Release != "" {
			w += " r=" + l.Release
		}
		if l.Snapshot != "" {
			w += " s=" + l.Snapshot
		}
		key := l.Op + " " + l.Kind + " " + l.Env
		switch l.Phase {
		case activity.PhaseStart:
			pids[key] = l.Pid
		case activity.PhaseEnd:
			if p, ok := pids[key]; !ok || p != l.Pid {
				t.Errorf("%s: its end's pid %d, its start's %d", w, l.Pid, p)
			}
		}
		i, ok := at[l.Op]
		if !ok {
			at[l.Op], i = len(ops), len(ops)
			ops = append(ops, "")
		}
		if ops[i] != "" {
			ops[i] += " | "
		}
		ops[i] += w
	}
	return ops
}

// Each script that changes an environment writes its operation's lines, one op each: a
// release, its upload, its switch and its end; one whose run step fails past its switch, back
// to the release before (its restart ran) or with it down too; a rollback's refusal before
// anything changed; a reload; a --no-code restore, its snapshot named; a restore as a new
// release; a rollback that went live, naming the release it picked. --activity offers the
// last failed release's log, of an environment or of its server, while it is its environment's
// latest activation, and none once a later one went through.
func TestActivityOfScripts(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	// A rollback's steps are its release's: every release here has one.
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(readString(filepath.Join(s.dot, "config.yaml")), "  release: deploy\n", "  release: deploy\n  rollback: deploy\n", 1), 0o644)
	once := filepath.Join(t.TempDir(), "failed-once")
	var ids []string
	step := func(extra []string, want string, args ...string) string {
		t.Helper()
		before := len(activityLines(t, host))
		out, _ := s.run(extra, args...)
		for _, m := range releasedID.FindAllStringSubmatch(out, -1) {
			ids = append(ids, m[1])
		}
		r := strings.NewReplacer("R1", at(ids, 0), "R2", at(ids, 1), "R3", at(ids, 2), "R4", at(ids, 3), "R5", at(ids, 4))
		ops := opsSummary(t, activityLines(t, host), before)
		if got := strings.Join(ops, "\n"); got != r.Replace(want) {
			t.Errorf("%v:\n%s\nwant:\n%s\nsaid:\n%s", args, got, r.Replace(want), out)
		}
		return out
	}
	step(nil, "upload note r=R1 | release start r=R1 | switch note r=R1 | release end ok r=R1", "@prod", "--release")
	step(nil, "rollback start | rollback end refused exit=1", "@prod", "--rollback")
	step([]string{"FAKE_FAIL_ONCE=" + once}, "upload note r=R2 | release start r=R2 | switch note r=R2 | release end rolled-back step=run exit=3 prev=R1 r=R2", "@prod", "--release")
	step([]string{"FAKE_FAIL_DEPLOY=1"}, "upload note r=R3 | release start r=R3 | switch note r=R3 | release end rolled-back-down step=run exit=3 prev=R1 r=R3", "@prod", "--release")
	step(nil, "reload start r=R1 | reload end ok r=R1", "@prod", "--reload")
	// --activity: an operation a row, its notes under it, and why the last release that failed
	// did, by its log, while it is its environment's latest activation.
	out, code := s.run(nil, "@prod", "--activity")
	rows := regexp.MustCompile(`(?m)^\S+ \S+ +shop/prod +release +rolled-back-down +`).FindAllString(out, -1)
	if code != 0 || len(rows) != 1 || !regexp.MustCompile(`(?m)^\S+ \S+ +upload +note `).MatchString(out) || !strings.Contains(out, "$ devopsy @prod --log "+at(ids, 2)+"\n") {
		t.Errorf("--activity (%d):\n%s", code, out)
	}
	// Of the server named alone, the same log at the environment's address on that server, as
	// typed, from its project's checkout: devopsy knows both, so no placeholder stands in.
	out, code = s.run(nil, "@devopsy@one:", "--activity")
	if code != 0 || !strings.Contains(out, "in shop's checkout:\ndevopsy: | $ devopsy @devopsy@one:prod --log "+at(ids, 2)+"\n") {
		t.Errorf("--activity of the server (%d):\n%s", code, out)
	}
	// A take is an operation of its own, its release and its snapshot set once known.
	before := len(activityLines(t, host))
	out, _ = s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no snapshot taken:\n%s", out)
	}
	if got, want := strings.Join(opsSummary(t, activityLines(t, host), before), "\n"), "snapshot start | snapshot end ok r="+at(ids, 0)+" s="+m[1]; got != want {
		t.Errorf("a take:\n%s\nwant:\n%s\nsaid:\n%s", got, want, out)
	}
	// A restore marks the data until it completes, each a note.
	step(nil, strings.ReplaceAll("restore-data start r=R1 s=S | marked note s=S | cleared note s=S | restore-data end ok r=R1 s=S", "S", m[1]), "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
	step(nil, strings.ReplaceAll("restore start s=S | marked note s=S | switch note r=R4 | cleared note s=S | restore end ok r=R4 s=S", "S", m[1]), "@prod", "--snapshots", "restore", m[1], "--yes")
	step(nil, "rollback start | switch note r=R1 | rollback end ok r=R1", "@prod", "--rollback", "--yes")
	// A sync: its holder on the child and its push on the parent, in one op.
	step(nil, "upload note r=R5 | release start r=R5 | switch note r=R5 | release end ok r=R5", "@dev", "--release-no-sync")
	step(nil, "sync start | push start | push end ok | sync end ok", "@dev", "--sync", "--yes")
	// Once a later activation went through, the environment is settled: no release is offered
	// for why it failed, on the environment or on the server.
	for _, at := range []string{"@prod", "@devopsy@one:"} {
		if out, code := s.run(nil, at, "--activity"); code != 0 || strings.Contains(out, " --log ") {
			t.Errorf("%s --activity, an earlier failure settled by a later rollback (%d):\n%s", at, code, out)
		}
	}
}

// A sync's operations, one op on both sides: the holder's sync or reset on the child, from its
// parent, and the push on the parent, to its child, each ending as its own side went: the
// parent's stop failing (nothing written, the holder failed in its copy), the copy cut (the
// child marked), the next sync clearing the mark, a release cut off on the parent (the push
// ends it cut before it starts what it left), the run step failing, a check refusing before
// anything stops, the push refusing; a release that syncs is one release naming its parent;
// services left down after a complete copy, on either side, the child's past its run step.
func TestActivityOfSyncs(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	step := func(extra []string, want string, args ...string) []activity.Line {
		t.Helper()
		before := len(activityLines(t, host))
		out, _ := s.run(extra, args...)
		ls := activityLines(t, host)[before:]
		if got := strings.Join(opsSummary(t, ls, 0), "\n"); got != want {
			t.Errorf("%v %v:\n%s\nwant:\n%s\nsaid:\n%s", extra, args, got, want, out)
		}
		return ls
	}
	// stepR is step for a release, R its id.
	stepR := func(extra []string, want string, args ...string) []activity.Line {
		t.Helper()
		before := len(activityLines(t, host))
		out, _ := s.run(extra, args...)
		ls := activityLines(t, host)[before:]
		r := ""
		if m := releasedID.FindStringSubmatch(out); m != nil {
			r = m[1]
		}
		if got, want := strings.Join(opsSummary(t, ls, 0), "\n"), strings.ReplaceAll(want, "R", r); got != want {
			t.Errorf("%v %v:\n%s\nwant:\n%s\nsaid:\n%s", extra, args, got, want, out)
		}
		return ls
	}
	ls := step(nil, "reset start | push start | push end ok | reset end ok", "@dev", "--reset", "--yes")
	for _, l := range ls {
		if l.Kind == activity.KindReset && l.Parent != "devopsy@one:prod" || l.Kind == activity.KindPush && (l.Child != "devopsy@one:dev" || l.Env != "shop/prod") {
			t.Errorf("%s %s: parent %q, child %q, env %q", l.Kind, l.Phase, l.Parent, l.Child, l.Env)
		}
	}
	step([]string{"FAIL_STOP=shop-prod"}, "sync start | push start | push end failed step=stop exit=1 | sync end failed step=copy exit=1", "@dev", "--sync", "--yes")
	step([]string{"FAIL_RSYNC=23"}, "sync start | push start | push end failed step=copy exit=1 | marked note | sync end failed step=copy exit=1", "@dev", "--sync", "--yes")
	step(nil, "sync start | push start | push end ok | cleared note | sync end ok", "@dev", "--sync", "--yes")
	// A release on the parent killed outright, what it stopped left down: the push, under the
	// parent's sync lock, ends it cut before its own start and checks, and before it starts what
	// it left.
	prod := filepath.Join(s.root, "shop", "prod")
	cut := filepath.Join(prod, activity.RecordName(activity.KindRelease, 4242))
	write(t, cut, "", 0o600)
	if err := activity.WriteRecord(cut, activity.Line{T: activity.Time(time.Now()), Op: "1764597611.3fa2c1", Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod", Pid: 4242, Release: strings.TrimPrefix(s.current("prod"), "releases/")}); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(prod, remote.SyncStateFile), "stop db "+activity.RecordID(activity.KindRelease, 4242)+"\n", 0o644)
	// db down, as the cut release left it: a settle starts only what is down.
	write(t, s.log+".stopped.shop-prod", "db\n", 0o644)
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	var order []string
	for _, l := range activityLines(t, host)[before:] {
		switch {
		case l.Op == "1764597611.3fa2c1":
			order = append(order, l.Kind+" "+l.Result)
		case l.Kind == activity.KindStartedAgain || l.Kind == activity.KindPush:
			order = append(order, l.Kind+" "+l.Phase+" "+strings.Join(l.Changed, " "))
		}
	}
	if code != 0 || strings.Join(order, ", ") != "release cut, push start , started-again note db, push end " {
		t.Errorf("the parent's cut release and the push's start of what it left (%d): %q\n%s", code, order, out)
	}
	// A push killed outright on the parent, what it stopped left down: an export from it ends it
	// cut, as a push does, before it starts what it left.
	cutPush := filepath.Join(prod, activity.RecordName(activity.KindPush, 4243))
	write(t, cutPush, "", 0o600)
	if err := activity.WriteRecord(cutPush, activity.Line{T: activity.Time(time.Now()), Op: "1764597611.4bb2c1", Kind: activity.KindPush, Phase: activity.PhaseStart, Env: "shop/prod", Pid: 4243}); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(prod, remote.SyncStateFile), "stop db "+activity.RecordID(activity.KindPush, 4243)+"\n", 0o644)
	before = len(activityLines(t, host))
	out, code = s.run(nil, "@prod", "--export", "app")
	order = nil
	for _, l := range activityLines(t, host)[before:] {
		order = append(order, l.Kind+" "+l.Result+" "+l.At)
	}
	if code != 0 || len(order) == 0 || order[0] != "push cut stopped" {
		t.Errorf("an export after a push cut on its environment (%d): %q\n%s", code, order, out)
	}
	step([]string{"FAKE_FAIL_DEPLOY=1"}, "sync start | push start | push end ok | sync end live-step-failed step=run exit=3", "@dev", "--sync", "--yes")
	// The child's data services must allow the parent's data (db ran at 12 on prod's data, 11 on
	// dev's): refused before anything stops.
	write(t, s.log+".shop-prod", "FAKE_DB_VERSION=12\n", 0o644)
	write(t, s.log+".shop-dev", "FAKE_DB_VERSION=11\n", 0o644)
	write(t, filepath.Join(s.root, "shop", "prod", images.HistoryFile), "1\tdb\tran\tshop-prod-db\tsha256:b\t\t12\t\n", 0o644)
	step(nil, "sync start | sync end refused exit=1", "@dev", "--sync", "--yes")
	os.Remove(filepath.Join(s.root, "shop", "prod", images.HistoryFile))
	// A stream the parent has no export for (the child, released again, has its import): the
	// push refuses, and so does the holder.
	write(t, filepath.Join(s.dot, "capabilities", "data", "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev with its import (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=stream+own")
	step(nil, "sync start | push start | push end refused exit="+strconv.Itoa(remote.PushRefusedExit)+" | sync end refused exit=1", "@dev", "--sync", "--yes")
	s.labels("")
	ls = stepR(nil, "upload note r=R | release start r=R | switch note r=R | push start | push end ok | release end ok r=R", "@dev", "--release-sync", "--yes")
	if len(ls) > 1 && ls[1].Parent != "devopsy@one:prod" {
		t.Errorf("a release that syncs: its start's parent %q", ls[1].Parent)
	}
	// The parent's services not started again after a complete copy: the push leaves them down,
	// noted, and the child goes on; the next push starts them first. The child's not started
	// again after it: the holder leaves them down, noted.
	step([]string{"FAIL_START=shop-prod"}, "sync start | push start | left-down note | push end live-services-down exit=1 | sync end ok", "@dev", "--sync", "--yes")
	// The child's not started again after it: the holder notes them and goes on to its run
	// step, after which they stay down, noted again.
	step([]string{"FAIL_START=shop-dev"}, "sync start | push start | started-again note | push end ok | left-down note | left-down note | sync end live-services-down exit=1", "@dev", "--sync", "--yes")
	// A release that syncs whose finish left the child's services down goes live as the holder
	// goes on, exit 1 once its after steps ran: LeftDownExit, between devopsy's pieces, never
	// reaches the operator.
	if out, code := s.run([]string{"FAIL_START=shop-dev"}, "@dev", "--release-sync", "--yes"); code != 1 || strings.Contains(out, "failed (7)") {
		t.Errorf("a release whose sync left the child's services down (%d), want 1:\n%s", code, out)
	}
}

// at is ids[i], "" past its end.
func at(ids []string, i int) string {
	if i < len(ids) {
		return ids[i]
	}
	return ""
}

// A release that takes a role nothing running holds notes it once it is current, right after
// its switch, its environment the script's; one that stops before its switch (its prepare step
// failed) takes nothing and notes nothing.
func TestActivityRoleNote(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	write(t, filepath.Join(s.dot, "compose.yaml"), "services:\n  app:\n    image: x\n    labels: [devopsy.role=proxy]\n  db:\n    image: y\n", 0o644)
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(readString(filepath.Join(s.dot, "config.yaml")), "  solo: {}\n", "  solo: {}\n  pf: {release: {prepare: [failprep], run: deploy}}\n", 1), 0o644)
	write(t, filepath.Join(s.dot, "commands", "failprep"), "#!/bin/sh\n## Description: a prepare step that fails\nexit 1\n", 0o755)
	// The role's holders asked of Docker: none runs.
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "docker"), "#!/bin/sh\ncase \"$*\" in \"ps --filter label=devopsy.role=\"*) exit 0 ;; esac\nexec "+remote.Quote(filepath.Join(shared, "docker"))+" \"$@\"\n")
	if out, code := s.run(nil, "@pf", "--release"); code == 0 {
		t.Fatalf("the release did not fail in its prepare step:\n%s", out)
	}
	before := len(activityLines(t, host))
	if out, code := s.run(nil, "@solo", "--release"); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	// Its kinds in order since the live release's lines, notes with their role or environment.
	var got []string
	for i, l := range activityLines(t, host) {
		switch {
		case l.Kind == activity.KindRole:
			got = append(got, fmt.Sprintf("role %s %s %s before=%v", l.Phase, l.Role, l.Env, i < before))
		case l.Kind == activity.KindSwitch && i >= before:
			got = append(got, "switch")
		}
	}
	if strings.Join(got, ", ") != "switch, role note proxy shop/solo before=false" {
		t.Errorf("got %q, want the live release's role note alone, after its switch: %q", got, opsSummary(t, activityLines(t, host), 0))
	}
}

// An operation whose session went silent before its point of no return ends as cancelled,
// once: its watcher writes the end as it takes the session for gone, before its kill, and the
// script's own exit writes none.
func TestActivityOfSessionGone(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	before := len(activityLines(t, host))
	out, code := s.run([]string{remote.HeartbeatEveryEnv + "=1", "FAKE_SILENT=1"}, "@prod", "--reload")
	if ops := opsSummary(t, activityLines(t, host), before); code == 0 || len(ops) != 1 || !strings.HasPrefix(ops[0], "reload start ") || !strings.Contains(ops[0], " | reload end cancelled ") || strings.Count(ops[0], " end ") != 1 {
		t.Errorf("a silent session's reload (%d): %q\n%s", code, ops, out)
	}
}

// --follow shows what was read as one view, then each line as it is written (a reload's start
// and end), until interrupted; the server's reader ends with its session.
func TestActivityFollow(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("no /proc: the server's reader is found there")
	}
	s, host := activitySetup(t)
	s.releaseProd(nil)
	cmd := exec.Command(binary, "@prod", "--activity", "--follow")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), remote.HeartbeatEveryEnv+"=1")
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	exited := false
	defer func() {
		if !exited {
			_ = cmd.Process.Kill()
			<-done
		}
	}()
	wait := func(what string, ok func(string) bool) {
		t.Helper()
		for start := time.Now(); !ok(out.String()) && time.Since(start) < startWait; time.Sleep(50 * time.Millisecond) {
		}
		if !ok(out.String()) {
			t.Fatalf("%s:\n%s", what, out.String())
		}
	}
	wait("the view read", func(o string) bool { return strings.Contains(o, "went live") })
	if o, code := s.run(nil, "@prod", "--reload"); code != 0 {
		t.Fatalf("reload (%d):\n%s", code, o)
	}
	wait("the reload's lines as they came", func(o string) bool {
		return regexp.MustCompile(`shop/prod +reload +start `).MatchString(o) && regexp.MustCompile(`shop/prod +reload +ok `).MatchString(o)
	})
	// The server's reader, by its environment: this test's host root.
	reader := func() bool {
		procs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
		for _, p := range procs {
			if !strings.Contains(readString(p), remote.ActivityReadFlag) {
				continue
			}
			if strings.Contains(readString(filepath.Join(filepath.Dir(p), "environ")), remote.HostRootEnv+"="+host+"\x00") {
				return true
			}
		}
		return false
	}
	if !reader() {
		t.Fatal("no reader on the server while following")
	}
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		exited = true
	case <-time.After(startWait):
		t.Fatalf("still following once interrupted:\n%s", out.String())
	}
	for start := time.Now(); reader() && time.Since(start) < startWait; time.Sleep(50 * time.Millisecond) {
	}
	if reader() {
		t.Error("the server's reader outlived its session")
	}
}

// endedOnce says what of the operations that started in the log's lines from to to (not
// included) has no end, or more than one, in the whole log after from, and any line after from
// of what devopsy ran or read (an operation's own calls are nested, and write none): "" when
// each has one end and there is no such line.
func endedOnce(t *testing.T, host string, from, to int) string {
	t.Helper()
	ls := activityLines(t, host)
	ends := map[opKey]int{}
	var bad []string
	for _, l := range ls[from:] {
		if l.Phase == activity.PhaseEnd {
			ends[keyOf(l)]++
		}
		if l.Phase == activity.PhaseExec || l.Kind == activity.KindRead {
			bad = append(bad, fmt.Sprintf("a %s line on %s: %s", l.Kind, l.Env, l.Msg))
		}
	}
	for _, l := range ls[from:min(to, len(ls))] {
		if l.Phase == activity.PhaseStart && ends[keyOf(l)] != 1 {
			bad = append(bad, fmt.Sprintf("%s on %s (op %s) has %d ends", l.Kind, l.Env, l.Op, ends[keyOf(l)]))
		}
	}
	return strings.Join(bad, "; ")
}

// A --no-code restore whose run step fails ends as failed in its run step, never down, whose
// words are a first release's ("nothing is current"): the release it restored under stays
// current.
func TestActivityRestoreDataRunStepFails(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("no snapshot taken (%d):\n%s", code, out)
	}
	before := len(activityLines(t, host))
	out, code = s.run([]string{"FAKE_FAIL_DEPLOY=1"}, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
	if code == 0 {
		t.Fatalf("a --no-code restore whose run step fails went through:\n%s", out)
	}
	var end *activity.Line
	for _, l := range activityLines(t, host)[before:] {
		if l.Kind == activity.KindRestoreData && l.Phase == activity.PhaseEnd {
			end = &l
		}
	}
	if end == nil {
		t.Fatalf("no end of the restore:\n%s", out)
	}
	if cur := s.current("prod"); cur == "" || end.Result != activity.ResultFailed || end.Step != "run" {
		t.Errorf("the end is %s in step %q (%q), current %q: want failed in its run step, current kept", end.Result, end.Step, end.Msg, cur)
	}
}

// A project's step that fails before the switch ends the release as failed in that step, with
// its exit code, said in its error: 130, an interrupt, is the step's here (not_live naming it
// sets the result), but 75 and 78, devopsy's own codes the operator reads (a wait given up,
// services left down), end it with 1.
func TestActivityStepExitIsTheProjects(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	write(t, filepath.Join(s.dot, "commands", "slow"), "#!/bin/sh\n## Description: a prepare step that fails\nexit \"${FAKE_PREPARE_EXIT:-0}\"\n", 0o755)
	// 255, ssh's own, ends the script as 254, and its end says so too.
	for _, c := range [][2]int{{7, 7}, {75, 1}, {78, 1}, {130, 130}, {255, 254}} {
		step, code := c[0], c[1]
		before := len(activityLines(t, host))
		out, got := s.run([]string{"FAKE_PREPARE_EXIT=" + strconv.Itoa(step)}, "@slow", "--release")
		if got != code || !strings.Contains(out, "failed ("+strconv.Itoa(step)+")") {
			t.Fatalf("a prepare step exiting %d: the release exits %d\n%s", step, got, out)
		}
		var end *activity.Line
		for _, l := range activityLines(t, host)[before:] {
			if l.Kind == activity.KindRelease && l.Phase == activity.PhaseEnd {
				end = &l
			}
		}
		if end == nil {
			t.Fatalf("a prepare step exiting %d: no end\n%s", code, out)
		}
		if end.Result != activity.ResultFailed || end.Step != "prepare" || end.Exit == nil || *end.Exit != code {
			t.Errorf("a prepare step exiting %d ends the release as %s (step %q): %q, want failed in its prepare step", code, end.Result, end.Step, end.Msg)
		}
	}
}

// A check before the switch ends its operation as refused only for what it judges wrong (its
// refusal's exit, remote.CheckRefusedExit), and as failed for what kept it from telling: a
// mount the release would replace refuses a release and a reload; the util image the owners
// need, not had and not built, fails the release. The operator's exit is 1 either way.
// Each script's call of a check asks for that exit (remote.CheckCodesEnv), or its refusal
// would end failed: a network another project owns (--check-names) and a data version lower
// than its data's (--images check) refuse a release, that version a rollback too (--images
// rollback-target), a snapshot the current labels do not fit a --no-code restore
// (--snapshot-step check-fit), and a full restore what its first step refuses before it makes
// anything (--snapshot-step make-release): a snapshot of another target whose config does
// not give this one, and one of a format this devopsy does not know.
func TestActivityCheckRefusesOrFails(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	// A rollback's steps are its release's: every release here has one.
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(readString(filepath.Join(s.dot, "config.yaml")), "  release: deploy\n", "  release: deploy\n  rollback: deploy\n", 1), 0o644)
	s.releaseProd(nil)
	s.releaseProd(nil)
	out, _ := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no snapshot taken:\n%s", out)
	}
	// db ran at 12 on its data (img ran, which the fakes' containers do not make).
	write(t, filepath.Join(s.root, "shop", "prod", images.HistoryFile), "1\tdb\tran\tshop-prod-db\tsha256:b\t\t12\t\n", 0o644)
	write(t, s.log+".shop-slow", "FAKE_APP_OWNER=10001:10001\n", 0o644)
	// ends runs devopsy and checks that its operation of kind ended as result, exiting 1.
	ends := func(extra, args []string, kind, result string) string {
		t.Helper()
		before := len(activityLines(t, host))
		out, code := s.run(extra, args...)
		var end *activity.Line
		for _, l := range activityLines(t, host)[before:] {
			if l.Kind == kind && l.Phase == activity.PhaseEnd {
				end = &l
			}
		}
		if code != 1 || end == nil || end.Result != result {
			t.Errorf("%v %v (%d): ended as %+v, want %s\n%s", extra, args, code, end, result, out)
		}
		return out
	}
	for _, c := range []struct {
		extra  []string
		args   []string
		kind   string
		result string
	}{
		{[]string{"FAKE_APP_MOUNT=/../cache"}, []string{"@prod", "--release"}, activity.KindRelease, activity.ResultRefused},
		{[]string{"FAKE_APP_MOUNT=/../cache"}, []string{"@prod", "--reload"}, activity.KindReload, activity.ResultRefused},
		{[]string{"FAKE_NETWORK_OWNER=other-prod"}, []string{"@prod", "--release"}, activity.KindRelease, activity.ResultRefused},
		{[]string{"FAKE_DB_VERSION=11"}, []string{"@prod", "--release"}, activity.KindRelease, activity.ResultRefused},
		{[]string{"FAKE_DB_VERSION=11"}, []string{"@prod", "--rollback", "--yes"}, activity.KindRollback, activity.ResultRefused},
		{[]string{"FAKE_DB=none"}, []string{"@prod", "--snapshots", "restore", m[1], "--no-code", "--yes"}, activity.KindRestoreData, activity.ResultRefused},
		{[]string{"FAKE_UTIL_MISSING=1", "FAIL_UTIL_BUILD=1"}, []string{"@slow", "--release"}, activity.KindRelease, activity.ResultFailed},
	} {
		ends(c.extra, c.args, c.kind, c.result)
	}
	// The snapshot as one taken of another environment, its config without this one.
	snap := filepath.Join(s.root, "shop", "prod", "snapshots", m[1])
	target := readString(filepath.Join(snap, remote.TargetEnvFile))
	if !strings.Contains(target, "DEVOPSY_ENVIRONMENT='prod'\n") {
		t.Fatalf("the snapshot's %s names no environment:\n%s", remote.TargetEnvFile, target)
	}
	write(t, filepath.Join(snap, remote.TargetEnvFile), strings.Replace(target, "DEVOPSY_ENVIRONMENT='prod'\n", "DEVOPSY_ENVIRONMENT='other'\n", 1), 0o644)
	write(t, filepath.Join(snap, remote.CodeDir, ".devopsy", "config.yaml"), "project: shop\nenvironments:\n  other: {}\n", 0o644)
	releases, _ := os.ReadDir(filepath.Join(s.root, "shop", "prod", "releases"))
	if out := ends(nil, []string{"@prod", "--snapshots", "restore", m[1], "--yes"}, activity.KindRestore, activity.ResultRefused); !strings.Contains(out, "nothing restored") {
		t.Errorf("a restore refused for its snapshot's config, its refusal not said:\n%s", out)
	}
	if left, _ := os.ReadDir(filepath.Join(s.root, "shop", "prod", "releases")); len(left) != len(releases) {
		t.Errorf("a restore refused before it makes anything left a release: %d, of %d before", len(left), len(releases))
	}
	manifest := readString(filepath.Join(snap, remote.SnapshotManifest))
	write(t, filepath.Join(snap, remote.SnapshotManifest), strings.Replace(manifest, "format\t"+remote.SnapshotFormat+"\n", "format\t9\n", 1), 0o644)
	if out := ends(nil, []string{"@prod", "--snapshots", "restore", m[1], "--yes"}, activity.KindRestore, activity.ResultRefused); !strings.Contains(out, "'s format (9) is unknown to this server's devopsy: nothing restored") || !strings.Contains(out, " --upgrade") {
		t.Errorf("a restore refused for its snapshot's format, its refusal not said with what it leaves and the upgrade offered:\n%s", out)
	}
}

// A data label the current release's labels refuse (cli.SyncServices marks it a refusal) ends
// refused whichever check meets it: a reload's mounts check, and a release's check of the
// snapshot it takes of the release it replaces (--snapshot-step release-check), which reads the
// current release's labels, here the only ones wrong (the new release's read well), as that
// check's own refusal, too little room, ends: never failed, as if devopsy could not tell.
func TestActivityReleaseSnapshotCheckRefusesALabel(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.snapshotted("prod", "true", false)
	s.releaseProd(nil)
	for _, c := range []struct {
		extra []string
		label string
		args  []string
		kind  string
		says  string
	}{
		// The check's own refusal, too little room for the snapshot (2^40 kB a path), ends
		// refused: its call asks for the code.
		{[]string{"FAKE_DU=1099511627776"}, "", []string{"@prod", "--release"}, activity.KindRelease, "not enough space for a snapshot"},
		// The current release's code alone: devopsy.data=pause, neither true nor false.
		{nil, "FAKE_APP=pause\n", []string{"@prod", "--reload"}, activity.KindReload, "devopsy.data=pause"},
		{nil, "FAKE_APP=pause\n", []string{"@prod", "--release"}, activity.KindRelease, "devopsy.data=pause"},
	} {
		write(t, s.log+".current.shop-prod", c.label, 0o644)
		before := len(activityLines(t, host))
		out, code := s.run(c.extra, c.args...)
		var end *activity.Line
		for _, l := range activityLines(t, host)[before:] {
			if l.Kind == c.kind && l.Phase == activity.PhaseEnd {
				end = &l
			}
		}
		if code != 1 || !strings.Contains(out, c.says) || end == nil || end.Result != activity.ResultRefused {
			t.Errorf("%v %v (%d): ended as %+v, want %s\n%s", c.extra, c.args, code, end, activity.ResultRefused, out)
		}
	}
}

// A rollback to a release whose config gives it no rollback run step is refused before anything
// changes, said by one error, never failed in its before step. No run step is --release-steps'
// check phase's refusal alone; another phase fails with 1.
func TestActivityRollbackWithNoStepsRefused(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	s.releaseProd(nil)
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@prod", "--rollback", "--yes")
	ops := opsSummary(t, activityLines(t, host), before)
	if code != 1 || len(ops) != 1 || !strings.HasPrefix(ops[0], "rollback start | rollback end refused ") || strings.Count(out, "devopsy: error: ") != 1 || !strings.Contains(out, "no rollback run step") {
		t.Errorf("a rollback with no rollback run step (%d): %q\n%s", code, ops, out)
	}
	current := filepath.Join(s.root, "shop", "prod", "current")
	asking := append(slices.Clip(s.env), remote.CheckCodesEnv+"=1")
	for phase, want := range map[string]int{"check": remote.CheckRefusedExit, "run": 1, "after": 1} {
		if out, code := runDevopsy(t, current, asking, "--release-steps", "rollback", phase); code != want {
			t.Errorf("--release-steps rollback %s with no rollback run step: exit %d, want %d\n%s", phase, code, want, out)
		}
	}
}

// A push whose check fails without refusing (Docker not answering on the parent, as it reads
// its labels or its data's windows) ends failed, never refused, and exits 1: the operator
// answers abort, and the holder ends failed, step copy.
func TestActivityOfPushChecksFailing(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, fake string }{
		// The labels' read alone fails, from current with devopsy's compose file: the data's
		// windows, read before it from the release's directory, still answer.
		{"labels", `if [ -n "${DEVOPSY_SYNC_TO_DIR:-}" ] && [ "$1" = compose ]; then
  case " $* " in *"/current/.devopsy/compose.yaml -f "*" config "*) echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?" >&2; exit 1 ;; esac
fi
`},
		{"data's windows", `if [ -n "${DEVOPSY_SYNC_TO_DIR:-}" ] && [ "$1" = compose ]; then
  case " $* " in *" config "*) echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?" >&2; exit 1 ;; esac
fi
`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			s.releaseProd(nil)
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				t.Fatalf("dev (%d):\n%s", code, out)
			}
			write(t, s.log+".shop-prod", c.fake, 0o644)
			before := len(activityLines(t, host))
			out, _ := s.run(nil, "@dev", "--sync", "--yes")
			if got, want := strings.Join(opsSummary(t, activityLines(t, host)[before:], 0), "\n"), "sync start | push start | push end failed step=check exit=1 | sync end failed step=copy exit=1"; got != want {
				t.Errorf("a push whose %s did not read:\n%s\nwant:\n%s\n%s", c.name, got, want, out)
			}
		})
	}
}

// A sync's holder killed outright in its run step, past its complete copy (its mark cleared, its
// record gone), leaves the child marked cut as an activation past its switch is (ActivatingFile,
// the holder's kind, the parent): --status warns of it with its fixes, a sync again or a
// release, --releases marks the release CUT, and a reload is refused. The next lock-taker sweeps
// the holder as cut past its copy, by the last sync's id. A sync's run step clears the mark, and
// a release replaces it.
func TestActivityOfAHolderCutInItsRunStep(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("FAKE_KILL_RUN reads /proc")
	}
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	mark := filepath.Join(dev, remote.ActivatingFile)
	cut := func() string {
		t.Helper()
		killed := filepath.Join(t.TempDir(), "killed")
		out, _ := s.run([]string{"FAKE_KILL_RUN=" + killed}, "@dev", "--sync", "--yes")
		if !fileExists(killed) {
			t.Fatalf("the holder's run step never ran:\n%s", out)
		}
		return out
	}
	out := cut()
	a := remote.ParseActivating(readString(mark))
	if a == nil || a.Kind != activity.KindSync || "releases/"+a.ID != s.current("dev") || a.From == "" {
		t.Fatalf("the holder killed in its run step left the mark %q, want its kind, the current release and the parent\n%s", readString(mark), out)
	}
	words := "the sync from " + a.From + " was cut off past its copy"
	if status, _ := s.run(nil, "@dev", "--status"); !strings.Contains(status, words) || !strings.Contains(status, "@dev --sync") || !strings.Contains(status, "@dev --release") {
		t.Errorf("--status on a holder cut in its run step does not say it with its fixes:\n%s", status)
	}
	if releases, _ := s.run(nil, "@dev", "--releases"); !strings.Contains(releases, "CUT") {
		t.Errorf("--releases on a holder cut in its run step marks no release CUT:\n%s", releases)
	}
	if reload, code := s.run(nil, "@dev", "--reload"); code == 0 || !strings.Contains(reload, words) || !strings.Contains(reload, "nothing reloaded") {
		t.Errorf("a reload of a child whose holder was cut in its run step (%d):\n%s", code, reload)
	}
	var end *activity.Line
	for _, l := range activityLines(t, host) {
		if l.Kind == activity.KindSync && l.Env == "shop/dev" && l.Phase == activity.PhaseEnd {
			end = &l
		}
	}
	if end == nil || end.Result != activity.ResultCut || end.At != activity.AtCopied {
		t.Errorf("the holder killed in its run step: %+v, want cut past its copy\n%s", end, out)
	}
	if again, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 || fileExists(mark) {
		t.Errorf("a sync's run step left the cut holder's mark (%d), %q:\n%s", code, readString(mark), again)
	}
	cut()
	if next, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 || fileExists(mark) {
		t.Errorf("a release over the cut holder's mark left it (%d), %q:\n%s", code, readString(mark), next)
	}
}

// A holder killed once its run step went through, in the record's step that starts what its
// finish left down (its mark cleared), is swept by what it left down, never as cut past its copy
// before its run step finished (sweptAt's copied, only under a sync's mark on current).
func TestActivityOfAHolderCutPastItsRunStep(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("FAKE_CUT_HOW=kill reads /proc")
	}
	staged := func() (*syncSetup, string) {
		s, host := activitySetup(t)
		s.releaseProd(nil)
		if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
			t.Fatalf("dev (%d):\n%s", code, out)
		}
		return s, host
	}
	// The start-left's start: the last start of dev's services, once its finish's failed.
	s, _ := staged()
	count := filepath.Join(t.TempDir(), "count")
	if out, code := s.run([]string{"FAIL_START=shop-dev", "FAKE_CUT_COUNT=" + count}, "@dev", "--sync", "--yes"); code != 1 {
		t.Fatalf("the sync whose starts fail (%d):\n%s", code, out)
	}
	at := 0
	for i, l := range strings.Split(strings.TrimSpace(readString(count)), "\n") {
		if strings.HasPrefix(l, "shop-dev ") && strings.Contains(l, " start ") {
			at = i + 1
		}
	}
	if at == 0 {
		t.Fatalf("no start of dev's services among the calls:\n%s", readString(count))
	}
	s, host := staged()
	count = filepath.Join(t.TempDir(), "count")
	from := len(activityLines(t, host))
	out, _ := s.run([]string{"FAIL_START=shop-dev", "FAKE_CUT_COUNT=" + count, "FAKE_CUT_AT=" + strconv.Itoa(at), "FAKE_CUT_HOW=kill"}, "@dev", "--sync", "--yes")
	dev := filepath.Join(s.root, "shop", "dev")
	log := readString(filepath.Join(dev, s.current("dev"), remote.ServerLogFile))
	if !strings.Contains(log, "deploy in shop-dev") || fileExists(filepath.Join(dev, remote.ActivatingFile)) {
		t.Fatalf("the holder was not killed past its run step, its mark cleared:\n%s\n--- the server's log:\n%s", out, log)
	}
	// The next lock-taker ends the cut holder's record.
	if again, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 {
		t.Fatalf("the next sync (%d):\n%s", code, again)
	}
	var cut *activity.Line
	ls := activityLines(t, host)[from:]
	for i, l := range ls {
		if l.Kind == activity.KindSync && l.Env == "shop/dev" && l.Phase == activity.PhaseEnd && l.Result == activity.ResultCut {
			cut = &ls[i]
		}
	}
	if cut == nil {
		t.Fatalf("no cut end of the killed holder among %+v", ls)
	}
	if cut.At == activity.AtCopied {
		t.Errorf("a holder killed once its run step went through is ended cut %q, at %s: its run step finished", cut.Msg, cut.At)
	}
}

// A reset whose copy went in whole (its mark cleared) and whose services could not be made,
// not by its finish nor once its run step went through, ends live-services-down, exit 1, those
// it was to make (its record's make lines) on its end and in its left-down notes: its wipe left
// no stop line to name them.
func TestActivityOfAResetWhoseServicesWereNotMade(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	before := len(activityLines(t, host))
	out, _ := s.run([]string{"FAIL_UP=shop-dev"}, "@dev", "--reset", "--yes")
	ls := activityLines(t, host)[before:]
	dev := filepath.Join(s.root, "shop", "dev")
	if left := fakeDown(s, "shop-dev"); len(left) == 0 || readMark(dev) != nil {
		t.Fatalf("the reset's copy complete and its services not made is not staged: %q down, its mark %+v\n%s", left, readMark(dev), out)
	}
	end := syncEnd(ls, activity.KindReset, "shop/dev")
	if end == nil {
		t.Fatalf("no end of the reset:\n%s", out)
	}
	if end.Result != activity.ResultLiveServicesDown || end.Exit == nil || *end.Exit != 1 || len(end.Down) == 0 || len(notesOf(ls, activity.KindLeftDown, "shop/dev")) == 0 {
		t.Errorf("a reset whose services were not made ends %s (%q) with down %v and %d left-down notes: %v have no container\n%s",
			end.Result, end.Msg, end.Down, len(notesOf(ls, activity.KindLeftDown, "shop/dev")), fakeDown(s, "shop-dev"), out)
	}
}

// The record's step after a run step makes a make line with its dependencies, as the finish's
// create and a settle do (makeOpts): a reset whose finish could not make app, which depends on db
// outside the child's set (its container gone with the wipe), and whose run step ups nothing,
// makes db with app.
func TestStartLeftMakesAMakeLineWithItsDependencies(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// db carries no data and no label on either side: app's dependency alone, which an up of
	// app makes with it, as Compose does (FAKE_UP_DEPS), unless --no-deps.
	s.labels("FAKE_DB=none\nFAKE_UP_DEPS=1")
	// The finish's create fails once, nothing made: app is left to make (its make line).
	failed := filepath.Join(t.TempDir(), "create-failed")
	write(t, s.log+".shop-dev", `FAKE_DB=none
FAKE_UP_DEPS=1
case "$*" in
  *" up -d --wait "*) [ -e '`+failed+`' ] || { : >'`+failed+`'; exit 1; } ;;
esac
`, 0o644)
	from := len(activityLines(t, host))
	out, code := s.run(nil, "@dev", "--reset", "--yes")
	ls := activityLines(t, host)[from:]
	if !fileExists(failed) || len(notesOf(ls, activity.KindLeftDown, "shop/dev")) == 0 {
		t.Fatalf("the finish's create did not fail and leave app to make, the case is not staged (%d):\n%s", code, out)
	}
	end := syncEnd(ls, activity.KindReset, "shop/dev")
	down := fakeDown(s, "shop-dev")
	if end == nil || slices.Contains(down, "app") {
		t.Fatalf("the record's step did not make app (%d), its end %+v, %v down:\n%s", code, end, down, out)
	}
	if slices.Contains(down, "db") {
		t.Errorf("a reset whose finish could not make app ended %s (%d) with app made by the record's step and db, which app depends on, without a container: the finish's create and a settle make a make line with its dependencies\n%s", end.Result, code, out)
	}
}

// syncEnd is the last end of kind on env among ls, nil with none.
func syncEnd(ls []activity.Line, kind, env string) *activity.Line {
	for i := len(ls) - 1; i >= 0; i-- {
		if l := ls[i]; l.Kind == kind && l.Env == env && l.Phase == activity.PhaseEnd {
			return &ls[i]
		}
	}
	return nil
}

// notesOf are the notes of kind on env among ls.
func notesOf(ls []activity.Line, kind, env string) []activity.Line {
	var notes []activity.Line
	for _, l := range ls {
		if l.Kind == kind && l.Env == env && l.Phase == activity.PhaseNote {
			notes = append(notes, l)
		}
	}
	return notes
}

// Services a sync stopped that do not start again are noted at once and on its end whatever
// came of its copy, live-services-down only after a complete copy its finish accepted, else
// failed in its start (the push) or its finish (the holder): a push whose copy failed, the
// parent's services not started again; a holder whose push failed before writing, the child's
// services not started again by its abort.
func TestActivityOfSyncsLeavingServicesDown(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	before := len(activityLines(t, host))
	out, code := s.run([]string{"FAIL_RSYNC=23", "FAIL_START=shop-prod"}, "@dev", "--sync", "--yes")
	ls := activityLines(t, host)[before:]
	if left := fakeDown(s, "shop-prod"); len(left) == 0 {
		t.Fatalf("the parent's services all run: the case is not staged")
	}
	if push := syncEnd(ls, activity.KindPush, "shop/prod"); code != 1 || push == nil || push.Result != activity.ResultFailed || push.Step != phaseStart || len(push.Down) == 0 ||
		len(notesOf(ls, activity.KindLeftDown, "shop/prod")) != 1 || !strings.HasSuffix(push.Msg, report.Names(push.Down).String()+" did not start again") {
		t.Errorf("a push whose copy failed, the parent's services not started again (%d): its end %+v, %d left-down notes\n%s", code, push, len(notesOf(ls, activity.KindLeftDown, "shop/prod")), out)
	}
	if out, code := s.run(nil, "@prod", "--release"); code != 0 {
		t.Fatalf("prod again (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 {
		t.Fatalf("dev synced again (%d):\n%s", code, out)
	}
	before = len(activityLines(t, host))
	out, code = s.run([]string{"FAIL_STOP=shop-prod", "FAIL_START=shop-dev"}, "@dev", "--sync", "--yes")
	ls = activityLines(t, host)[before:]
	if left := fakeDown(s, "shop-dev"); len(left) == 0 {
		t.Fatalf("the child's services all run: the case is not staged\n%s", out)
	}
	if holder := syncEnd(ls, activity.KindSync, "shop/dev"); code != 1 || holder == nil || holder.Result != activity.ResultFailed || holder.Step != "finish" || len(holder.Down) == 0 ||
		len(notesOf(ls, activity.KindLeftDown, "shop/dev")) != 1 {
		t.Errorf("a holder whose push failed, the child's services not started again by its abort (%d): its end %+v, %d left-down notes\n%s", code, holder, len(notesOf(ls, activity.KindLeftDown, "shop/dev")), out)
	}
	// A holder whose finish accepted the copy, the child's services not started again, says it
	// as a warning naming them (its left-down note's), the run step going on, the start's error
	// under it, and goes on to its run step: one that brings them up ends ok with the
	// finish's left-down note; one past which they stay down ends live-services-down, exit 1,
	// noted again with what stays down; one whose run step fails ends live-step-failed and
	// starts nothing after it, what stays down kept in the record for the next sync, its error
	// naming it with the way to start it.
	for _, c := range []struct {
		name, deploy, result string
		code, notes          int
		down                 bool
	}{
		{"the run step brings them up", "FAKE_DEPLOY_UP=1", activity.ResultOK, 0, 1, false},
		{"they stay down past the run step", "", activity.ResultLiveServicesDown, 1, 2, true},
		{"the run step fails", "FAKE_FAIL_DEPLOY=1", activity.ResultLiveStepFailed, 3, 1, true},
	} {
		if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 || len(fakeDown(s, "shop-dev")) != 0 {
			t.Fatalf("%s: dev synced before (%d), %v down:\n%s", c.name, code, fakeDown(s, "shop-dev"), out)
		}
		before = len(activityLines(t, host))
		out, code = s.run([]string{"FAIL_START=shop-dev", c.deploy}, "@dev", "--sync", "--yes")
		ls = activityLines(t, host)[before:]
		left := fakeDown(s, "shop-dev")
		holder := syncEnd(ls, activity.KindSync, "shop/dev")
		notes := notesOf(ls, activity.KindLeftDown, "shop/dev")
		if holder == nil || code != c.code || holder.Result != c.result || len(notes) != c.notes || (len(left) > 0) != c.down ||
			!strings.Contains(out, "devopsy: warning: "+report.JoinAnd(notes[0].Down)+" did not start again\n"+
				"devopsy: | the run step runs anyway, and once it goes through, devopsy starts what is still down\n"+
				"devopsy: | docker compose start: exit status 1\n") || strings.Contains(out, "devopsy: error: docker compose start") {
			t.Errorf("%s (%d): its end %+v, %d left-down notes, %v down\n%s", c.name, code, holder, len(notesOf(ls, activity.KindLeftDown, "shop/dev")), left, out)
			continue
		}
		rec := readString(filepath.Join(s.root, "shop", "dev", syncState))
		for _, d := range left {
			if !strings.Contains(rec, "stop "+d+" ") {
				t.Errorf("%s: %s is down, and not in the record %q", c.name, d, rec)
			}
		}
		if slices.Sort(left); c.result == activity.ResultLiveServicesDown && !slices.Equal(holder.Down, left) {
			t.Errorf("%s: its end names %v down, %v are", c.name, holder.Down, left)
		}
		// A failed run step's error names what is still down with the way to start it, as the
		// left-down end does.
		if c.result == activity.ResultLiveStepFailed && (!strings.Contains(out, "devopsy: | "+report.Names(holder.Down).String()+", which the sync stopped, did not start again\n") || !strings.Contains(out, "$ devopsy @dev up -d\n")) {
			t.Errorf("%s: the run step's error does not name %v down with up -d:\n%s", c.name, holder.Down, out)
		}
	}
	// A start that brings back part of them (db comes up, app does not): the finish's note and
	// the end name only what is down.
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 || len(fakeDown(s, "shop-dev")) != 0 {
		t.Fatalf("dev synced before a part start (%d):\n%s", code, out)
	}
	write(t, s.log+".shop-dev", `case "$*" in *" start "*db*) [ -z "${FAKE_PART_START:-}" ] || { grep -vx db "$DOCKER_LOG.stopped.shop-dev" >"$DOCKER_LOG.stopped.shop-dev.new"; mv "$DOCKER_LOG.stopped.shop-dev.new" "$DOCKER_LOG.stopped.shop-dev"; } ;; esac
`, 0o644)
	before = len(activityLines(t, host))
	out, code = s.run([]string{"FAIL_START=shop-dev", "FAKE_PART_START=1"}, "@dev", "--sync", "--yes")
	ls = activityLines(t, host)[before:]
	if left := fakeDown(s, "shop-dev"); !slices.Equal(left, []string{"app"}) {
		t.Fatalf("a part start left %v down, want app alone: the case is not staged (%d)\n%s", left, code, out)
	}
	notes := notesOf(ls, activity.KindLeftDown, "shop/dev")
	if holder := syncEnd(ls, activity.KindSync, "shop/dev"); holder == nil || code != 1 || holder.Result != activity.ResultLiveServicesDown || !slices.Equal(holder.Down, []string{"app"}) || len(notes) == 0 || !slices.Equal(notes[0].Down, []string{"app"}) {
		t.Errorf("a finish whose start brought back db alone (%d): its end %+v, its notes %+v, want app alone\n%s", code, holder, notes, out)
	}
}

// A push interrupted once it stopped the parent's services (its session gone, the watcher's
// signal), whose start of them again then fails, ends failed in its start, never cancelled,
// those services on its end and in its left-down note: they are down.
func TestActivityOfAPushInterruptedLeavingServicesDown(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// The parent's stop alone held, once its services are stopped: the child's is not.
	held := filepath.Join(t.TempDir(), "stopped")
	write(t, s.log+".shop-prod", "FAKE_STOPPED_WAIT="+held+"\n", 0o644)
	before := len(activityLines(t, host))
	cmd, out := s.start([]string{"FAIL_START=shop-prod"}, nil, "@dev", "--sync", "--yes")
	waitFile(t, held, "the push's stop of the parent's services", startWait, out.String)
	push, err := strconv.Atoi(strings.TrimSpace(readString(held)))
	if err != nil {
		t.Fatalf("the push's pid: %v", err)
	}
	// The push's devopsy interrupted, as the watcher of its session gone does it.
	if err := syscall.Kill(push, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	write(t, held+".go", "", 0o644)
	_ = cmd.Wait()
	if left := fakeDown(s, "shop-prod"); len(left) == 0 {
		t.Fatalf("the parent's services all run: the case is not staged\n%s", out.String())
	}
	ls := activityLines(t, host)[before:]
	end := syncEnd(ls, activity.KindPush, "shop/prod")
	if end == nil {
		t.Fatalf("no end of the push:\n%s", out.String())
	}
	if end.Result == activity.ResultFailed && end.Step == phaseCopy {
		t.Fatalf("the push copied before its interrupt (%s %s): the case is not staged\n%s", end.Result, end.Step, out.String())
	}
	if end.Result != activity.ResultFailed || end.Step != phaseStart || len(end.Down) == 0 || len(notesOf(ls, activity.KindLeftDown, "shop/prod")) != 1 {
		t.Errorf("a push interrupted with the parent's services stopped, their start failing, ends %s (%q) with down %v and %d left-down notes: %v stay down\n%s",
			end.Result, end.Msg, end.Down, len(notesOf(ls, activity.KindLeftDown, "shop/prod")), fakeDown(s, "shop-prod"), out.String())
	}
}

// A holder's start comes before its wait for the child's release lock, so the wait has its end
// whatever comes of it: given up, busy with exit 75; its session gone meanwhile, cancelled by
// its watcher, once, the script's own exit after it writing none; the lock had, the sync's own.
// Its record is there through the wait and gone at its end (its lock is the fake flock's
// here: TestActivitySweep has a held record skipped). The lock is busy only for the holder: a
// sync's first wait for it is the write of what it inherits, which writes no line.
func TestActivityOfAHolderWaitingForTheLock(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		mode, flock string
		want, exit  string
	}{
		{"given up", "1", activity.ResultBusy, "75"},
		{"had", "0", activity.ResultOK, ""},
		{"its session gone", "1", activity.ResultCancelled, ""},
	} {
		t.Run(c.mode, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			s.releaseProd(nil)
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				t.Fatalf("dev (%d):\n%s", code, out)
			}
			// The release lock (fd 9) is free for the first script that asks (the inherit's
			// write) and held for the second, the holder, whose wait takes until waited.go.
			dir := t.TempDir()
			asked, waited := filepath.Join(dir, "asked"), filepath.Join(dir, "waited")
			s.fake("flock", "#!/bin/sh\n"+testfile.Waits+`echo "flock $*" >> "$DOCKER_LOG"
case "$*" in
  '-n 9') echo asked >>`+remote.Quote(asked)+`; [ "$(wc -l <`+remote.Quote(asked)+` | tr -d ' ')" != 2 ] || exit 1 ;;
  '-w 600 9') : >`+remote.Quote(waited)+`; waitFor `+remote.Quote(waited+".go")+` 20; exit `+c.flock+` ;;
esac
exit 0
`)
			dev := filepath.Join(s.root, "shop", "dev")
			before := len(activityLines(t, host))
			cmd, out := s.start(nil, nil, "@dev", "--sync", "--yes")
			waitFile(t, waited, "the holder's wait for the lock", startWait, out.String)
			ends := func() (n int, last activity.Line) {
				for _, l := range activityLines(t, host)[before:] {
					if l.Kind == activity.KindSync && l.Phase == activity.PhaseEnd {
						n, last = n+1, l
					}
				}
				return n, last
			}
			records := 0
			for _, r := range activity.Records(dev) {
				if r.Kind == activity.KindSync && !r.New && !r.Taken {
					records++
				}
			}
			if n, _ := ends(); records != 1 || n != 0 {
				t.Errorf("the holder waiting for the lock: %d records of its own, %d ends; want its record and no end yet\n%s", records, n, out.String())
			}
			if c.want == activity.ResultCancelled {
				// The operator killed outright: the session's end reaches the watcher.
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
					if n, _ := ends(); n > 0 {
						break
					}
					if time.Since(start) > 20*time.Second {
						t.Fatalf("the watcher never ended the holder whose session went:\n%s", out.String())
					}
				}
			}
			write(t, waited+".go", "", 0o644)
			_ = cmd.Wait()
			// The script's exit, its record gone with its end.
			for start := time.Now(); len(activity.Records(dev)) > 0; time.Sleep(50 * time.Millisecond) {
				if time.Since(start) > 20*time.Second {
					t.Fatalf("the holder's record stayed: %v\n%s", activity.Records(dev), out.String())
				}
			}
			n, end := ends()
			exit := ""
			if end.Exit != nil {
				exit = strconv.Itoa(*end.Exit)
			}
			if n != 1 || end.Result != c.want || exit != c.exit {
				t.Errorf("the holder's ends: %d, the last %s exit %q; want one, %s exit %q\n%s", n, end.Result, exit, c.want, c.exit, out.String())
			}
		})
	}
}

// A sync refused past the push's checks (here an entry the child has as another kind) ends
// both sides refused, the push exiting PushRefusedExit as for its checks' refusals, and says
// one error, the refusal's own, its outcome after it as info.
func TestActivityOfASyncRefusedForAnEntryOfAnotherKind(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// The child's entry is a file, the parent's a directory.
	if err := os.RemoveAll(filepath.Join(s.mnt("dev"), "storage")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(s.mnt("dev"), "storage"), "a file\n", 0o644)
	before := len(activityLines(t, host))
	out, _ := s.run(nil, "@dev", "--sync", "--yes")
	got := strings.Join(opsSummary(t, activityLines(t, host)[before:], 0), "\n")
	if want := "sync start | push start | push end refused exit=" + strconv.Itoa(remote.PushRefusedExit) + " | sync end refused exit=1"; got != want || strings.Count(out, "devopsy: error: ") != 1 {
		t.Errorf("a sync refused for an entry of another kind, %d errors:\n%s\nwant:\n%s\n%s", strings.Count(out, "devopsy: error: "), got, want, out)
	}
}

// A left-down file is a finish's of its own holder alone: one an earlier holder left (killed
// before it read it) never fails a sync that went through.
func TestActivityOfASyncOverAnotherHoldersLeftDownFile(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	write(t, filepath.Join(s.root, "shop", "dev", remote.LeftDownFile), "db\n", 0o644)
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	got := strings.Join(opsSummary(t, activityLines(t, host)[before:], 0), "\n")
	if want := "sync start | push start | push end ok | sync end ok"; code != 0 || got != want {
		t.Errorf("a sync that went through over a left-down file left by another (%d):\n%s\nwant:\n%s\n%s", code, got, want, out)
	}
}

// A finish abort whose labels do not read (Docker failing for that devopsy alone) goes on with
// the record: it starts again what the sync stopped on the child; what does not start ends the
// holder failed in its finish, those services on its end and in one left-down note, never
// refused or cancelled with them down. Here the push refuses (a stream the parent has no
// export for), the child's import past its list.
func TestActivityOfAFinishAbortWhoseLabelsDoNotRead(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		what string
		env  []string
	}{
		{"its services started again", nil},
		{"its services not starting", []string{"FAIL_START=shop-dev"}},
	} {
		t.Run(c.what, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			s.releaseProd(nil)
			write(t, filepath.Join(s.dot, "capabilities", "data", "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
			// The finish hooks say what they are told is stopped.
			hooks := filepath.Join(t.TempDir(), "hooks")
			write(t, filepath.Join(s.dot, "capabilities", "data", "finish"), "#!/bin/sh\necho \"$1 $2 ${DEVOPSY_DATA_STOP:-}\" >> \""+hooks+"\"\n", 0o755)
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				t.Fatalf("dev (%d):\n%s", code, out)
			}
			s.labels("FAKE_DB=stream+own")
			// The child's compose config fails for the devopsy that runs its finish alone: its
			// prepare and its list read the labels.
			unread := filepath.Join(t.TempDir(), "unread")
			write(t, s.log+".shop-dev", "FAKE_DB=stream+own\n"+`case "$*" in *" config --format json")
  case "$({ tr '\0' ' ' <"/proc/$PPID/cmdline"; } 2>/dev/null || ps -o args= -p "$PPID" 2>/dev/null)" in
    *"--sync-services finish "*) : >`+unread+`; FAIL_CONFIG=shop-dev ;;
  esac ;;
esac
`, 0o644)
			s.logs()
			before := len(activityLines(t, host))
			out, code := s.run(c.env, "@dev", "--sync", "--yes")
			ls := activityLines(t, host)[before:]
			docker, _ := s.logs()
			if !fileExists(unread) || !regexp.MustCompile(`(?m)^shop-dev .* stop `).MatchString(docker) {
				t.Fatalf("the child's finish read its labels (%v), or its prepare stopped nothing: the case is not staged (%d)\n%s", !fileExists(unread), code, out)
			}
			end, down := syncEnd(ls, activity.KindSync, "shop/dev"), fakeDown(s, "shop-dev")
			notes := notesOf(ls, activity.KindLeftDown, "shop/dev")
			switch {
			case end == nil:
				t.Fatalf("no end of the sync (%d):\n%s", code, out)
			case c.env == nil && (len(down) != 0 || end.Result != activity.ResultRefused || len(notes) != 0):
				t.Errorf("an abort whose labels did not read: %v down, the sync ends %s (%q), %d left-down notes\n%s", down, end.Result, end.Msg, len(notes), out)
			case c.env != nil && (len(down) == 0 || end.Result != activity.ResultFailed || end.Step != "finish" || len(end.Down) == 0 || len(notes) != 1):
				t.Errorf("an abort whose labels did not read, its start failing: %v down, the sync ends %s %s (%q) with down %v, %d left-down notes\n%s", down, end.Result, end.Step, end.Msg, end.Down, len(notes), out)
			}
			// The child's hook is told what its abort starts: what the sync stopped itself.
			if h := readString(hooks); !regexp.MustCompile(`(?m)^child abort \S`).MatchString(h) {
				t.Errorf("the finish child abort hook is told nothing stopped:\n%s", h)
			}
		})
	}
}

// The parent's start gate refusing a push (a bind source leading out of its entry through a
// link, the parent's set running) is a refusal before anything stops: both sides end refused,
// and the run says one error, the gate's own.
func TestActivityOfAPushRefusedByTheParentsStartGate(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	write(t, s.log+".shop-prod", "FAKE_APP_MOUNT2=/storage/public\n", 0o644)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	if err := os.Symlink("/", filepath.Join(s.mnt("prod"), "storage", "public")); err != nil {
		t.Fatal(err)
	}
	s.logs()
	before := len(activityLines(t, host))
	out, _ := s.run(nil, "@dev", "--sync", "--yes")
	docker, _ := s.logs()
	if !strings.Contains(out, "nothing started") || strings.Contains(readString(s.log+".stopped.shop-prod"), "db") {
		t.Fatalf("the parent's start gate did not refuse before its stop: the case is not staged\n%s\n%s", out, docker)
	}
	got := strings.Join(opsSummary(t, activityLines(t, host)[before:], 0), "\n")
	if want := "sync start | push start | push end refused exit=" + strconv.Itoa(remote.PushRefusedExit) + " | sync end refused exit=1"; got != want || strings.Count(out, "devopsy: error: ") != 1 {
		t.Errorf("a sync refused by the parent's start gate, %d errors:\n%s\nwant:\n%s\n%s", strings.Count(out, "devopsy: error: "), got, want, out)
	}
}

// A push interrupted on its own server (a signal to the push there, the operator untouched)
// before anything was copied ends cancelled, exiting 130, which the operator answers as a cancel:
// both sides end cancelled, as one interrupted from the operator's side does.
func TestActivityOfAPushInterruptedOnItsServer(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("finds the push by its command line in /proc")
	}
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.logs()
	dir := t.TempDir()
	wait, pidFile := filepath.Join(dir, "check"), filepath.Join(dir, "push")
	// The parent's reflink check names the devopsy that runs it: the push.
	write(t, s.log+".shop-prod", `case "$*" in "run "*"-reflink "*) echo "$PPID" >`+pidFile+` ;; esac`+"\n", 0o644)
	before := len(activityLines(t, host))
	outFile, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "@dev", "--sync", "--yes")
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = s.project, strings.NewReader(""), outFile, outFile
	cmd.Env = append(append([]string{}, s.env...), "FAKE_REFLINK=1", "FAKE_RUN_WAIT="+wait, "FAKE_RUN_WAIT_ON=-reflink ")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	defer func() {
		write(t, wait+".go", "", 0o644)
		select {
		case <-done:
		case <-time.After(startWait):
			_ = cmd.Process.Kill()
			<-done
		}
	}()
	waitFile(t, wait, "the push's reflink check", startWait, func() string { return readString(outFile.Name()) })
	pid, _ := strconv.Atoi(strings.TrimSpace(readString(pidFile)))
	cmdline, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if pid <= 1 || !strings.Contains(string(cmdline), "--sync-push") {
		t.Fatalf("the reflink check's parent is no push (%d %q): the case is not staged\n%s", pid, cmdline, readString(outFile.Name()))
	}
	// A signal to the push alone, as one on the parent's server would send it.
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(startWait):
		t.Fatalf("the sync never ended:\n%s", readString(outFile.Name()))
	}
	ls := activityLines(t, host)[before:]
	got := strings.Join(opsSummary(t, ls, 0), "\n")
	push, sync := syncEnd(ls, activity.KindPush, "shop/prod"), syncEnd(ls, activity.KindSync, "shop/dev")
	switch {
	case push == nil || push.Result != activity.ResultCancelled:
		t.Fatalf("the push did not end cancelled: the case is not staged\n%s\n%s", got, readString(outFile.Name()))
	case push.Exit == nil || *push.Exit != 130 || sync == nil || sync.Result != activity.ResultCancelled:
		t.Errorf("a push interrupted on its server before anything was copied: its sync does not end cancelled as the push does\n%s\n%s", got, readString(outFile.Name()))
	}
}

// A refused sync whose finish abort hook then fails, on either side, ends failed in its finish,
// the hook's failure said, as a finish hook failing elsewhere does: never refused, which says the
// hook ran clean. The parent's failing ends the push failed, exit 1; the child's, the holder.
func TestActivityOfARefusedSyncWhoseFinishHookFails(t *testing.T) {
	t.Parallel()
	for _, side := range []string{"parent", "child"} {
		t.Run(side, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			write(t, filepath.Join(s.dot, "capabilities", "data", "finish"), "#!/bin/sh\n[ \"$1 $2\" != \""+side+" abort\" ] || exit 3\n", 0o755)
			s.releaseProd(nil)
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				t.Fatalf("dev (%d):\n%s", code, out)
			}
			// The child's entry is a file, the parent's a directory: the push refuses.
			if err := os.RemoveAll(filepath.Join(s.mnt("dev"), "storage")); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(s.mnt("dev"), "storage"), "a file\n", 0o644)
			before := len(activityLines(t, host))
			out, _ := s.run(nil, "@dev", "--sync", "--yes")
			ls := activityLines(t, host)[before:]
			push, sync := syncEnd(ls, activity.KindPush, "shop/prod"), syncEnd(ls, activity.KindSync, "shop/dev")
			got := strings.Join(opsSummary(t, ls, 0), "\n")
			if push == nil || sync == nil || !strings.Contains(out, "finish "+side+" abort") {
				t.Fatalf("the sync did not end, or its finish hook did not fail: the case is not staged\n%s\n%s", got, out)
			}
			wantPush := activity.ResultRefused
			if side == "parent" {
				wantPush = activity.ResultFailed
				if push.Step != "finish" || push.Exit == nil || *push.Exit != 1 {
					t.Errorf("the push whose finish hook failed ends in %q, exit %v", push.Step, push.Exit)
				}
			}
			if push.Result != wantPush || sync.Result != activity.ResultFailed || (side == "child" && sync.Step != "finish") {
				t.Errorf("a refused sync whose finish %s abort hook failed:\n%s\n%s", side, got, out)
			}
		})
	}
}

// A push signalled on its own server before the child claimed its gate (a stream's import
// waiting in its up, nothing rsynced) wrote nothing: it ends as its sync does, cancelled, its
// first change counted only from the child's claim (childClaimed on one server).
func TestActivityOfAPushSignalledBeforeTheChildsClaim(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("finds the push by its process tree in /proc")
	}
	s, host := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho dump of $1\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.logs()
	up := filepath.Join(t.TempDir(), "up")
	write(t, s.log+".shop-prod", "FAKE_APP=keep\nFAKE_DB=stream\n", 0o644)
	write(t, s.log+".shop-dev", "FAKE_APP=keep\nFAKE_DB=stream\nFAKE_UP_WAIT="+up+"\n", 0o644)
	before := len(activityLines(t, host))
	outFile, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "@dev", "--sync", "--yes")
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = s.project, strings.NewReader(""), outFile, outFile
	cmd.Env = append([]string{}, s.env...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	defer func() {
		write(t, up+".go", "", 0o644)
		select {
		case <-done:
		case <-time.After(startWait):
			_ = cmd.Process.Kill()
			<-done
		}
	}()
	waitFile(t, up, "the child's import's up", startWait, func() string { return readString(outFile.Name()) })
	// The push is an ancestor of the import's devopsy, which ran the up.
	push := 0
	pid, _ := strconv.Atoi(strings.TrimSpace(readString(up)))
	for p := pid; p > 1 && push == 0; {
		if cmdline, _ := os.ReadFile("/proc/" + strconv.Itoa(p) + "/cmdline"); strings.Contains(string(cmdline), "--sync-push") {
			push = p
		}
		stat := readString("/proc/" + strconv.Itoa(p) + "/stat")
		f := strings.Fields(stat[strings.LastIndexByte(stat, ')')+1:])
		if len(f) < 2 {
			break
		}
		p, _ = strconv.Atoi(f[1])
	}
	if push == 0 {
		t.Fatalf("no push above the import's up (%d): the case is not staged\n%s", pid, readString(outFile.Name()))
	}
	if err := syscall.Kill(push, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	write(t, up+".go", "", 0o644)
	select {
	case <-done:
	case <-time.After(startWait):
		t.Fatalf("the sync never ended:\n%s", readString(outFile.Name()))
	}
	ls := activityLines(t, host)[before:]
	got := strings.Join(opsSummary(t, ls, 0), "\n")
	pe, se := syncEnd(ls, activity.KindPush, "shop/prod"), syncEnd(ls, activity.KindSync, "shop/dev")
	switch {
	case pe == nil || se == nil || fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)):
		t.Fatalf("the sync did not end with nothing written: the case is not staged\n%s\n%s", got, readString(outFile.Name()))
	case pe.Result != se.Result || pe.Result != activity.ResultCancelled:
		t.Errorf("a push signalled before the child's claim ends %s, its sync %s: one sync, two outcomes\n%s\n%s", pe.Result, se.Result, got, readString(outFile.Name()))
	}
}

// An export on a target is an operation of the log's, on the environment it reads, naming its
// service: one that went through; a service the project has not, refused before anything
// stopped; its stop failing; its tar failing; what it stopped not starting again once exported.
func TestActivityOfExports(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	step := func(extra []string, want string, args ...string) []activity.Line {
		t.Helper()
		before := len(activityLines(t, host))
		out, _ := s.run(extra, args...)
		ls := activityLines(t, host)[before:]
		if got := strings.Join(opsSummary(t, ls, 0), "\n"); got != want {
			t.Errorf("%v %v:\n%s\nwant:\n%s\nsaid:\n%s", extra, args, got, want, out)
		}
		return ls
	}
	for _, l := range step(nil, "export start | export end ok", "@prod", "--export", "db") {
		if l.Env != "shop/prod" || l.Service != "db" {
			t.Errorf("%s %s: env %q, service %q", l.Kind, l.Phase, l.Env, l.Service)
		}
	}
	step(nil, "export start | export end refused exit=1", "@prod", "--export", "nope")
	step([]string{"FAIL_STOP=shop-prod"}, "export start | export end failed step=stop exit=1", "@prod", "--export", "db")
	step([]string{"FAIL_TAR=1"}, "export start | export end failed step=export exit=1", "@prod", "--export", "db")
	step([]string{"FAIL_START=shop-prod"}, "export start | left-down note | export end live-services-down exit=1", "@prod", "--export", "db")
	// Killed outright in its tar, what it stopped left down: the next export ends it cut before
	// its own start, and before it starts what it left.
	// It starts what the export before left down first.
	step([]string{"FAKE_KILL_EXPORT=1"}, "export start | started-again note", "@prod", "--export", "db")
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@prod", "--export", "db")
	var order []string
	for _, l := range activityLines(t, host)[before:] {
		order = append(order, strings.TrimSpace(l.Kind+" "+l.Phase+" "+l.Result+" "+l.At))
	}
	if want := "export end cut stopped, export start, started-again note, export end ok"; code != 0 || strings.Join(order, ", ") != want {
		t.Errorf("an export after one killed in its tar (%d): %q, want %q\n%s", code, order, want, out)
	}
}

// An import on a target is an operation of the log's, naming its service: one that went
// through, its mark written and cleared; a service the project has not and a tar that is not its
// data, refused before anything stopped; an empty stdin refused; its write failing, failed in
// it and marked; the next one clearing the mark; what it stopped not starting again once its
// data is in, live-services-down with the mark kept; --resolved accepting the data as it is; one
// killed outright in its write, cut in its data.
func TestActivityOfImports(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	data := tarOf(t, map[string]string{"db/ibdata": "rows\n"})
	step := func(extra []string, stdin []byte, want string, args ...string) []activity.Line {
		t.Helper()
		before := len(activityLines(t, host))
		_, errs, _ := s.runIO(extra, stdin, args...)
		ls := activityLines(t, host)[before:]
		if got := strings.Join(opsSummary(t, ls, 0), "\n"); got != want {
			t.Errorf("%v %v:\n%s\nwant:\n%s\nsaid:\n%s", extra, args, got, want, errs)
		}
		return ls
	}
	for _, l := range step(nil, data, "import start | marked note | cleared note | import end ok", "@prod", "--import", "db", "--yes") {
		if l.Env != "shop/prod" || l.Service != "db" {
			t.Errorf("%s %s: env %q, service %q", l.Kind, l.Phase, l.Env, l.Service)
		}
	}
	step(nil, data, "import start | import end refused exit=1", "@prod", "--import", "nope", "--yes")
	step(nil, tarOf(t, map[string]string{"storage/f": "x\n"}), "import start | import end refused exit=1", "@prod", "--import", "db", "--yes")
	step(nil, []byte{}, "import start | import end refused exit=1", "@prod", "--import", "db", "--yes")
	step([]string{"FAIL_TAR=1"}, data, "import start | marked note | import end failed step=write exit=1", "@prod", "--import", "db", "--yes")
	step(nil, data, "import start | marked note | cleared note | import end ok", "@prod", "--import", "db", "--yes")
	step([]string{"FAIL_START=shop-prod"}, data, "import start | marked note | left-down note | import end live-services-down exit=1", "@prod", "--import", "db", "--yes")
	step(nil, nil, "import-resolved start | cleared note | import-resolved end ok", "@prod", "--import", "db", "--resolved", "--yes")
	// Its session ending before the first write, its data cut short or no byte after its end
	// line: cancelled, the set back, exit 1.
	prod := filepath.Join(s.root, "shop", "prod", "current")
	for _, stdin := range [][]byte{data[:len(data)/2], append(slices.Clone(data), "END"...)} {
		before := len(activityLines(t, host))
		cmd := exec.Command(binary, "--import", "db", "--yes")
		cmd.Dir, cmd.Stdin = prod, bytes.NewReader(stdin)
		cmd.Env = append(append([]string{}, s.env...), "PWD="+prod, "COMPOSE_PROJECT_NAME=shop-prod", remote.ImportEndEnv+"=END")
		out, _ := cmd.CombinedOutput()
		if got := strings.Join(opsSummary(t, activityLines(t, host)[before:], 0), "\n"); got != "import start | import end cancelled exit=1" {
			t.Errorf("an import whose session ended before its first write (%d bytes): %s\n%s", len(stdin), got, out)
		}
	}
	// Signalled in its write: failed in it, exit 130, the mark kept.
	wait := filepath.Join(t.TempDir(), "extract")
	before := len(activityLines(t, host))
	cmd := exec.Command(binary, "--import", "db", "--yes")
	cmd.Dir, cmd.Stdin = prod, bytes.NewReader(data)
	cmd.Env = append(append([]string{}, s.env...), "PWD="+prod, "COMPOSE_PROJECT_NAME=shop-prod", "FAKE_RUN_WAIT="+wait, "FAKE_RUN_WAIT_ON=devopsy-import-")
	var said bytes.Buffer
	cmd.Stdout, cmd.Stderr = &said, &said
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, wait, "the import's extraction", startWait, func() string { return said.String() })
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	write(t, wait+".go", "", 0o644)
	if got := strings.Join(opsSummary(t, activityLines(t, host)[before:], 0), "\n"); got != "import start | marked note | import end failed step=write exit=130" {
		t.Errorf("an import signalled in its write: %s\n%s", got, said.String())
	}
	// Killed outright in its write: its script ends it cut in its write, by its own mark,
	// before what it settles.
	ls := step([]string{"FAKE_KILL_IMPORT=1"}, data, "import start | marked note | import end cut", "@prod", "--import", "db", "--yes")
	if end := syncEnd(ls, activity.KindImport, "shop/prod"); end == nil || end.At != activity.AtData {
		t.Errorf("an import killed in its write ends %+v, not cut in its data", end)
	}
}

// An import killed outright once it stopped its services, before its first write, is ended cut
// by its own script with what it stopped down: the stop lines it wrote name its own record (its
// stopper, as the process wrote it, never staged), which is what the sweep gives it.
func TestAnImportKilledPastItsStopOwnsItsStops(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	data := tarOf(t, map[string]string{"db/ibdata": "rows\n"})
	held := filepath.Join(t.TempDir(), "stopped")
	before := len(activityLines(t, host))
	cmd, out := s.start([]string{"FAKE_STOPPED_WAIT=" + held}, data, "@prod", "--import", "db", "--yes")
	waitFile(t, held, "the import's stop of its services", startWait, out.String)
	pid, err := strconv.Atoi(strings.TrimSpace(readString(held)))
	if err != nil {
		t.Fatalf("the import's pid: %v", err)
	}
	base := filepath.Join(s.root, "shop", "prod")
	rec := readString(filepath.Join(base, remote.SyncStateFile))
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	write(t, held+".go", "", 0o644)
	_ = cmd.Wait()
	if !strings.Contains(rec, " "+activity.RecordID(activity.KindImport, pid)+"\n") {
		t.Errorf("the import (pid %d) recorded its stops as %q: none names its own record", pid, rec)
	}
	end := syncEnd(activityLines(t, host)[before:], activity.KindImport, "shop/prod")
	if end == nil || end.Result != activity.ResultCut || end.At != activity.AtStopped {
		t.Errorf("an import killed once it stopped its services, before its first write, ends %+v; want cut at %q\n%s", end, activity.AtStopped, out.String())
	}
	if left := fakeDown(s, "shop-prod"); len(left) > 0 || readMark(base) != nil {
		t.Errorf("its script left %v down and the mark %+v: it wrote nothing\n%s", left, readMark(base), out.String())
	}
}

// An import ended before its first write (its session gone) whose stop of the service it brought
// up for itself then fails ends failed in its start, never cancelled: what it started may still
// run.
func TestAnImportWhoseOwnUpStaysUpIsNoCancel(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1\"\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
	s.releaseProd(nil)
	s.labels("FAKE_DB=stream")
	// Both down before it: nothing for its stop set to stop, and db its own to bring up and
	// stop again.
	write(t, s.log+".stopped.shop-prod", "app\ndb\n", 0o644)
	prod := filepath.Join(s.root, "shop", "prod", "current")
	before := len(activityLines(t, host))
	// Its session ends before the go to write: no byte after its end line.
	cmd := exec.Command(binary, "--import", "db", "--yes")
	cmd.Dir, cmd.Stdin = prod, bytes.NewReader([]byte("dump of db\nEND"))
	cmd.Env = append(append([]string{}, s.env...), "PWD="+prod, "COMPOSE_PROJECT_NAME=shop-prod", remote.ImportEndEnv+"=END", "FAIL_STOP=shop-prod")
	out, _ := cmd.CombinedOutput()
	d, _ := s.logs()
	if !strings.Contains(d, " up -d --wait --no-deps db") || !strings.Contains(d, " stop db") {
		t.Fatalf("the import neither brought db up nor stopped it again: the case is not staged\n%s\n%s", out, d)
	}
	end := syncEnd(activityLines(t, host)[before:], activity.KindImport, "shop/prod")
	if end == nil {
		t.Fatalf("no end of the import:\n%s", out)
	}
	if end.Result == activity.ResultCancelled {
		t.Errorf("an import whose stop of the service it brought up failed ends %s (%q): what it started may still run\n%s", end.Result, end.Msg, out)
	}
}

// An import interrupted (its session gone, the watcher's signal) while it waits for the service
// it brought up for itself is cancelled, exit 130, as every interruptible step before its first
// write.
func TestAnImportInterruptedInItsOwnUpIsCancelled(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1\"\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
	s.releaseProd(nil)
	s.labels("FAKE_DB=stream")
	write(t, s.log+".stopped.shop-prod", "app\ndb\n", 0o644)
	prod := filepath.Join(s.root, "shop", "prod", "current")
	held := filepath.Join(t.TempDir(), "up")
	before := len(activityLines(t, host))
	cmd := exec.Command(binary, "--import", "db", "--yes")
	cmd.Dir, cmd.Stdin = prod, bytes.NewReader([]byte("dump of db\n"))
	cmd.Env = append(append([]string{}, s.env...), "PWD="+prod, "COMPOSE_PROJECT_NAME=shop-prod", "FAKE_UP_WAIT="+held)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, held, "the import's up of db", startWait, out.String)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	// The up killed with the import's context has ended: its hold is let go for whatever is
	// left of it.
	_ = cmd.Wait()
	write(t, held+".go", "", 0o644)
	end := syncEnd(activityLines(t, host)[before:], activity.KindImport, "shop/prod")
	if end == nil {
		t.Fatalf("no end of the import:\n%s", out.String())
	}
	if end.Result != activity.ResultCancelled || cmd.ProcessState.ExitCode() != remote.InterruptedExit {
		t.Errorf("an import interrupted while it waits for the service it brought up ends %s step %q (%q), exit %d; want %s, exit %d\n%s",
			end.Result, end.Step, end.Msg, cmd.ProcessState.ExitCode(), activity.ResultCancelled, remote.InterruptedExit, out.String())
	}
}

// A running import's open line (--activity --json) carries no at, though its record learnt its
// first write there: at is a cut end's field alone.
func TestARunningImportsOpenLineHasNoAt(t *testing.T) {
	t.Parallel()
	s, _ := activitySetup(t)
	s.releaseProd(nil)
	data := tarOf(t, map[string]string{"db/ibdata": "rows\n"})
	prod := filepath.Join(s.root, "shop", "prod", "current")
	wait := filepath.Join(t.TempDir(), "extract")
	cmd := exec.Command(binary, "--import", "db", "--yes")
	cmd.Dir, cmd.Stdin = prod, bytes.NewReader(data)
	cmd.Env = append(append([]string{}, s.env...), "PWD="+prod, "COMPOSE_PROJECT_NAME=shop-prod", "FAKE_RUN_WAIT="+wait, "FAKE_RUN_WAIT_ON=devopsy-import-")
	var said lockedBuffer
	cmd.Stdout, cmd.Stderr = &said, &said
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { write(t, wait+".go", "", 0o644); _ = cmd.Wait() }()
	waitFile(t, wait, "the import's extraction", startWait, func() string { return said.String() })
	out, code := s.run(nil, "@prod", "--activity", "--json")
	var open map[string]any
	for _, l := range strings.Split(out, "\n") {
		var o struct {
			Open  map[string]any `json:"open"`
			State string         `json:"state"`
		}
		if json.Unmarshal([]byte(l), &o) == nil && o.Open != nil && o.Open["kind"] == activity.KindImport {
			if o.State != activity.OpenRunning {
				t.Fatalf("the import held in its write is %q, not running:\n%s", o.State, out)
			}
			open = o.Open
		}
	}
	if code != 0 || open == nil {
		t.Fatalf("--activity --json (%d) shows no open import:\n%s", code, out)
	}
	if at, ok := open["at"]; ok {
		t.Errorf("a running import's open line carries at %q, a cut end's field only:\n%s", at, out)
	}
}

// An --import --resolved whose first step ends what a killed import left (endLeftoverImport, the
// earlier import's to settle) has changed nothing of its own: signalled there, it ends cancelled,
// the mark kept; its first change is the first of its steps that writes.
func TestActivityOfAResolvedCutBeforeItsFirstChange(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	data := tarOf(t, map[string]string{"db/ibdata": "rows\n"})
	if _, errs, code := s.runIO([]string{"FAIL_TAR=1"}, data, "@prod", "--import", "db", "--yes"); code == 0 || readMark(filepath.Join(s.root, "shop", "prod")) == nil {
		t.Fatalf("the failed import (%d):\n%s", code, errs)
	}
	// db running again (a hand's start): the leftover's end stops it, held there.
	var stopped string
	for _, e := range s.env {
		if v, ok := strings.CutPrefix(e, "DOCKER_LOG="); ok {
			stopped = v + ".stopped.shop-prod"
		}
	}
	var keep []string
	for _, l := range strings.Fields(readString(stopped)) {
		if l != "db" {
			keep = append(keep, l)
		}
	}
	write(t, stopped, strings.Join(keep, "\n")+"\n", 0o644)
	hold := filepath.Join(t.TempDir(), "stop")
	prod := filepath.Join(s.root, "shop", "prod", "current")
	before := len(activityLines(t, host))
	cmd := exec.Command(binary, "--import", "db", "--resolved", "--yes")
	cmd.Dir = prod
	cmd.Env = append(append([]string{}, s.env...), "PWD="+prod, "COMPOSE_PROJECT_NAME=shop-prod", "FAKE_STOP_WAIT="+hold)
	var said bytes.Buffer
	cmd.Stdout, cmd.Stderr = &said, &said
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, hold, "the leftover's stop", startWait, func() string { return said.String() })
	_ = cmd.Process.Signal(syscall.SIGTERM)
	write(t, hold+".go", "", 0o644)
	_ = cmd.Wait()
	if got := strings.Join(opsSummary(t, activityLines(t, host)[before:], 0), "\n"); got != "import-resolved start | import-resolved end cancelled exit=130" {
		t.Errorf("a --resolved signalled while it ended a leftover: %s\n%s", got, said.String())
	}
	if readMark(filepath.Join(s.root, "shop", "prod")) == nil {
		t.Errorf("the mark went with a --resolved cut before its first change:\n%s", said.String())
	}
}

// A data hook's own --export and --import on a target write their operations, in the sync's op:
// db's export hook exports app on the parent, its import hook imports app on the child. Its end
// carries no place: the first write its record learnt is a cut's place alone.
func TestActivityOfAHooksOwnExportAndImport(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\n[ \"$1\" != db ] || devopsy --export app >\"$DOCKER_LOG.app\"\necho \"dump of $1\"\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" != db ] || devopsy --import app --yes <\"$DOCKER_LOG.app\"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=stream")
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	ls := activityLines(t, host)[before:]
	sync := syncEnd(ls, activity.KindSync, "shop/dev")
	exp, imp := syncEnd(ls, activity.KindExport, "shop/prod"), syncEnd(ls, activity.KindImport, "shop/dev")
	if code != 0 || sync == nil || exp == nil || imp == nil || exp.Result != activity.ResultOK || imp.Result != activity.ResultOK || exp.Op != sync.Op || imp.Op != sync.Op || exp.Service != "app" || imp.Service != "app" || imp.At != "" {
		t.Errorf("a hook's own export and import (%d): sync %+v, export %+v, import %+v\n%s", code, sync, exp, imp, out)
	}
}

// A take is an operation of the log's: one that went through, naming its release and its
// snapshot; refused by a mark and by its check (too little space), before anything stopped; its
// stopped pass failing, or killed outright, failed in it.
func TestActivityOfTakes(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	r := strings.TrimPrefix(s.current("prod"), "releases/")
	base := filepath.Join(s.root, "shop", "prod")
	take := func(extra []string, want string) {
		t.Helper()
		before := len(activityLines(t, host))
		out, _ := s.run(extra, "@prod", "--snapshot")
		id := ""
		if m := snapshotID.FindStringSubmatch(out); m != nil {
			id = m[1]
		}
		if got, want := strings.Join(opsSummary(t, activityLines(t, host), before), "\n"), strings.NewReplacer("R", r, "S", id).Replace(want); got != want {
			t.Errorf("%v:\n%s\nwant:\n%s\nsaid:\n%s", extra, got, want, out)
		}
	}
	take(nil, "snapshot start | snapshot end ok r=R s=S")
	mark := filepath.Join(base, remote.SyncIncompleteFile)
	write(t, mark, remote.IncompleteLine("2026-11-30 09:00:00", "db", remote.IncompleteImport, "it failed", ""), 0o644)
	take(nil, "snapshot start | snapshot end refused exit=1")
	if err := os.Remove(mark); err != nil {
		t.Fatal(err)
	}
	take([]string{"FAKE_DU=1099511627776"}, "snapshot start | snapshot end refused exit=1")
	take([]string{"FAIL_STOP=shop-prod"}, "snapshot start | snapshot end failed step=stopped exit=1 r=R s=S")
	// Its stopped pass killed outright (its tars written with the services stopped): what it
	// stopped started at once, the take failed in its stopped pass.
	take([]string{"FAKE_KILL_SNAPSHOT_TAR=1"}, "snapshot start | started-again note s=S | snapshot end failed step=stopped exit=137 r=R s=S")
}

// A take or a release snapshot's tars cut off is ended cut by the next holder of the snapshot
// lock, before it finishes or removes what it left, by what it left: its snapshot lines (cut
// with what it stopped down), its .tmp complete but for its tars (in its tars), its snapshot in
// place (taken), nothing (a take before any id, before it stopped anything). A release's sweep
// under the release lock leaves them, never counting a take's lines as what it stopped, and its
// settle starts them: the take's cut then has no place, never "nothing changed", and so has one
// whose .tmp is not complete, cut in its stopped pass.
func TestActivityOfTakesCutOff(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	snaps := filepath.Join(base, "snapshots")
	record := func(kind, op, snapshot string) {
		pid := goneProcess(t)
		path := filepath.Join(base, activity.RecordName(kind, pid))
		write(t, path, "", 0o600)
		if err := activity.WriteRecord(path, activity.Line{T: activity.Time(time.Now()), Op: op, Kind: kind, Phase: activity.PhaseStart, Env: "shop/prod", Pid: pid, Snapshot: snapshot}); err != nil {
			t.Fatal(err)
		}
	}
	// What the cut records' ends and their notes say among the lines from before, in order.
	cuts := func(before int) string {
		var got []string
		for _, l := range activityLines(t, host)[before:] {
			switch {
			case l.Phase == activity.PhaseEnd && strings.HasPrefix(l.Op, "1764597611."):
				got = append(got, strings.TrimSpace(l.Op[len(l.Op)-1:]+" "+l.Result+" "+l.At))
			case l.Kind == activity.KindSnapshotDropped || l.Kind == activity.KindStartedAgain:
				got = append(got, l.Kind+" "+l.Snapshot)
			}
		}
		slices.Sort(got[:min(4, len(got))])
		return strings.Join(got, ", ")
	}
	record(activity.KindSnapshot, "1764597611.000001", "20261130090001")
	write(t, filepath.Join(snaps, "20261130090001.tmp", "data", "db.tar"), "half", 0o600)
	write(t, filepath.Join(snaps, "20261130090001.tmp", remote.SnapshotManifest), "format\t1\nkind\tmanual\n", 0o600)
	write(t, filepath.Join(snaps, "20261130090001.tmp", images.ListFile), "", 0o600)
	record(activity.KindSnapshot, "1764597611.000002", "20261130090002")
	write(t, filepath.Join(base, remote.SyncStateFile), "snapshot 20261130090002 db\n", 0o644)
	// db down, as the cut take left it: a settle starts only what is down.
	write(t, s.log+".stopped.shop-prod", "db\n", 0o644)
	record(activity.KindReleaseSnapshot, "1764597611.000003", "20261130090003")
	write(t, filepath.Join(snaps, "20261130090003", remote.SnapshotManifest), "format\t1\nkind\trelease\nrelease\t"+strings.TrimPrefix(s.current("prod"), "releases/")+"\n", 0o600)
	record(activity.KindSnapshot, "1764597611.000004", "")
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@prod", "--snapshot")
	if want := "1 cut tars, 2 cut stopped, 3 cut taken, 4 cut before, snapshot-dropped 20261130090001, started-again 20261130090002"; code != 0 || cuts(before) != want {
		t.Errorf("a take after others cut off (%d): %q, want %q\n%s", code, cuts(before), want, out)
	}
	// A release cut off before its switch, beside a cut take's lines.
	record(activity.KindSnapshot, "1764597611.000006", "20261130090006")
	write(t, filepath.Join(base, remote.SyncStateFile), "snapshot 20261130090006 db\n", 0o644)
	write(t, s.log+".stopped.shop-prod", "db\n", 0o644)
	record(activity.KindRelease, "1764597611.000005", "")
	before = len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--release"); code != 0 || cuts(before) != "5 cut before, started-again 20261130090006" {
		t.Errorf("a release's sweep beside a take's lines (%d): %q\n%s", code, cuts(before), out)
	}
	before = len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--snapshot"); code != 0 || cuts(before) != "6 cut" {
		t.Errorf("a take after a settle started a cut take's stops (%d): %q\n%s", code, cuts(before), out)
	}
	// Cut in its stopped pass, its .tmp not complete, its stops started by a settle first.
	record(activity.KindSnapshot, "1764597611.000007", "20261130090007")
	write(t, filepath.Join(snaps, "20261130090007.tmp", "data", "db.tar"), "half", 0o600)
	before = len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--snapshot"); code != 0 || cuts(before) != "7 cut, snapshot-dropped 20261130090007" {
		t.Errorf("a take cut in its stopped pass, its stops started by a settle (%d): %q\n%s", code, cuts(before), out)
	}
}

// A take's session gone before its disarm is the watcher's cancelled: interrupted in its stopped
// pass; and gone as the stopped pass ends, its watcher firing before the disarm, the take exits
// 130 before its tars, its end still the watcher's, and the next take finishes what it left.
func TestActivityOfTakesCancelled(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.mirrored("prod")
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	end := func(before int) *activity.Line {
		return syncEnd(activityLines(t, host)[before:], activity.KindSnapshot, "shop/prod")
	}
	// Interrupted in its stopped pass.
	slow := filepath.Join(t.TempDir(), "slow")
	before := len(activityLines(t, host))
	cmd, said := s.start([]string{"FAKE_SLOW_STOPPED=" + slow}, nil, "@prod", "--snapshot")
	waitFile(t, slow, "the stopped pass", startWait, said.String)
	_ = cmd.Process.Signal(syscall.SIGINT)
	_ = cmd.Wait()
	for start := time.Now(); end(before) == nil && time.Since(start) < startWait; time.Sleep(50 * time.Millisecond) {
	}
	if e := end(before); e == nil || e.Result != activity.ResultCancelled {
		t.Errorf("a take interrupted in its stopped pass ends %+v, not cancelled:\n%s", e, said.String())
	}
	// Its watcher fired as the stopped pass ends (here the test is the watcher: it takes the
	// armed file and writes the cancelled end, as --watch-session does, while the stop is held).
	hold := filepath.Join(t.TempDir(), "stop")
	before = len(activityLines(t, host))
	cmd, said = s.start([]string{"FAKE_STOP_WAIT=" + hold}, nil, "@prod", "--snapshot")
	waitFile(t, hold, "the stopped pass's stop", startWait, said.String)
	armed, _ := filepath.Glob(filepath.Join(base, ".devopsy-watch.*[0-9]"))
	records, _ := filepath.Glob(filepath.Join(base, activity.RecordPrefix+activity.KindSnapshot+".*[0-9]"))
	if len(armed) != 1 || len(records) != 1 {
		write(t, hold+".go", "", 0o644)
		_ = cmd.Wait()
		t.Fatalf("armed %v, records %v:\n%s", armed, records, said.String())
	}
	if err := os.Rename(armed[0], armed[0]+".fired"); err != nil {
		t.Fatal(err)
	}
	if out, code := activityWrite(t, s.env, "end", "--record", records[0], "--result", activity.ResultCancelled); code != 0 {
		t.Fatalf("the watcher's end (%d): %s", code, out)
	}
	write(t, hold+".go", "", 0o644)
	_ = cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 1 || strings.Contains(said.String(), " taken (") {
		t.Errorf("a take whose watcher fired before its disarm (%d):\n%s", code, said.String())
	}
	e := end(before)
	if e == nil || e.Result != activity.ResultCancelled || len(notesOf(activityLines(t, host)[before:], activity.KindSnapshotFinished, "shop/prod")) > 0 {
		t.Errorf("a take whose watcher fired before its disarm ends %+v, not cancelled alone", e)
	}
	before = len(activityLines(t, host))
	// The cancelled take's leftover is dropped by the next, never finished.
	if out, code := s.run(nil, "@prod", "--snapshot"); code != 0 || e == nil || len(notesOf(activityLines(t, host)[before:], activity.KindSnapshotDropped, "shop/prod")) != 1 || len(notesOf(activityLines(t, host)[before:], activity.KindSnapshotFinished, "shop/prod")) != 0 {
		t.Errorf("the take after (%d) did not drop the cancelled one's leftover alone:\n%s", code, out)
	}
}

// A release snapshot's tars are an operation of the log's in the release's op, on the release it
// replaced; a --snapshots remove, export and import each are one: the ids removed on a removal's
// end (none on a refusal, those that went on a failure), the snapshot exported, the new id of
// one imported; an export whose reader went cancelled; a removal the server refuses refused, an import of what is no snapshot refused
// by its checks and one cut short failed in its receive.
func TestActivityOfSnapshotOperations(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.snapshotted("prod", "true", false)
	s.releaseProd(nil)
	first := strings.TrimPrefix(s.current("prod"), "releases/")
	before := len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--release"); code != 0 {
		t.Fatalf("a second release (%d):\n%s", code, out)
	}
	s.waitReleaseTars()
	var tars *activity.Line
	var release string
	for _, l := range activityLines(t, host)[before:] {
		switch {
		case l.Kind == activity.KindRelease && l.Phase == activity.PhaseStart:
			release = l.Op
		case l.Kind == activity.KindReleaseSnapshot && l.Phase == activity.PhaseEnd:
			tars = &l
		}
	}
	if tars == nil || tars.Result != activity.ResultOK || tars.Op != release || tars.Release != first || tars.Snapshot == "" {
		t.Fatalf("a release snapshot's tars ended %+v, not ok in release %s of %s", tars, release, first)
	}
	snap := tars.Snapshot
	ends := func(before int, kind string) []activity.Line {
		var got []activity.Line
		for _, l := range activityLines(t, host)[before:] {
			if l.Kind == kind && l.Phase == activity.PhaseEnd {
				got = append(got, l)
			}
		}
		return got
	}
	// An export, and one of no snapshot.
	before = len(activityLines(t, host))
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", snap)
	if e := ends(before, activity.KindSnapshotExport); code != 0 || len(e) != 1 || e[0].Result != activity.ResultOK || e[0].Snapshot != snap {
		t.Errorf("an export (%d) ended %+v:\n%s", code, e, errs)
	}
	// An export whose reader is gone before it wrote: cancelled. On Linux alone: macOS's tar
	// ignores SIGPIPE, where a server's GNU tar dies of it.
	// Larger than the pipes on the way, so its tar still writes once they broke.
	if runtime.GOOS == "linux" {
		big := filepath.Join(s.root, "shop", "prod", "snapshots", snap, "big")
		write(t, big, strings.Repeat("x", 8<<20), 0o600)
		defer os.Remove(big)
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
		cmd := exec.Command(binary, "@prod", "--snapshots", "export", snap)
		cmd.Dir, cmd.Env, cmd.Stdout = s.project, s.env, w
		var said bytes.Buffer
		cmd.Stderr = &said
		before = len(activityLines(t, host))
		_ = cmd.Run()
		w.Close()
		if e := ends(before, activity.KindSnapshotExport); cmd.ProcessState.ExitCode() == 0 || len(e) != 1 || e[0].Result != activity.ResultCancelled || e[0].Step != "" {
			t.Errorf("an export whose reader went (%d) ended %+v:\n%s", cmd.ProcessState.ExitCode(), e, said.String())
		}
	}
	// An import; one of what is no snapshot, refused; one cut short inside a member or at a
	// member's boundary (no end-of-archive blocks), as a session gone before its end leaves it,
	// cancelled with nothing stored, as an import of data cut so is; one of what is no tar,
	// failed in its receive.
	before = len(activityLines(t, host))
	_, errs, code = s.runIO(nil, exported, "@prod", "--snapshots", "import")
	imported := ends(before, activity.KindSnapshotImport)
	if code != 0 || len(imported) != 1 || imported[0].Result != activity.ResultOK || imported[0].Snapshot == "" || imported[0].Snapshot == snap || !fileExists(filepath.Join(s.root, "shop", "prod", "snapshots", imported[0].Snapshot)) {
		t.Fatalf("an import (%d) ended %+v:\n%s", code, imported, errs)
	}
	// A tar archive/tar wrote ends on its two end blocks, where a tar tool pads its last record
	// further (macOS's): without them, it is cut at a member's boundary.
	whole := tarOf(t, map[string]string{"one/x": "x\n"})
	atBoundary := whole[:len(whole)-1024]
	for _, c := range []struct {
		stdin  []byte
		result string
		step   string
	}{
		{tarOf(t, map[string]string{"one/x": "x\n", "two/y": "y\n"}), activity.ResultRefused, ""},
		{exported[:len(exported)/2], activity.ResultCancelled, ""},
		{atBoundary, activity.ResultCancelled, ""},
		{bytes.Repeat([]byte("x"), 1024), activity.ResultFailed, "receive"},
	} {
		before = len(activityLines(t, host))
		_, errs, code := s.runIO(nil, c.stdin, "@prod", "--snapshots", "import")
		e := ends(before, activity.KindSnapshotImport)
		if code == 0 || len(e) != 1 || e[0].Result != c.result || e[0].Step != c.step || e[0].Snapshot != "" {
			t.Errorf("an import that ends %s %s (%d) ended %+v:\n%s", c.result, c.step, code, e, errs)
		}
		if left, _ := filepath.Glob(filepath.Join(s.root, "shop", "prod", "snapshots", ".import.*")); len(left) != 0 {
			t.Errorf("an import that ends %s %s left %v", c.result, c.step, left)
		}
	}
	// Removals: one of the snapshot a restore that did not complete marks, refused; it and
	// another, the other gone, failed; it once the mark is gone, ok.
	mark := filepath.Join(s.root, "shop", "prod", remote.SyncIncompleteFile)
	write(t, mark, remote.IncompleteLine("2026-11-30 09:00:00", snap, remote.IncompleteRestore, "it failed", ""), 0o644)
	for i, c := range []struct {
		ids     []string
		result  string
		changed []string
	}{
		{[]string{snap}, activity.ResultRefused, nil},
		{[]string{imported[0].Snapshot, snap}, activity.ResultFailed, []string{imported[0].Snapshot}},
		{[]string{snap}, activity.ResultOK, []string{snap}},
	} {
		if i == 2 {
			if err := os.Remove(mark); err != nil {
				t.Fatal(err)
			}
		}
		before = len(activityLines(t, host))
		out, _ := s.run(nil, append([]string{"@prod", "--snapshots", "remove", "--yes"}, c.ids...)...)
		e := ends(before, activity.KindSnapshotRemove)
		if len(e) != 1 || e[0].Result != c.result || !slices.Equal(e[0].Changed, c.changed) {
			t.Errorf("a removal of %v ended %+v, want %s %v:\n%s", c.ids, e, c.result, c.changed, out)
		}
	}
}

// A take with neither a mirror nor reflinks (the plain take) leaves its complete .tmp from its
// stopped pass, which its tar step renames: its watcher firing past the stopped pass's point of no
// return, before the script's disarm, ends it cancelled with no snapshot in place, the .tmp left
// for the next take to finish. Here the test is the watcher, as TestActivityOfTakesCancelled's: it
// takes the armed file and writes the cancelled end while the stopped pass's stop is held, and
// sends no signal, which the step ignores past its point of no return.
func TestActivityOfAPlainTakeCancelledPastItsStoppedPass(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	hold := filepath.Join(t.TempDir(), "stop")
	before := len(activityLines(t, host))
	cmd, said := s.start([]string{"FAKE_STOP_WAIT=" + hold}, nil, "@prod", "--snapshot")
	waitFile(t, hold, "the stopped pass's stop", startWait, said.String)
	armed, _ := filepath.Glob(filepath.Join(base, ".devopsy-watch.*[0-9]"))
	records, _ := filepath.Glob(filepath.Join(base, activity.RecordPrefix+activity.KindSnapshot+".*[0-9]"))
	if len(armed) != 1 || len(records) != 1 {
		write(t, hold+".go", "", 0o644)
		_ = cmd.Wait()
		t.Fatalf("armed %v, records %v:\n%s", armed, records, said.String())
	}
	if err := os.Rename(armed[0], armed[0]+".fired"); err != nil {
		t.Fatal(err)
	}
	if out, code := activityWrite(t, s.env, "end", "--record", records[0], "--result", activity.ResultCancelled); code != 0 {
		t.Fatalf("the watcher's end (%d): %s", code, out)
	}
	write(t, hold+".go", "", 0o644)
	_ = cmd.Wait()
	e := syncEnd(activityLines(t, host)[before:], activity.KindSnapshot, "shop/prod")
	var inPlace []string
	ents, _ := os.ReadDir(filepath.Join(base, "snapshots"))
	for _, d := range ents {
		if d.IsDir() && remote.ReleaseIDFormat.MatchString(d.Name()) {
			inPlace = append(inPlace, d.Name())
		}
	}
	if e != nil && e.Result == activity.ResultCancelled && len(inPlace) > 0 {
		t.Errorf("a plain take whose watcher fired before its disarm ends cancelled (exit %d) with snapshot %v in place:\n%s",
			cmd.ProcessState.ExitCode(), inPlace, said.String())
	}
}

// A snapshot removal (--snapshot-step remove) catches signals: signalled while it waits for the
// image lock, nothing removed, it ends its operation itself, cancelled.
func TestActivityOfASignalledRemoval(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	base := filepath.Join(s.root, "shop", "prod")
	lock, err := os.OpenFile(filepath.Join(s.root, remote.ImagesLock), os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	before := len(activityLines(t, host))
	cmd, said := s.start(nil, nil, "@prod", "--snapshots", "remove", "--yes", m[1])
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	// The removal's own pid is its record's (startOp), once it waits for the image lock.
	pid := 0
	for start := time.Now(); pid == 0; time.Sleep(50 * time.Millisecond) {
		if strings.Contains(said.String(), "waiting for the server's images") {
			records, _ := filepath.Glob(filepath.Join(base, activity.RecordPrefix+activity.KindSnapshotRemove+".*[0-9]"))
			if len(records) == 1 {
				pid, _ = strconv.Atoi(records[0][strings.LastIndex(records[0], ".")+1:])
			}
		}
		if time.Since(start) > startWait {
			_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
			<-done
			t.Fatalf("the removal never waited for the image lock:\n%s", said.String())
		}
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(startWait):
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		<-done
		t.Fatalf("the removal went on after its SIGTERM:\n%s", said.String())
	}
	_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	e := syncEnd(activityLines(t, host)[before:], activity.KindSnapshotRemove, "shop/prod")
	if e == nil || e.Result != activity.ResultCancelled {
		t.Errorf("a removal signalled while it waited for the image lock, nothing removed, ends %+v, not cancelled:\n%s", e, said.String())
	}
}

// A removal's prune, past the ids asked, is skipped by a signal: one taken during the last id's
// removal (which went, cutting nothing) skips it whole, and one while it waits for the image lock
// ends its wait and skips the rest (the next take, removal or --gc prunes it), so it never holds
// the snapshot lock for its whole wait once its session is gone; the removal ends by what went.
func TestARemovalsPruneEndsOnItsSignal(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		when string
		hold string // the fake's hold the removal of the id is held in, the image lock taken
	}{
		{"in the prune's wait", "FAKE_VERSION_WAIT"},
		{"during the last id's removal", "FAKE_INSPECT_WAIT"},
	} {
		t.Run(c.when, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			s.releaseProd(nil)
			out, code := s.run(nil, "@prod", "--snapshot")
			m := snapshotID.FindStringSubmatch(out)
			if code != 0 || m == nil {
				t.Fatalf("take (%d):\n%s", code, out)
			}
			base := filepath.Join(s.root, "shop", "prod")
			// A release snapshot whose release is gone: the prune's.
			gone := filepath.Join(base, "snapshots", "20261020000001")
			write(t, filepath.Join(gone, remote.SnapshotManifest), "format\t1\nkind\trelease\nrelease\t20261001000000\n", 0o600)
			// The asked id's removal is held with the image lock taken, while the test puts a lock
			// it holds in the lock's place: the prune, opening it again, would wait.
			hold := filepath.Join(t.TempDir(), "hold")
			before := len(activityLines(t, host))
			cmd, said := s.start([]string{c.hold + "=" + hold}, nil, "@prod", "--snapshots", "remove", "--yes", m[1])
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			defer func() { write(t, hold+".go", "", 0o644); <-done }()
			for start := time.Now(); !fileExists(hold); time.Sleep(20 * time.Millisecond) {
				if time.Since(start) > startWait {
					t.Fatalf("the removal never took the image lock:\n%s", said.String())
				}
			}
			records, _ := filepath.Glob(filepath.Join(base, activity.RecordPrefix+activity.KindSnapshotRemove+".*[0-9]"))
			if len(records) != 1 {
				t.Fatalf("the removal's records: %v", records)
			}
			pid, _ := strconv.Atoi(records[0][strings.LastIndex(records[0], ".")+1:])
			lockPath := filepath.Join(s.root, remote.ImagesLock)
			lock, err := os.OpenFile(lockPath+".held", os.O_WRONLY|os.O_CREATE, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(lockPath+".held", lockPath); err != nil {
				t.Fatal(err)
			}
			if c.hold == "FAKE_INSPECT_WAIT" {
				// Signalled while the last id goes, its removal past what an interrupt fails.
				if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
				write(t, hold+".go", "", 0o644)
			} else {
				write(t, hold+".go", "", 0o644)
				for start := time.Now(); !strings.Contains(said.String(), "waiting for the server's images"); time.Sleep(50 * time.Millisecond) {
					if time.Since(start) > startWait {
						t.Fatalf("the prune never waited for the image lock:\n%s", said.String())
					}
				}
				if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-done:
			case <-time.After(startWait):
				_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
				t.Fatalf("the prune went on after its SIGTERM:\n%s", said.String())
			}
			e := syncEnd(activityLines(t, host)[before:], activity.KindSnapshotRemove, "shop/prod")
			if e == nil || e.Result != activity.ResultOK || fileExists(filepath.Join(base, "snapshots", m[1])) || !fileExists(gone) {
				t.Errorf("a removal signalled %s ends %+v, snapshot %s there %v, the gone release's there %v; want ok, it gone, the other left:\n%s", c.when, e, m[1], fileExists(filepath.Join(base, "snapshots", m[1])), fileExists(gone), said.String())
			}
		})
	}
}

// A snapshot removal whose session is gone (its stdout and stderr with no reader, the SIGPIPE a
// Ctrl-C at the operator brings) ends its operation itself: its record is never left for a sweep.
func TestActivityOfARemovalWhoseSessionIsGone(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("a take (%d):\n%s", code, out)
	}
	prod := filepath.Join(s.root, "shop", "prod", "current")
	// The session's stderr and stdout, their reader gone.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	cmd := exec.Command(binary, remote.SnapshotStepFlag, "remove", m[1])
	cmd.Dir = prod
	cmd.Env = append(append([]string{}, s.env...), "PWD="+prod, "COMPOSE_PROJECT_NAME=shop-prod")
	cmd.Stdout, cmd.Stderr = w, w
	before := len(activityLines(t, host))
	_ = cmd.Run()
	w.Close()
	var starts, ends []activity.Line
	for _, l := range activityLines(t, host)[before:] {
		switch {
		case l.Kind != activity.KindSnapshotRemove:
		case l.Phase == activity.PhaseStart:
			starts = append(starts, l)
		case l.Phase == activity.PhaseEnd:
			ends = append(ends, l)
		}
	}
	if len(starts) != 1 {
		t.Fatalf("the removal (%s) wrote %d starts", cmd.ProcessState, len(starts))
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(prod), activity.RecordPrefix+activity.KindSnapshotRemove+".*"))
	if len(ends) != 1 {
		t.Errorf("a removal whose session is gone (%s) wrote %d ends, its record left for a sweep: %v", cmd.ProcessState, len(ends), left)
	}
}

// A removal that ends refused (the snapshot a restore's mark names) removed nothing: it prunes the
// release snapshots whose release is gone only once an id it was asked went.
func TestActivityOfARefusedRemovalRemovesNothing(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.snapshotted("prod", "true", false)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	first := strings.TrimPrefix(s.current("prod"), "releases/")
	before := len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--release"); code != 0 {
		t.Fatalf("a second release (%d):\n%s", code, out)
	}
	s.waitReleaseTars()
	// The release snapshot of the first release, taken by the second.
	var held string
	for _, l := range activityLines(t, host)[before:] {
		if l.Kind == activity.KindReleaseSnapshot && l.Phase == activity.PhaseEnd && l.Release == first {
			held = l.Snapshot
		}
	}
	if held == "" || !fileExists(filepath.Join(base, "snapshots", held, remote.SnapshotManifest)) {
		t.Fatalf("no release snapshot of %s in place: %q", first, held)
	}
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil || !fileExists(filepath.Join(base, "snapshots", held, remote.SnapshotManifest)) {
		t.Fatalf("a take (%d), the release snapshot kept:\n%s", code, out)
	}
	// The first release goes (as --releases remove takes it), and a restore of the take did not
	// complete: its snapshot stays until one does.
	if err := os.RemoveAll(filepath.Join(base, "releases", first)); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", m[1], remote.IncompleteRestore, "it failed", ""), 0o644)
	before = len(activityLines(t, host))
	out, _ = s.run(nil, "@prod", "--snapshots", "remove", "--yes", m[1])
	var end *activity.Line
	var pruned []string
	for _, l := range activityLines(t, host)[before:] {
		switch {
		case l.Kind == activity.KindSnapshotRemove && l.Phase == activity.PhaseEnd:
			end = &l
		case l.Kind == activity.KindSnapshotPruned:
			pruned = append(pruned, l.Snapshot)
		}
	}
	if end == nil || end.Result != activity.ResultRefused {
		t.Fatalf("a removal of the snapshot a restore's mark names ended %+v, not refused:\n%s", end, out)
	}
	if !fileExists(filepath.Join(base, "snapshots", held)) || len(pruned) > 0 {
		t.Errorf("a removal ended refused (%q) removed snapshot %s, pruned %v:\n%s", end.Msg, held, pruned, out)
	}
}

// An export killed outright with what it stopped down, under another operation's mark (an import
// of app that did not complete, which an export warns of and goes on under), is swept stopped:
// its stop lines are read whatever the mark (CutLines), and the mark keeps them down.
func TestActivityOfAnExportCutUnderAMark(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "app", remote.IncompleteImport, "it failed", "1764597611.000009"), 0o644)
	if _, errs, code := s.runIO([]string{"FAKE_KILL_EXPORT=1"}, nil, "@prod", "--export", "db"); code == 0 {
		t.Fatalf("an export killed in its tar exits 0:\n%s", errs)
	}
	if rec := readString(filepath.Join(base, remote.SyncStateFile)); !strings.Contains(rec, "stop db") {
		t.Fatalf("the killed export left no stop of db in the record (%q): the case is not staged", rec)
	}
	before := len(activityLines(t, host))
	_, out, code := s.runIO(nil, nil, "@prod", "--export", "db")
	var cut *activity.Line
	for _, l := range activityLines(t, host)[before:] {
		if l.Kind == activity.KindExport && l.Phase == activity.PhaseEnd && l.Result == activity.ResultCut {
			cut = &l
		}
	}
	if cut == nil || cut.At == activity.AtBefore {
		t.Errorf("an export killed with db stopped under an import's mark is swept as %+v: nothing left stopped (%d)\n%s", cut, code, out)
	}
}

// A cut import is in its write, an import completing it, only by an import's mark of its service
// and its op (ownMark): a data hook's own import shares its sync's op, and killed inside that sync
// (the holder's mark over the import's), or with the holder and the sync's files left before its
// first write, it is never swept in its write nor, under the sync's mark, before anything.
func TestActivitySweepTellsAnImportsMarkFromItsSyncs(t *testing.T) {
	t.Parallel()
	// A sync whose import hook of db imports app on the child, that import killed outright in
	// its write (the hook sets the fake's kill, which no session carries to it): the holder
	// marks the child, its own mark over the import's, and the import's record stays for the
	// next sweep, an export's here.
	s, host := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\n[ \"$1\" != db ] || devopsy --export app >\"$DOCKER_LOG.app\"\necho \"dump of $1\"\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" != db ] || FAKE_KILL_IMPORT=1 devopsy --import app --yes <\"$DOCKER_LOG.app\"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=stream")
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	dev := filepath.Join(s.root, "shop", "dev")
	records, _ := filepath.Glob(filepath.Join(dev, activity.RecordPrefix+activity.KindImport+".*[0-9]"))
	if m := readMark(dev); code == 0 || m == nil || m.IsImport() || len(records) != 1 {
		t.Fatalf("a sync whose hook's import was killed (%d) left the mark %+v and the records %v: the case is not staged\n%s", code, m, records, out)
	}
	before := len(activityLines(t, host))
	_, said, _ := s.runIO(nil, nil, "@dev", "--export", "app")
	var cut *activity.Line
	for _, l := range activityLines(t, host)[before:] {
		if l.Kind == activity.KindImport && l.Phase == activity.PhaseEnd && l.Result == activity.ResultCut {
			cut = &l
		}
	}
	if cut == nil {
		t.Fatalf("the next export swept no cut import:\n%s", said)
	}
	if cut.At == activity.AtData || cut.At == activity.AtBefore {
		t.Errorf("a hook's import killed in its write inside its sync, the holder's mark over its own: cut at %q, %q", cut.At, cut.Msg)
	}

	// The holder killed with it before the import's first write, the sync's files settled by
	// no one yet: the state alone, as the sweep's own tests stage it.
	env, log := activityHost(t)
	const op = "1764597611.3fa2c1"
	dead := goneProcess(t)
	base := t.TempDir()
	write(t, filepath.Join(base, remote.SyncStartedFile), "vm1:prod "+op+"\n", 0o600)
	if err := os.Symlink(filepath.Join("releases", "r1", remote.CodeDir), filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(base, activity.RecordName(activity.KindImport, dead)), `{"t":"2026-12-01T14:02:11.412Z","op":"`+op+`","kind":"import","phase":"start","env":"shop/dev","service":"app","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
	before = len(activityLines(t, log))
	if out, code := sweepOf(t, env, base); code != 0 || out != "" {
		t.Fatalf("(%d): %q", code, out)
	}
	ls := activityLines(t, log)
	if len(ls) != before+1 || ls[len(ls)-1].Result != activity.ResultCut {
		t.Fatalf("a hook's import killed with its sync's holder, before its first write: %d lines more, want its cut", len(ls)-before)
	}
	if l := ls[len(ls)-1]; l.At == activity.AtData {
		t.Errorf("a hook's import killed with its sync's holder, before its first write, the sync's files left: cut at %q, %q", l.At, l.Msg)
	}
}

// A sync of a marked child completes it, its data hook's own import (in the sync's op) going on
// under the sync's mark with no mark of its own, which the sync then clears.
func TestAHooksImportGoesOnUnderItsSyncsMark(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\n[ \"$1\" != db ] || devopsy --export app >\"$DOCKER_LOG.app\"\necho \"dump of $1\"\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" != db ] || devopsy --import app --yes <\"$DOCKER_LOG.app\"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=stream")
	dev := filepath.Join(s.root, "shop", "dev")
	write(t, filepath.Join(dev, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "devopsy@one:prod", remote.IncompleteCopy, "the copy from devopsy@one:prod was cut: the data is partly the parent's, partly what it was", ""), 0o644)
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	imp := syncEnd(activityLines(t, host)[before:], activity.KindImport, "shop/dev")
	if imp == nil {
		t.Fatalf("a sync of a marked child whose import hook imports app itself (%d) wrote no end of that import:\n%s", code, out)
	}
	if code != 0 || imp.Result != activity.ResultOK || readMark(dev) != nil {
		t.Errorf("a sync of a marked child whose import hook imports app itself (%d): the hook's import ended %s (%q), the mark still there %v\n%s", code, imp.Result, imp.Msg, readMark(dev) != nil, out)
	}
}

// A data hook's own import of a custom service inside its sync puts down again what it brought
// up for itself even where the record keeps it down (an earlier sync's stop, under its mark):
// inside its sync nothing restores the record after it, so the service stays down for the sync's
// finish to decide.
func TestAHooksImportPutsDownWhatTheRecordKeepsDown(t *testing.T) {
	t.Parallel()
	s, _ := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1\"\n", 0o755)
	// app's import hook imports db itself (its stream carries db's dump too), which completes,
	// then fails loading app: the sync's copy does not complete.
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" = app ] || exit 0\nprintf 'rows\\n' | devopsy --import db --yes || exit 9\necho \"own import done\" >>\"$DOCKER_LOG\"\nexit 1\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// The parent streams app alone; the child imports db as a stream too, its hook's own.
	write(t, s.log+".shop-prod", "FAKE_APP=stream\nFAKE_DB=keep\n", 0o644)
	write(t, s.log+".shop-dev", "FAKE_APP=stream\nFAKE_DB=stream\n", 0o644)
	dev := filepath.Join(s.root, "shop", "dev")
	// An earlier sync's mark, and db, which it left stopped, kept down by it.
	write(t, filepath.Join(dev, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "devopsy@one:prod", remote.IncompleteCopy, "the copy from devopsy@one:prod was cut: the data is partly the parent's, partly what it was", ""), 0o644)
	write(t, filepath.Join(dev, remote.SyncStateFile), "stop db sync.1\n", 0o644)
	write(t, s.log+".stopped.shop-dev", "db\n", 0o644)
	s.logs()
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	d, _ := s.logs()
	m := readMark(dev)
	if code == 0 || m == nil || !strings.Contains(d, "own import done\n") {
		t.Fatalf("a sync whose app hook imports db itself, then fails (%d), left the mark %+v: the case is not staged\n%s\n%s", code, m, out, d)
	}
	rec, _ := readSyncRecord(filepath.Join(dev, "current"))
	if stopped := strings.Fields(readString(s.log + ".stopped.shop-dev")); !slices.Contains(stopped, "db") {
		t.Errorf("a partial sync whose hook's own import of db completed: db, which the record keeps down under the mark (%s, record %v), runs (stopped: %v)\n%s", m.Code, rec.stops, stopped, out)
	}
}

// A data hook's own import inside its sync puts down again a service its own sync stopped (a
// dependent of what the sync copies) that it brought up for itself: the sync ends partial with it
// down, as its record says.
func TestAHooksImportPutsDownWhatItsSyncStopped(t *testing.T) {
	t.Parallel()
	s, _ := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1\"\n", 0o755)
	// app's import hook imports worker itself, which completes, then fails loading app: the
	// sync's copy does not complete.
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" = app ] || exit 0\nprintf 'rows\\n' | devopsy --import worker --yes || exit 9\necho \"own import done\" >>\"$DOCKER_LOG\"\nexit 1\n", 0o755)
	// worker is a service of both releases, which fetch its image.
	s.labels("FAKE_WORKER=none")
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// db stops for a copy of its own data, and worker, which depends on it, with it.
	s.labels("FAKE_APP=stream\nFAKE_DB=mnt+own\nFAKE_WORKER=stream")
	dev := filepath.Join(s.root, "shop", "dev")
	s.logs()
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	d, _ := s.logs()
	m := readMark(dev)
	rec, _ := readSyncRecord(filepath.Join(dev, "current"))
	if code == 0 || m == nil || m.IsImport() || !strings.Contains(d, "own import done\n") || !slices.Contains(rec.stops, "worker") {
		t.Fatalf("a sync that stops worker with db, whose app hook imports worker itself, then fails (%d), left the mark %+v and the record's stops %v: the case is not staged\n%s\n%s", code, m, rec.stops, out, d)
	}
	if stopped := strings.Fields(readString(s.log + ".stopped.shop-dev")); !slices.Contains(stopped, "worker") {
		t.Errorf("a partial sync whose hook's own import of worker completed: worker, which the sync stopped and its record keeps down under the mark (%s, record %v), runs (stopped: %v)\n%s", m.Code, rec.stops, stopped, out)
	}
}

// A cut that stopped nothing on a partly synced child owns none of the sync's stops, even those
// its partial recorded with no own line (endWriters' stops of what ran on the imported data):
// they name the sync's holder's record, and an export killed before it stopped anything is swept
// before.
func TestACutOwnsNoStopASyncsPartialLeft(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1\"\n", 0o755)
	// db's import fails: the copy does not complete, and the partial ends what ran on db.
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\nexit 1\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=stream")
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	dev := filepath.Join(s.root, "shop", "dev")
	rec, _ := readSyncRecord(filepath.Join(dev, "current"))
	if m := readMark(dev); code == 0 || m == nil || len(rec.stops) == 0 || len(rec.own) > 0 {
		t.Fatalf("a sync whose db import failed (%d) left the mark %+v and the record's stops %v, own %v: the case is not staged\n%s", code, m, rec.stops, rec.own, out)
	}
	// Its stop lines name the holder's record, the process that wrote them.
	for name, by := range rec.stopBy {
		if !strings.HasPrefix(by, activity.KindSync+".") {
			t.Errorf("the partial's stop of %s names %q, not its sync's holder", name, by)
		}
	}
	// An export of db killed outright in its checks, before it stopped anything: its record alone.
	dead := goneProcess(t)
	write(t, filepath.Join(dev, activity.RecordName(activity.KindExport, dead)), `{"t":"2026-12-01T14:02:11.412Z","op":"1764597611.000009","kind":"export","phase":"start","env":"shop/dev","service":"db","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
	before := len(activityLines(t, host))
	_, said, _ := s.runIO(nil, nil, "@dev", "--export", "app")
	var cut *activity.Line
	for _, l := range activityLines(t, host)[before:] {
		if l.Kind == activity.KindExport && l.Phase == activity.PhaseEnd && l.Result == activity.ResultCut && l.Pid == dead {
			cut = &l
		}
	}
	if cut == nil {
		t.Fatalf("the next export swept no cut export:\n%s", said)
	}
	if cut.At != activity.AtBefore {
		t.Errorf("an export killed before it stopped anything, on a child whose sync's partial stopped %v: cut at %q (mark %q), %q; want %q", rec.stops, cut.At, cut.Mark, cut.Msg, activity.AtBefore)
	}
}

// A data hook's own import killed in its write inside its sync is never swept before its first
// write, though it writes no mark there and its sync completes after it: its record learnt the
// write (At).
func TestAHooksImportCutInItsWriteIsNeverBefore(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\n[ \"$1\" != db ] || devopsy --export app >\"$DOCKER_LOG.app\"\necho \"dump of $1\"\n", 0o755)
	// db's import hook imports app itself, that import killed outright in its extraction (the
	// fake's kill, set for it alone), and goes on.
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" != db ] || FAKE_KILL_IMPORT=1 devopsy --import app --yes <\"$DOCKER_LOG.app\" || echo \"own import killed\" >>\"$DOCKER_LOG\"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=stream")
	s.logs()
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	d, _ := s.logs()
	dev := filepath.Join(s.root, "shop", "dev")
	records, _ := filepath.Glob(filepath.Join(dev, activity.RecordPrefix+activity.KindImport+".*[0-9]"))
	if code != 0 || readMark(dev) != nil || len(records) != 1 || !strings.Contains(d, "own import killed\n") {
		t.Fatalf("a sync whose hook goes on past its own killed import (%d) left the mark %+v and the records %v: the case is not staged\n%s\n%s", code, readMark(dev), records, out, d)
	}
	before := len(activityLines(t, host))
	_, said, _ := s.runIO(nil, nil, "@dev", "--export", "app")
	var cut *activity.Line
	for _, l := range activityLines(t, host)[before:] {
		if l.Kind == activity.KindImport && l.Phase == activity.PhaseEnd && l.Result == activity.ResultCut {
			cut = &l
		}
	}
	if cut == nil {
		t.Fatalf("the next export swept no cut import:\n%s", said)
	}
	if cut.At == activity.AtBefore {
		t.Errorf("a hook's import killed in its extraction inside its sync: cut at %q, %q: it wrote", cut.At, cut.Msg)
	}
}

// A data hook's own import inside its sync, under an earlier sync's mark, starts nothing the mark
// keeps down: it starts only what it stopped itself, and leaves the record's stops to its sync's
// finish, whatever that sync then does (here it fails).
func TestAHooksImportUnderItsSyncsMarkStartsNothingItKeepsDown(t *testing.T) {
	t.Parallel()
	s, _ := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\n[ \"$1\" != db ] || devopsy --export app >\"$DOCKER_LOG.app\"\necho \"dump of $1\"\n", 0o755)
	// db's import hook imports app itself, then fails: the sync's copy does not complete.
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" != db ] || { devopsy --import app --yes <\"$DOCKER_LOG.app\"; exit 1; }\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=stream")
	dev := filepath.Join(s.root, "shop", "dev")
	// An earlier sync's mark, and what it left stopped, which the mark keeps down.
	write(t, filepath.Join(dev, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "devopsy@one:prod", remote.IncompleteCopy, "the copy from devopsy@one:prod was cut: the data is partly the parent's, partly what it was", ""), 0o644)
	write(t, filepath.Join(dev, remote.SyncStateFile), "stop app sync.1\n", 0o644)
	write(t, s.log+".stopped.shop-dev", "app\n", 0o644)
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	if code == 0 || readMark(dev) == nil || !strings.Contains(out, "imported app") {
		t.Fatalf("a sync whose hook fails after its own import of app (%d) left no mark: the case is not staged\n%s", code, out)
	}
	for _, l := range strings.Split(readString(s.log), "\n") {
		if strings.HasPrefix(l, "shop-dev compose ") && strings.HasSuffix(l, " start app") {
			t.Errorf("app, kept down by the mark, was started inside the sync by its hook's own import (%q), the sync then failing:\n%s", l, out)
		}
	}
}

// A data hook's own import inside its sync starts nothing its sync stopped, under an earlier
// sync's mark or none: where the sync then ends partial, what it stopped stays down and in the
// record, since a partial copy keeps everything off the data.
func TestAHooksImportStartsNothingItsSyncStopped(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		marked bool
	}{{"under an earlier sync's mark", true}, {"with no mark", false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, _ := activitySetup(t)
			caps := filepath.Join(s.dot, "capabilities", "data")
			write(t, filepath.Join(caps, "export"), "#!/bin/sh\n[ \"$1\" != app ] || devopsy --export db >\"$DOCKER_LOG.db\"\necho \"dump of $1\"\n", 0o755)
			// app's import hook imports db itself, which completes, then fails loading app.
			write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" = app ] || exit 0\ndevopsy --import db --yes <\"$DOCKER_LOG.db\" || exit 9\necho \"own import done\" >>\"$DOCKER_LOG\"\nexit 1\n", 0o755)
			s.releaseProd(nil)
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				t.Fatalf("dev (%d):\n%s", code, out)
			}
			s.labels("FAKE_APP=stream\nFAKE_DB=mnt")
			// The child's side stops both for a copy into it.
			write(t, s.log+".shop-dev", "FAKE_APP=stream+import\nFAKE_DB=mnt+import\n", 0o644)
			dev := filepath.Join(s.root, "shop", "dev")
			if c.marked {
				write(t, filepath.Join(dev, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "devopsy@one:prod", remote.IncompleteCopy, "the copy from devopsy@one:prod was cut: the data is partly the parent's, partly what it was", ""), 0o644)
			}
			s.logs()
			out, code := s.run(nil, "@dev", "--sync", "--yes")
			d, _ := s.logs()
			m := readMark(dev)
			if code == 0 || m == nil || m.IsImport() || !strings.Contains(d, "own import done\n") || !strings.Contains(d, " stop db app\n") {
				t.Fatalf("a sync whose app import hook imports db itself, then fails (%d), left the mark %+v: the case is not staged\n%s\n%s", code, m, out, d)
			}
			// What the sync stopped is still stopped: the fake docker's own state, and the record.
			stopped := strings.Fields(readString(s.log + ".stopped.shop-dev"))
			rec, _ := readSyncRecord(filepath.Join(dev, "current"))
			if len(stopped) != 2 || len(rec.stops) != 2 {
				t.Errorf("a partial sync whose hook's own import of db completed: of db and app, which the sync stopped, %v are still stopped and the record names %v: db runs on a partial copy under the mark (%s)\n%s", stopped, rec.stops, m.Code, out)
			}
			for _, l := range strings.Split(d, "\n") {
				if strings.HasPrefix(l, "shop-dev compose ") && strings.Contains(l, " start ") {
					t.Errorf("the hook's own import started what its sync stopped: %s", l[strings.Index(l, " start "):])
				}
			}
		})
	}
}

// A data hook's own import inside its sync is part of it by its sync's claim, whatever mark is
// there: under an import's mark of another service, which the sync completes, it goes on, and the
// sync clears the mark.
func TestAHooksImportGoesOnUnderTheMarkItsSyncCompletes(t *testing.T) {
	t.Parallel()
	s, _ := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\n[ \"$1\" != app ] || devopsy --export db >\"$DOCKER_LOG.db\"\necho \"dump of $1\"\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" != app ] || devopsy --import db --yes <\"$DOCKER_LOG.db\"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.labels("FAKE_APP=stream\nFAKE_DB=mnt")
	dev := filepath.Join(s.root, "shop", "dev")
	// An import of app into dev was cut: its mark, which a sync that copies app completes.
	write(t, filepath.Join(dev, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "app", remote.IncompleteImport, "it failed or was cut after its first write: its data may be partial", "1764400000.000001"), 0o644)
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	if m := readMark(dev); code != 0 || m != nil {
		t.Errorf("a sync over an import's mark of app, whose app hook imports db itself (%d), left the mark %+v; want it complete, the mark gone:\n%s", code, m, out)
	}
}

// crashOnStart makes db of shop's environment env exit right after it starts, once the file the
// returned path names exists, as a data service whose image crashes on start does: compose
// start succeeds, as Docker's does, and db is exited when looked at; an up that waits naming db
// fails, as compose's --wait does. Through the fake docker's file for that project, which it
// sources on every call.
func crashOnStart(s *syncSetup, env string) string {
	s.t.Helper()
	on := filepath.Join(s.t.TempDir(), "crash")
	write(s.t, s.log+".shop-"+env, `if [ -e '`+on+`' ]; then
  cr_stopped="$DOCKER_LOG.stopped.${COMPOSE_PROJECT_NAME:-}"
  case "$*" in
    *" start "*)
      cr_w= cr_db=
      for cr_a; do
        if [ -n "$cr_w" ]; then
          grep -vx "$cr_a" "$cr_stopped" >"$cr_stopped.new" 2>/dev/null; mv "$cr_stopped.new" "$cr_stopped"
          [ "$cr_a" != db ] || cr_db=1
        fi
        [ "$cr_a" != start ] || cr_w=1
      done
      [ -z "$cr_db" ] || echo db >>"$cr_stopped"
      exit 0 ;;
    *" up -d --wait "*" db"*|*" up -d --no-deps --wait "*" db"*) exit 1 ;;
    *" up -d") : >"$cr_stopped"; rm -f "$DOCKER_LOG.down.${COMPOSE_PROJECT_NAME:-}"; echo db >>"$cr_stopped"; exit 0 ;;
  esac
fi
`, 0o644)
	return on
}

// A service that exits right after its start (its image crashing on start) is down, read as
// waitHealthy reads it (bringBack): the record's step after a sync's run step keeps it in the
// record, and the sync, or the release that syncs, ends live-services-down naming it, exit 1.
func TestStartLeftReadsACrashOnStartAsDown(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, kind string
		args       []string
	}{
		{"a sync", activity.KindSync, []string{"--sync", "--yes"}},
		{"a release that syncs", activity.KindRelease, []string{"--release-sync", "--yes"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			s.releaseProd(nil)
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				t.Fatalf("dev (%d):\n%s", code, out)
			}
			on := crashOnStart(s, "dev")
			write(t, on, "", 0o644)
			from := len(activityLines(t, host))
			out, code := s.run(nil, append([]string{"@dev"}, c.args...)...)
			ls := activityLines(t, host)[from:]
			if !slices.Contains(fakeDown(s, "shop-dev"), "db") {
				t.Fatalf("db runs: the crash is not staged (%d)\n%s", code, out)
			}
			end := syncEnd(ls, c.kind, "shop/dev")
			rec := readString(filepath.Join(s.root, "shop", "dev", syncState))
			if end == nil || code != 1 || end.Result != activity.ResultLiveServicesDown || !slices.Contains(end.Down, "db") || !strings.Contains(rec, "stop db ") {
				t.Errorf("%s whose db crashes on start (%d): its end %+v, the record %q, want live-services-down naming db, exit 1, db kept in the record\n%s", c.name, code, end, rec, out)
			}
			if err := os.Remove(on); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// holderCut leaves dev's holder killed outright in its run step (FAKE_KILL_RUN), its mark
// there, the holder's kind on the current release.
func holderCut(s *syncSetup) {
	s.t.Helper()
	killed := filepath.Join(s.t.TempDir(), "killed")
	out, _ := s.run([]string{"FAKE_KILL_RUN=" + killed}, "@dev", "--sync", "--yes")
	a := remote.ParseActivating(readString(filepath.Join(s.root, "shop", "dev", remote.ActivatingFile)))
	if !fileExists(killed) || a == nil || !a.BySync() {
		s.t.Fatalf("the holder was not cut in its run step, its mark %+v:\n%s", a, out)
	}
}

// A holder writes its mark over an earlier holder's naming current (cutMark), whose words its
// own would repeat: its run step failing with the script alive then leaves no mark, as the same
// sync after none does.
func TestHolderOverAnEarlierHoldersMark(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("FAKE_KILL_RUN reads /proc")
	}
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	holderCut(s)
	from := len(activityLines(t, host))
	out, code := s.run([]string{"FAKE_FAIL_DEPLOY=1"}, "@dev", "--sync", "--yes")
	end := syncEnd(activityLines(t, host)[from:], activity.KindSync, "shop/dev")
	if end == nil || end.Result != activity.ResultLiveStepFailed || code != 3 {
		t.Fatalf("the sync whose run step fails (%d): its end %+v\n%s", code, end, out)
	}
	if mark := filepath.Join(s.root, "shop", "dev", remote.ActivatingFile); fileExists(mark) {
		status, _ := s.run(nil, "@dev", "--status")
		t.Errorf("a sync whose run step failed left the cut holder's mark %q before it, which --status says as a cut:\n%s", readString(mark), status)
	}
}

// A holder's mark says the sync was cut before its run step finished, never what the data is:
// an import since replaced it, and --status does not call it the parent's.
func TestHolderMarkClaimsNothingOfTheData(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("FAKE_KILL_RUN reads /proc")
	}
	s, _ := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	holderCut(s)
	if _, errs, code := s.runIO(nil, tarOf(t, map[string]string{"db/ibdata": "imported\n"}), "@dev", "--import", "db", "--yes"); code != 0 {
		t.Fatalf("the import (%d):\n%s", code, errs)
	}
	if got := readString(filepath.Join(s.mnt("dev"), "db", "ibdata")); got != "imported\n" {
		t.Fatalf("dev's db holds %q after the import", got)
	}
	status, _ := s.run(nil, "@dev", "--status")
	// Words of the cut alone, then the release first, on the data as it is, then a sync again.
	rel, sync := strings.Index(status, "$ devopsy @dev --release"), strings.Index(status, "$ devopsy @dev --sync")
	if !strings.Contains(status, "was cut off past its copy, before its run step finished\n") || rel < 0 || sync < rel {
		t.Errorf("--status after an import into a child whose holder was cut in its run step:\n%s", status)
	}
}

// A holder clears its mark once its run step went through, before the record's step that starts
// what its finish left down: killed there, it leaves no mark saying its run step may not have
// run, what stays down left to the record.
func TestHolderClearsItsMarkOnceItsRunStepWentThrough(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("FAKE_CUT_HOW=kill reads /proc")
	}
	staged := func() *syncSetup {
		s, _ := activitySetup(t)
		s.releaseProd(nil)
		if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
			t.Fatalf("dev (%d):\n%s", code, out)
		}
		return s
	}
	// The start-left's start: the last start of dev's services, once its finish's failed.
	s := staged()
	count := filepath.Join(t.TempDir(), "count")
	if out, code := s.run([]string{"FAIL_START=shop-dev", "FAKE_CUT_COUNT=" + count}, "@dev", "--sync", "--yes"); code != 1 {
		t.Fatalf("the sync whose starts fail (%d):\n%s", code, out)
	}
	at := 0
	for i, l := range strings.Split(strings.TrimSpace(readString(count)), "\n") {
		if strings.HasPrefix(l, "shop-dev ") && strings.Contains(l, " start ") {
			at = i + 1
		}
	}
	if at == 0 {
		t.Fatalf("no start of dev's services among the calls:\n%s", readString(count))
	}
	s = staged()
	count = filepath.Join(t.TempDir(), "count")
	out, _ := s.run([]string{"FAIL_START=shop-dev", "FAKE_CUT_COUNT=" + count, "FAKE_CUT_AT=" + strconv.Itoa(at), "FAKE_CUT_HOW=kill"}, "@dev", "--sync", "--yes")
	log := readString(filepath.Join(s.root, "shop", "dev", s.current("dev"), remote.ServerLogFile))
	if !strings.Contains(log, "deploy in shop-dev") || !strings.Contains(readString(count), " start ") {
		t.Fatalf("the holder was not killed past its run step:\n%s\n--- the server's log:\n%s", out, log)
	}
	if mark := filepath.Join(s.root, "shop", "dev", remote.ActivatingFile); fileExists(mark) {
		status, _ := s.run(nil, "@dev", "--status")
		t.Errorf("a holder killed after its run step went through left its mark %q, which says its run step may not have run:\n%s", readString(mark), status)
	}
}

// What a finish could not make and stays created, its start failing too, is down: the record's
// step keeps it to make (make lines), and the reset ends live-services-down naming it, exit 1.
func TestStartLeftKeepsWhatStaysCreated(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// An up that waits fails once its containers are made, leaving them created, as an up whose
	// start fails (a port taken, say) leaves them; a start or an up that starts them ends that.
	created := filepath.Join(t.TempDir(), "created")
	write(t, s.log+".shop-dev", `case "$*" in
  *" up -d --wait "*|*" up -d --no-deps --wait "*) : >'`+created+`'; exit 1 ;;
  *" ps --all --format json"*) [ ! -e '`+created+`' ] || { printf '{"Service":"app","State":"created"}\n{"Service":"db","State":"created"}\n'; exit 0; } ;;
  *" start "*) [ ! -e '`+created+`' ] || exit 1 ;;
  *" up -d") rm -f '`+created+`' ;;
esac
`, 0o644)
	from := len(activityLines(t, host))
	out, code := s.run(nil, "@dev", "--reset", "--yes")
	ls := activityLines(t, host)[from:]
	if !fileExists(created) {
		t.Fatalf("the reset's services were not left created (%d):\n%s", code, out)
	}
	end := syncEnd(ls, activity.KindReset, "shop/dev")
	rec := readString(filepath.Join(s.root, "shop", "dev", syncState))
	if end == nil || code != 1 || end.Result != activity.ResultLiveServicesDown || len(end.Down) == 0 || !strings.Contains(rec, "make ") {
		t.Errorf("a reset whose services were left created, never started (%d): its end %+v, the record %q, want live-services-down naming them, kept to make\n%s", code, end, rec, out)
	}
}

// A run step exiting 78, devopsy's own code for a release live with services left down, ends its
// script with 1 (stepFailed, NoExit255): the release rolled back, its operator runs no local
// after step, and its end says the operator's exit, 1, its words the step's own, 78.
func TestRunStepExiting78RunsNoLocalAfterSteps(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	ran := filepath.Join(t.TempDir(), "after-ran")
	config := filepath.Join(s.dot, "config.yaml")
	write(t, config, strings.Replace(readString(config), "  release: deploy\n", "  release: {run: deploy, after: [local: noted]}\n", 1), 0o644)
	write(t, filepath.Join(s.dot, "commands", "noted"), "#!/bin/sh\n: >"+ran+"\n", 0o755)
	deploy := filepath.Join(s.dot, "commands", "deploy")
	write(t, deploy, strings.Replace(readString(deploy), "#!/bin/sh\n", "#!/bin/sh\n[ -z \"${FAKE_DEPLOY_78:-}\" ] || exit 78\n", 1), 0o755)
	was := s.current("prod")
	from := len(activityLines(t, host))
	out, code := s.run([]string{"FAKE_DEPLOY_78=1"}, "@prod", "--release")
	if s.current("prod") != was {
		t.Fatalf("the release whose run step exits 78 stayed live (%d):\n%s", code, out)
	}
	if fileExists(ran) {
		t.Errorf("a release rolled back, its run step exiting 78, ran its local after steps (%d):\n%s", code, out)
	}
	end := syncEnd(activityLines(t, host)[from:], activity.KindRelease, "shop/prod")
	if end == nil || code != 1 || end.Result != activity.ResultRolledBack || end.Exit == nil || *end.Exit != 1 || end.StepExit == nil || *end.StepExit != 78 || !strings.Contains(end.Msg, "(its run step, exit 78)") {
		t.Errorf("a release rolled back, its run step exiting 78 (%d): its end %+v, want exit 1, step exit 78 in its words", code, end)
	}
}

// A run step exiting 75, devopsy's own code for a wait that gave up with nothing changed, ends a
// sync or a release with 1, the step's code in its error: what went through, or was rolled
// back, is never taken for a wait to run again.
func TestRunStepExiting75ExitsOne(t *testing.T) {
	t.Parallel()
	// Each says the run step's failure as one error, the server's: a sync's holder its own, a
	// release its outcome, never the operator's line for a failure the server said nothing of.
	for _, c := range []struct {
		name, said string
		args       []string
	}{
		{"a sync", "devopsy: error: the sync's run step failed (75)", []string{"@dev", "--sync", "--yes"}},
		{"a release", "devopsy: error: release ", []string{"@prod", "--release"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, _ := activitySetup(t)
			deploy := filepath.Join(s.dot, "commands", "deploy")
			write(t, deploy, strings.Replace(readString(deploy), "#!/bin/sh\n", "#!/bin/sh\n[ -z \"${FAKE_DEPLOY_75:-}\" ] || exit 75\n", 1), 0o755)
			s.releaseProd(nil)
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				t.Fatalf("dev (%d):\n%s", code, out)
			}
			out, code := s.run([]string{"FAKE_DEPLOY_75=1"}, c.args...)
			if !strings.Contains(out, "running 'devopsy deploy'") || !strings.Contains(out, "failed (75)") {
				t.Fatalf("the run step did not fail with 75 (%d):\n%s", code, out)
			}
			if code != 1 || !strings.Contains(out, c.said) || strings.Count(out, "devopsy: error: ") != 1 {
				t.Errorf("%s whose run step exited 75 (%d), want exit 1 and one error, %q:\n%s", c.name, code, c.said, out)
			}
		})
	}
}

// startFaultsDocker replaces s's docker with the setup's own (syncBinOnce) but for:
//   - FAKE_START_EXITS=<project>: a compose start of that project's services goes through, as
//     Docker's does, and each service it started is exited again at once, as one whose image
//     refuses the data it finds is;
//   - FAKE_DB_UNHEALTHY=<project>: that project's db, running, is unhealthy wherever its
//     health is asked with its name (waitHealthy's ps);
//   - FAKE_START_KILLED=<file>, beside FAIL_START=<project>: that project's first start fails
//     as FAIL_START's does and makes the file, and every start after it kills its devopsy
//     outright instead (FAKE_KILL_START: SIGKILL, the OOM killer), making <file>.killed first.
func startFaultsDocker(t *testing.T, s *syncSetup) {
	t.Helper()
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	s.fake("docker", `#!/bin/sh
real=`+remote.Quote(filepath.Join(shared, "docker"))+`
p=${COMPOSE_PROJECT_NAME:-}
starts= health=
if [ "$1" = compose ] && [ -n "$p" ]; then
  case " $* " in
    *" start "?*) starts=1 ;;
    *" ps --all --format json "?*) health=1 ;;
  esac
fi
if [ -n "$starts" ] && [ "${FAKE_START_EXITS:-}" = "$p" ]; then
  "$real" "$@" || exit $?
  w=0
  for a; do
    [ "$w" != 1 ] || echo "$a" >>"$DOCKER_LOG.stopped.$p"
    [ "$a" != start ] || w=1
  done
  exit 0
fi
if [ -n "$health" ] && [ "${FAKE_DB_UNHEALTHY:-}" = "$p" ]; then
  "$real" "$@" | sed 's/"Service":"db","State":"running","Health":"healthy"/"Service":"db","State":"running","Health":"unhealthy"/'
  exit 0
fi
if [ -n "$starts" ] && [ -n "${FAKE_START_KILLED:-}" ] && [ "${FAIL_START:-}" = "$p" ]; then
  if [ -e "$FAKE_START_KILLED" ]; then
    : >"$FAKE_START_KILLED.killed"
    FAKE_KILL_START=1 exec "$real" "$@"
  fi
  : >"$FAKE_START_KILLED"
fi
exec "$real" "$@"
`)
}

// startFaultsChild is an activity setup with the fake above, prod released and dev, its
// child, released once without a sync.
func startFaultsChild(t *testing.T) (*syncSetup, string) {
	t.Helper()
	s, host := activitySetup(t)
	startFaultsDocker(t, s)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	return s, host
}

// heldDown is what the fake holds down of project, sorted, each once.
func heldDown(s *syncSetup, project string) []string {
	down := fakeDown(s, project)
	slices.Sort(down)
	return slices.Compact(down)
}

// The record's one step after a run step reads down as the finish does (bringBack): a service
// that exits again right after its start, or runs unhealthy, stays in the record, and the
// operation, a release snapshot's or a sync's, ends live-services-down naming it, exit 1.
func TestStartLeftReadsWhatIsNotUpAsDown(t *testing.T) {
	t.Parallel()
	t.Run("a release snapshot's stops exit again once started", func(t *testing.T) {
		t.Parallel()
		s, host := activitySetup(t)
		startFaultsDocker(t, s)
		s.envConfig("prod", "{snapshots: {release: true, mirror: true}}")
		s.releaseProd(nil)
		s.releaseProd(nil)
		s.waitReleaseTars()
		from := len(activityLines(t, host))
		out, code := s.run([]string{"FAKE_START_EXITS=shop-prod"}, "@prod", "--release")
		s.waitReleaseTars()
		down := heldDown(s, "shop-prod")
		if len(down) == 0 || !strings.Contains(out, "exited after starting") {
			t.Fatalf("no service exited again past the run step, the case is not staged (%d), %v down:\n%s", code, down, out)
		}
		end := syncEnd(activityLines(t, host)[from:], activity.KindRelease, "shop/prod")
		if end == nil || code != 1 || end.Result != activity.ResultLiveServicesDown || !slices.Equal(end.Down, down) {
			t.Errorf("a release whose snapshot's stops exited again once started (%d): its end %+v, %v down\n%s", code, end, down, out)
		}
		rec := readString(filepath.Join(s.root, "shop", "prod", syncState))
		for _, d := range down {
			if !strings.Contains(rec, "stop "+d+" ") {
				t.Errorf("%s is down, and not in the record %q", d, rec)
			}
		}
	})
	t.Run("a sync's service runs unhealthy", func(t *testing.T) {
		t.Parallel()
		s, host := startFaultsChild(t)
		from := len(activityLines(t, host))
		out, code := s.run([]string{"FAKE_DB_UNHEALTHY=shop-dev"}, "@dev", "--sync", "--yes")
		ls := activityLines(t, host)[from:]
		if len(notesOf(ls, activity.KindLeftDown, "shop/dev")) == 0 || !strings.Contains(out, "db is unhealthy") {
			t.Fatalf("the finish did not count db left down, the case is not staged (%d):\n%s", code, out)
		}
		end := syncEnd(ls, activity.KindSync, "shop/dev")
		if end == nil || code != 1 || end.Result != activity.ResultLiveServicesDown || !slices.Contains(end.Down, "db") {
			t.Errorf("a sync whose finish counted db left down, unhealthy, and still is past its run step (%d): its end %+v\n%s", code, end, out)
		}
		if rec := readString(filepath.Join(s.root, "shop", "dev", syncState)); !strings.Contains(rec, "stop db ") {
			t.Errorf("db is unhealthy still, and not in the record %q", rec)
		}
	})
}

// A service the record's step after a run step starts that comes up healthy a moment after
// another of its start exits again is up, never named down: the operation ends
// live-services-down naming only what stays down, and the record keeps only that.
//
// Fails on efd9d38 (bug: a service still starting is judged down): waitHealthy returns at the
// first container it reads exited, and bringBack then judges the rest at once (notUp), so app,
// running with its healthcheck still starting, is named down beside db, kept in the record and
// in the end's down. Seen by hand on a server: a release that synced ended "db, files did not
// start again" with files up and healthy seconds later.
func TestStartLeftWaitsForWhatStillStarts(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, kind string
		args       []string
	}{
		{"a sync", activity.KindSync, []string{"--sync", "--yes"}},
		{"a release that syncs", activity.KindRelease, []string{"--release-sync", "--yes"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			shared, err := syncBinOnce()
			if err != nil {
				t.Fatal(err)
			}
			// FAKE_STARTING, on shop-dev: every start leaves db exited again, and app exited at
			// its first start only; from its second, app runs with its healthcheck starting for
			// about 3 seconds, then healthy.
			s.fake("docker", `#!/bin/sh
real=`+remote.Quote(filepath.Join(shared, "docker"))+`
p=${COMPOSE_PROJECT_NAME:-}
if [ "$1" = compose ] && [ "$p" = shop-dev ] && [ -n "${FAKE_STARTING:-}" ]; then
  case " $* " in
    *" start "?*)
      "$real" "$@" || exit $?
      echo db >>"$DOCKER_LOG.stopped.$p"
      if [ ! -e "$FAKE_STARTING.app" ]; then
        : >"$FAKE_STARTING.app"
        echo app >>"$DOCKER_LOG.stopped.$p"
      else
        echo $(($(date +%s) + 3)) >"$FAKE_STARTING.until"
      fi
      exit 0 ;;
    *" ps --all --format json "?*)
      if [ -e "$FAKE_STARTING.until" ] && [ "$(date +%s)" -lt "$(cat "$FAKE_STARTING.until")" ]; then
        "$real" "$@" | sed 's/"Service":"app","State":"running","Health":"healthy"/"Service":"app","State":"running","Health":"starting"/'
        exit 0
      fi ;;
  esac
fi
exec "$real" "$@"
`)
			s.releaseProd(nil)
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				t.Fatalf("dev (%d):\n%s", code, out)
			}
			starting := filepath.Join(t.TempDir(), "starting")
			from := len(activityLines(t, host))
			out, code := s.run([]string{"FAKE_STARTING=" + starting}, append([]string{"@dev"}, c.args...)...)
			if !fileExists(starting + ".until") {
				t.Fatalf("app never started past its first start: the case is not staged (%d)\n%s", code, out)
			}
			end := syncEnd(activityLines(t, host)[from:], c.kind, "shop/dev")
			rec := readString(filepath.Join(s.root, "shop", "dev", syncState))
			// The end's exit is the operator's, 1, never a release script's LiveServicesDownExit.
			if end == nil || code != 1 || end.Result != activity.ResultLiveServicesDown || !slices.Equal(end.Down, []string{"db"}) || strings.Contains(rec, "stop app ") || end.Exit == nil || *end.Exit != 1 {
				t.Errorf("%s whose db exits again as app comes up healthy (%d): its end %+v, the record %q, want live-services-down naming db alone, exit 1, app out of the record\n%s", c.name, code, end, rec, out)
			}
		})
	}
}

// A start-left that ends any other way than 0 or LeftDownExit (its devopsy killed as it starts
// them) fails its operation (startedStep): the services it was to start are down, and neither a
// sync nor a release that syncs ends ok.
func TestStartLeftKilledFailsItsOperation(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, kind string
		args       []string
	}{
		{"a sync", activity.KindSync, []string{"--sync", "--yes"}},
		{"a release that syncs", activity.KindRelease, []string{"--release-sync", "--yes"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, host := startFaultsChild(t)
			failed := filepath.Join(t.TempDir(), "start-failed")
			from := len(activityLines(t, host))
			out, code := s.run([]string{"FAIL_START=shop-dev", "FAKE_START_KILLED=" + failed}, append([]string{"@dev"}, c.args...)...)
			ls := activityLines(t, host)[from:]
			down := heldDown(s, "shop-dev")
			if !fileExists(failed+".killed") || len(down) == 0 || len(notesOf(ls, activity.KindLeftDown, "shop/dev")) == 0 {
				t.Fatalf("start-left's devopsy was not killed with services down, the case is not staged (%d), %v down:\n%s", code, down, out)
			}
			if end := syncEnd(ls, c.kind, "shop/dev"); end == nil || code == 0 || end.Result == activity.ResultOK {
				t.Errorf("%s whose start-left was killed, %v down (%d): its end %+v\n%s", c.name, down, code, end, out)
			}
		})
	}
}

// A run step that fails after a finish that left services down ends naming what is still down
// then: a sync live-step-failed, read again without starting anything (still-down), since its
// run step may have started some; a release that syncs rolled back, its restart running the
// record's step as after a run step that went through (restartPrevious), rolled-back-down when
// some stay down.
func TestFailedRunStepEndNamesWhatIsStillDown(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, kind, result string
		env                []string
		args               []string
	}{
		{"a sync whose run step ups nothing", activity.KindSync, activity.ResultLiveStepFailed, []string{"FAKE_FAIL_DEPLOY=1"}, []string{"--sync", "--yes"}},
		{"a sync whose run step ups everything", activity.KindSync, activity.ResultLiveStepFailed, []string{"FAKE_DEPLOY_UP=1", "FAKE_FAIL_DEPLOY=1"}, []string{"--sync", "--yes"}},
		// The release's run step fails before its up, the restart's goes through.
		{"a release whose restart ups nothing", activity.KindRelease, activity.ResultRolledBackDown, []string{"FAKE_FAIL_ONCE=<once>"}, []string{"--release-sync", "--yes"}},
		{"a release whose restart ups everything", activity.KindRelease, activity.ResultRolledBack, []string{"FAKE_FAIL_ONCE=<once>", "FAKE_DEPLOY_UP=1"}, []string{"--release-sync", "--yes"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, host := startFaultsChild(t)
			from := len(activityLines(t, host))
			env := []string{"FAIL_START=shop-dev"}
			for _, e := range c.env {
				env = append(env, strings.ReplaceAll(e, "<once>", filepath.Join(t.TempDir(), "failed-once")))
			}
			out, code := s.run(env, append([]string{"@dev"}, c.args...)...)
			ls := activityLines(t, host)[from:]
			end := syncEnd(ls, c.kind, "shop/dev")
			if end == nil || code != 3 || end.Step != "run" || len(notesOf(ls, activity.KindLeftDown, "shop/dev")) == 0 {
				t.Fatalf("no run step failed after a finish that left services down, the case is not staged (%d), its end %+v:\n%s", code, end, out)
			}
			down := heldDown(s, "shop-dev")
			if named := slices.Sorted(slices.Values(end.Down)); end.Result != c.result || !slices.Equal(named, down) {
				t.Errorf("%s: its end %s names %v down, and %v are down:\n%s", c.name, end.Result, named, down, out)
			}
		})
	}
}

// A holder killed outright in its run step after a finish that left services down leaves its
// mark (its run step perhaps not run) and its record's stop lines, each read for what it is:
// --status says both, and the next sync starts what the record names, runs its run step and
// clears the mark, nothing left down.
func TestHolderCutInItsRunStepWithServicesDown(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("FAKE_KILL_RUN reads /proc")
	}
	s, host := startFaultsChild(t)
	dev := filepath.Join(s.root, "shop", "dev")
	mark := filepath.Join(dev, remote.ActivatingFile)
	killed := filepath.Join(t.TempDir(), "killed")
	from := len(activityLines(t, host))
	out, _ := s.run([]string{"FAIL_START=shop-dev", "FAKE_KILL_RUN=" + killed}, "@dev", "--sync", "--yes")
	down := heldDown(s, "shop-dev")
	if !fileExists(killed) || len(down) == 0 {
		t.Fatalf("the holder was not killed in its run step with services down, the case is not staged, %v down:\n%s", down, out)
	}
	a := remote.ParseActivating(readString(mark))
	if a == nil || a.Kind != activity.KindSync || "releases/"+a.ID != s.current("dev") {
		t.Errorf("the holder killed in its run step left the mark %q, want its kind on the current release", readString(mark))
	}
	rec := readString(filepath.Join(dev, syncState))
	for _, d := range down {
		if !strings.Contains(rec, "stop "+d+" ") {
			t.Errorf("%s is down, and not in the record %q", d, rec)
		}
	}
	if fileExists(filepath.Join(dev, remote.LeftDownFile)) || fileExists(filepath.Join(dev, remote.SyncTakenFile)) || fileExists(filepath.Join(dev, remote.SyncIncompleteFile)) {
		t.Errorf("the cut holder left a file of its sync beside its mark and its record")
	}
	if status, _ := s.run(nil, "@dev", "--status"); !strings.Contains(status, "was cut off past its copy") {
		t.Errorf("--status on it does not say the cut:\n%s", status)
	}
	if notes := notesOf(activityLines(t, host)[from:], activity.KindLeftDown, "shop/dev"); len(notes) != 1 || !slices.Equal(notes[0].Down, down) {
		t.Errorf("its left-down notes %+v, want one naming %v", notes, down)
	}
	again, code := s.run(nil, "@dev", "--sync", "--yes")
	if left := heldDown(s, "shop-dev"); code != 0 || len(left) != 0 || fileExists(mark) {
		t.Errorf("the next sync (%d) left %v down, its mark %q:\n%s", code, left, readString(mark), again)
	}
	ls := activityLines(t, host)[from:]
	var cut *activity.Line
	for i, l := range ls {
		if l.Kind == activity.KindSync && l.Env == "shop/dev" && l.Phase == activity.PhaseEnd && l.Result == activity.ResultCut {
			cut = &ls[i]
		}
	}
	if end := syncEnd(ls, activity.KindSync, "shop/dev"); cut == nil || cut.At != activity.AtCopied || end == nil || end.Result != activity.ResultOK {
		t.Errorf("the cut holder's end %+v, want cut past its copy, and the next sync's %+v, want ok", cut, end)
	}
}

// A holder whose run step failed while Docker does not answer keeps its own mark and leaves its
// record unended (ranStep, dockerGone), as an activation's failure path does: once Docker answers
// again, --status names the run step that did not finish.
func TestHolderRunStepFailedWithoutDockerKeepsItsMark(t *testing.T) {
	t.Parallel()
	s, _ := activitySetup(t)
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	// Docker answers nothing once the file is there: the run step makes it as it starts
	// (FAKE_DEPLOY_WAIT, let go at once), then fails (FAKE_FAIL_DEPLOY).
	gone := filepath.Join(t.TempDir(), "docker-gone")
	s.fake("docker", "#!/bin/sh\n[ ! -e "+remote.Quote(gone)+" ] || { echo 'Cannot connect to the Docker daemon' >&2; exit 1; }\nexec "+remote.Quote(filepath.Join(shared, "docker"))+" \"$@\"\n")
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	write(t, gone+".go", "", 0o644)
	out, code := s.run([]string{"FAKE_DEPLOY_WAIT=" + gone, "FAKE_FAIL_DEPLOY=1"}, "@dev", "--sync", "--yes")
	if code != 3 || !fileExists(gone) || !strings.Contains(out, "run step failed (3)") {
		t.Fatalf("the holder's run step did not fail with Docker gone, the case is not staged (%d):\n%s", code, out)
	}
	a := remote.ParseActivating(readString(filepath.Join(s.root, "shop", "dev", remote.ActivatingFile)))
	if a == nil || !a.BySync() {
		t.Errorf("a holder whose run step failed while Docker does not answer left the mark %+v: want its own kept, as an activation keeps its own then, for --status to name once Docker answers again\n%s", a, out)
	}
}

// A --no-code restore clears a cut's mark right after its run step went through, before its
// restored step (ranStep): a kill there leaves no mark saying the run step may not have run.
func TestNoCodeRestoreClearsACutOnceItsRunStepWentThrough(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("FAKE_KILL_RUN reads /proc")
	}
	s, _ := startFaultsChild(t)
	out, code := s.run(nil, "@dev", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("no snapshot taken (%d):\n%s", code, out)
	}
	holderCut(s)
	dev := filepath.Join(s.root, "shop", "dev")
	log := filepath.Join(dev, s.current("dev"), remote.ServerLogFile)
	ran := strings.Count(readString(log), "deploy in shop-dev")
	// Every start of dev's services kills its devopsy, from the first: restored's.
	killed := filepath.Join(t.TempDir(), "start-killed")
	write(t, killed, "", 0o644)
	out, code = s.run([]string{"FAIL_START=shop-dev", "FAKE_START_KILLED=" + killed}, "@dev", "--snapshots", "restore", m[1], "--no-code", "--yes")
	if !fileExists(killed+".killed") || strings.Count(readString(log), "deploy in shop-dev") <= ran || code == 0 {
		t.Fatalf("the restore's run step did not go through before its restored step was killed (%d):\n%s\n--- the server's log:\n%s", code, out, readString(log))
	}
	if mark := filepath.Join(dev, remote.ActivatingFile); fileExists(mark) {
		status, _ := s.run(nil, "@dev", "--status")
		t.Errorf("a --no-code restore whose run step went through left the mark %q, which says it may not have run:\n%s\n--- --status:\n%s", readString(mark), out, status)
	}
}
