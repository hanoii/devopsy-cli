package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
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
		switch l.Phase {
		case activity.PhaseStart:
			pids[l.Op] = l.Pid
		case activity.PhaseEnd:
			if p, ok := pids[l.Op]; !ok || p != l.Pid {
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
// release; a rollback that went live, naming the release it picked.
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
	step([]string{"FAKE_FAIL_ONCE=" + once}, "upload note r=R2 | release start r=R2 | switch note r=R2 | release end back step=run exit=3 prev=R1 r=R2", "@prod", "--release")
	step([]string{"FAKE_FAIL_DEPLOY=1"}, "upload note r=R3 | release start r=R3 | switch note r=R3 | release end back-down step=run exit=3 prev=R1 r=R3", "@prod", "--release")
	step(nil, "reload start r=R1 | reload end ok r=R1", "@prod", "--reload")
	// A snapshot's take writes nothing: no kind of its own yet.
	m := snapshotID.FindStringSubmatch(step(nil, "", "@prod", "--snapshot"))
	if m == nil {
		t.Fatal("no snapshot taken")
	}
	step(nil, strings.ReplaceAll("restore-data start r=R1 s=S | restore-data end ok r=R1 s=S", "S", m[1]), "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
	step(nil, strings.ReplaceAll("restore start s=S | switch note r=R4 | restore end ok r=R4 s=S", "S", m[1]), "@prod", "--snapshots", "restore", m[1], "--yes")
	step(nil, "rollback start | switch note r=R1 | rollback end ok r=R1", "@prod", "--rollback", "--yes")
	// Nor does a sync, its holder included.
	step(nil, "upload note r=R5 | release start r=R5 | switch note r=R5 | release end ok r=R5", "@dev", "--release-no-sync")
	step(nil, "", "@dev", "--sync", "--yes")
	// --activity: an operation a row, its notes under it, and why the last release that failed
	// did, by its log.
	out, code := s.run(nil, "@prod", "--activity")
	rows := regexp.MustCompile(`(?m)^\S+ \S+ +shop/prod +release +back-down +`).FindAllString(out, -1)
	if code != 0 || len(rows) != 1 || !regexp.MustCompile(`(?m)^\S+ \S+ +upload +note `).MatchString(out) || !strings.Contains(out, "$ devopsy @prod --log "+at(ids, 2)+"\n") {
		t.Errorf("--activity (%d):\n%s", code, out)
	}
}

// at is ids[i], "" past its end.
func at(ids []string, i int) string {
	if i < len(ids) {
		return ids[i]
	}
	return ""
}

// A release that takes a role nothing running holds writes a role note, its environment the
// script's; a reload, which takes no role, writes none.
func TestActivityRoleNote(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "DEVOPSY_HOME="); ok {
			write(t, filepath.Join(v, "config.yaml"), "releases:\n  root: "+root+"\n", 0o644)
		}
	}
	base := filepath.Join(root, "shop", "prod")
	release := filepath.Join(base, "releases", "1")
	rel := filepath.Join(release, remote.CodeDir)
	write(t, filepath.Join(rel, ".devopsy", "compose.yaml"), "services:\n  web:\n    image: x\n    labels: [devopsy.role=proxy]\n", 0o644)
	write(t, filepath.Join(release, remote.TargetEnvFile), "COMPOSE_PROJECT_NAME='shop-prod'\nDEVOPSY_PROJECT='shop'\nDEVOPSY_ENVIRONMENT='prod'\n", 0o644)
	bin := t.TempDir()
	// Nothing runs: no container holds the role.
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\nexit 0\n", 0o755)
	env = append(env, "PATH="+bin+":/usr/bin:/bin", images.BaseEnv+"="+base)
	if out, code := runDevopsy(t, rel, env, "--prepare-release"); code != 0 {
		t.Fatalf("--prepare-release (%d):\n%s", code, out)
	}
	if out, code := runDevopsy(t, rel, env, "--prepare-release", "reload"); code != 0 {
		t.Fatalf("--prepare-release reload (%d):\n%s", code, out)
	}
	ls := activityLines(t, host)
	if len(ls) != 1 || ls[0].Kind != activity.KindRole || ls[0].Phase != activity.PhaseNote || ls[0].Role != "proxy" || ls[0].Env != "shop/prod" {
		t.Errorf("%+v", ls)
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
// included) has no end, or more than one, in the whole log after from: "" when each has one.
func endedOnce(t *testing.T, host string, from, to int) string {
	t.Helper()
	ls := activityLines(t, host)
	ends := map[opKey]int{}
	for _, l := range ls[from:] {
		if l.Phase == activity.PhaseEnd {
			ends[keyOf(l)]++
		}
	}
	var bad []string
	for _, l := range ls[from:min(to, len(ls))] {
		if l.Phase == activity.PhaseStart && ends[keyOf(l)] != 1 {
			bad = append(bad, fmt.Sprintf("%s on %s (op %s) has %d ends", l.Kind, l.Env, l.Op, ends[keyOf(l)]))
		}
	}
	return strings.Join(bad, "; ")
}
