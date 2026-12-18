package main

import (
	"bytes"
	"context"
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// cutRun runs devopsy bounded: a killed script's children may hold its output.
func cutRun(s *syncSetup, extra []string, args ...string) (string, int) {
	return cutRunIn(s, extra, nil, args...)
}

// cutRunIn is cutRun with stdin.
func cutRunIn(s *syncSetup, extra []string, stdin []byte, args ...string) (string, int) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), extra...)
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.WaitDelay = 2 * time.Second
	out, _ := cmd.CombinedOutput()
	return string(out), cmd.ProcessState.ExitCode()
}

// fakeDown is what the fake docker has not running for a compose project: stopped,
// or its container removed by a down and no up since.
func fakeDown(s *syncSetup, project string) []string {
	down := strings.Fields(readString(s.log + ".stopped." + project))
	up := strings.Fields(readString(s.log + ".up." + project))
	for _, name := range strings.Fields(readString(s.log + ".down." + project)) {
		if !slices.Contains(up, name) && !slices.Contains(down, name) {
			down = append(down, name)
		}
	}
	return down
}

// A restore failing past its switch takes its containers down, so what it
// stopped has none when it runs again: a run step that does not up every service
// leaves those to the restore, which brings them up as what it stopped, a start
// finding nothing to start.
func TestRestoreAgainBringsBackRemoved(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	if out, code := s.run([]string{"FAKE_FAIL_DEPLOY=1"}, "@prod", "--snapshots", "restore", m[1], "--yes"); code == 0 {
		t.Fatalf("the restore whose run step fails went through:\n%s", out)
	}
	if down := readString(s.log + ".down.shop-prod"); !strings.Contains(down, "db") {
		t.Fatalf("its failure took nothing down: %q", down)
	}
	base := filepath.Join(s.root, "shop", "prod")
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes")
	docker, _ := s.logs()
	if code != 0 || readMark(base) != nil {
		t.Fatalf("the restore again (%d), mark %+v:\n%s\n%s", code, readMark(base), out, docker)
	}
	if left := fakeDown(s, "shop-prod"); len(left) != 0 {
		t.Errorf("the restore completed with %v not running:\n%s\n%s", left, out, docker)
	}
}

// What a release snapshot, a restore or a sync stopped and could not start again past
// its run step stays in the record, so the next lock-taker starts it: the
// warning alone left it down for good, the mark and the record gone. A sync whose
// finish could not start them goes on to its run step and tries once more after it. The
// operation finishes, then fails (exit 1), its end live-services-down naming
// them, as its left-down note does once they were found: it ended ok with a
// service down. A release runs its local after steps before it fails, as its
// remote ones. In the restart of the release before, after a release's run
// step failed, they leave it rolled-back-down.
func TestLeftDownStartFailsStaysRecorded(t *testing.T) {
	t.Parallel()
	restore := func(more ...string) func(s *syncSetup) []string {
		return func(s *syncSetup) []string {
			out, code := s.run(nil, "@prod", "--snapshot")
			m := snapshotID.FindStringSubmatch(out)
			if code != 0 || m == nil {
				s.t.Fatalf("take (%d):\n%s", code, out)
			}
			return append([]string{"--snapshots", "restore", m[1], "--yes"}, more...)
		}
	}
	release := func(*syncSetup) []string { return []string{"--release"} }
	words := func(w ...string) func(*syncSetup) []string { return func(*syncSetup) []string { return w } }
	snaps := "{snapshots: {release: true, mirror: true}}"
	for _, c := range []struct {
		name, config, kind, result string
		failOnce                   bool
		code                       int
		args                       func(s *syncSetup) []string
		// env is the environment it runs on, prod unless it is dev, a child of prod.
		env string
	}{
		{"a release snapshot", snaps, activity.KindRelease, activity.ResultLiveServicesDown, false, 1, release, "prod"},
		{"a restore", "", activity.KindRestore, activity.ResultLiveServicesDown, false, 1, restore(), "prod"},
		{"a --no-code restore", "", activity.KindRestoreData, activity.ResultLiveServicesDown, false, 1, restore("--no-code"), "prod"},
		{"the restart after a failed release", snaps, activity.KindRelease, activity.ResultRolledBackDown, true, 3, release, "prod"},
		// Its release snapshot's set and its sync's, started once after its run step.
		{"a release that syncs", snaps, activity.KindRelease, activity.ResultLiveServicesDown, false, 1, words("--release-sync", "--yes"), "dev"},
		{"a sync", "", activity.KindSync, activity.ResultLiveServicesDown, false, 1, words("--sync", "--yes"), "dev"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			if conf := filepath.Join(s.dot, "config.yaml"); c.config != "" && c.env == "dev" {
				data := readString(conf)
				if !strings.Contains(data, "  dev: {parent: prod}\n") {
					t.Fatalf("no dev: {parent: prod} in the setup's config:\n%s", data)
				}
				write(t, conf, strings.Replace(data, "  dev: {parent: prod}\n", "  dev: {parent: prod, snapshots: "+strings.TrimSuffix(strings.TrimPrefix(c.config, "{snapshots: "), "}")+"}\n", 1), 0o644)
			} else if c.config != "" {
				s.envConfig(c.env, c.config)
			}
			s.releaseProd(nil)
			s.releaseProd(nil)
			next := []string{"--release"}
			if c.env == "dev" {
				next = []string{"--release-no-sync"}
				if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
					t.Fatalf("dev (%d):\n%s", code, out)
				}
			}
			project := "shop-" + c.env
			base := filepath.Join(s.root, "shop", c.env)
			ran := filepath.Join(t.TempDir(), "after-ran")
			if c.kind == activity.KindRelease {
				config := filepath.Join(s.dot, "config.yaml")
				write(t, config, strings.Replace(readString(config), "  release: deploy\n", "  release: {run: deploy, after: [local: noted]}\n", 1), 0o644)
				write(t, filepath.Join(s.dot, "commands", "noted"), "#!/bin/sh\n: >"+ran+"\n", 0o755)
			}
			args := append([]string{"@" + c.env}, c.args(s)...)
			from := len(activityLines(t, host))
			env := []string{"FAIL_START=" + project}
			if c.failOnce {
				env = append(env, "FAKE_FAIL_ONCE="+filepath.Join(t.TempDir(), "failed-once"))
			}
			out, code := s.run(env, args...)
			s.waitReleaseTars()
			down := strings.Fields(readString(s.log + ".stopped." + project))
			if code != c.code || !strings.Contains(out, "they stay stopped") || len(down) == 0 {
				t.Fatalf("the start past the run step failing (%d), %v down:\n%s", code, down, out)
			}
			rec := readString(filepath.Join(base, syncState))
			for _, d := range down {
				if !strings.Contains(rec, "stop "+d+" ") {
					t.Errorf("%s is down, and not in the record %q:\n%s", d, rec, out)
				}
			}
			var end *activity.Line
			var note []string
			for _, l := range activityLines(t, host)[from:] {
				switch {
				case l.Kind == c.kind && l.Phase == activity.PhaseEnd && l.Env == "shop/"+c.env:
					end = &l
				case l.Kind == activity.KindLeftDown:
					note = l.Down
				}
			}
			slices.Sort(down)
			if end == nil || end.Result != c.result || !slices.Equal(end.Down, down) || !slices.Equal(note, down) {
				t.Errorf("its end %+v, its note %v, %v down", end, note, down)
			}
			if c.result == activity.ResultLiveServicesDown && c.kind == activity.KindRelease && !fileExists(ran) {
				t.Errorf("its local after step did not run:\n%s", out)
			}
			if fileExists(filepath.Join(base, remote.LeftDownFile)) {
				t.Errorf("the names passed to the script stayed")
			}
			if out, code := s.run(nil, append([]string{"@" + c.env}, next...)...); code != 0 {
				t.Fatalf("the next release (%d):\n%s", code, out)
			}
			s.waitReleaseTars()
			if left := strings.Fields(readString(s.log + ".stopped." + project)); len(left) != 0 {
				t.Errorf("the next release left %v down", left)
			}
		})
	}
}

// An activation cut at every docker call it makes, by that call failing or by
// its script killed outright, keeps the promises a release makes whatever
// happens: current is a whole release, and the next release settles what is
// left and goes through with nothing left down, marked or cut; the activity
// log has one end for each operation it started (a sync's holder and its
// push each), its own or the next lock-taker's cut, and no line of what devopsy ran or read,
// its steps' calls being nested. A data operation is cut
// the same way, a take's own cut ended by the next take, which holds the
// snapshot lock its sweep needs, and so is a destroy, finished by the next
// destroy, which ends its cut. Hundreds of runs, so only when
// DEVOPSY_TEST_CUTS is set (e2e.yml): 1 runs them all, <k>/<n> the k-th of
// n shares (cutShare), so that jobs side by side each run one.
func TestActivationCuts(t *testing.T) {
	t.Parallel()
	gate := os.Getenv("DEVOPSY_TEST_CUTS")
	if gate == "" {
		t.Skip("DEVOPSY_TEST_CUTS is not set")
	}
	mine, err := cutShare(gate)
	if err != nil {
		t.Fatal(err)
	}
	how := []string{"fail"}
	if runtime.GOOS == "linux" {
		how = append(how, "kill")
	}
	// A snapshot to import, taken once from a setup of its own.
	var exported []byte
	snapshotTar := func(s *syncSetup) []byte {
		if exported == nil {
			out, code := s.run(nil, "@prod", "--snapshot")
			m := snapshotID.FindStringSubmatch(out)
			if code != 0 || m == nil {
				s.t.Fatalf("take (%d):\n%s", code, out)
			}
			var errs string
			if exported, errs, code = s.runIO(nil, nil, "@prod", "--snapshots", "export", m[1]); code != 0 {
				s.t.Fatalf("export (%d):\n%s", code, errs)
			}
		}
		return exported
	}
	modes := map[string]struct {
		config string
		env    string
		args   func(s *syncSetup) []string
		// stdin is what the command reads, none when nil.
		stdin func(s *syncSetup) []byte
		// next is what settles a cut before the next release, when the release alone does not.
		next []string
		// destroy is whether it removes the environment: what settles its cut is the next
		// destroy, and nothing is current after it.
		destroy bool
	}{
		"take":   {config: "", env: "prod", args: func(*syncSetup) []string { return []string{"--snapshot"} }, next: []string{"--snapshot"}},
		"export": {config: "", env: "prod", args: func(*syncSetup) []string { return []string{"--export", "db"} }},
		"import": {config: "", env: "prod", args: func(*syncSetup) []string { return []string{"--import", "db", "--yes"} }, stdin: func(s *syncSetup) []byte {
			return tarOf(s.t, map[string]string{"db/ibdata": "rows\n"})
		}},
		"snapshot-import": {config: "", env: "prod", args: func(*syncSetup) []string { return []string{"--snapshots", "import"} }, stdin: snapshotTar, next: []string{"--snapshot"}},
		"release":         {config: "", env: "prod", args: func(*syncSetup) []string { return []string{"--release"} }},
		"destroy":         {config: "", env: "prod", args: func(*syncSetup) []string { return []string{"--destroy", "--yes"} }, destroy: true},
		"snapshot":        {config: "{snapshots: {release: true, mirror: true}}", env: "prod", args: func(*syncSetup) []string { return []string{"--release"} }},
		"rollback":        {config: "{rollback: deploy}", env: "prod", args: func(*syncSetup) []string { return []string{"--rollback", "--yes"} }},
		"sync": {config: "", env: "dev", args: func(s *syncSetup) []string {
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				s.t.Fatalf("dev's release (%d):\n%s", code, out)
			}
			s.logs()
			return []string{"--sync", "--yes"}
		}},
		"reset": {config: "", env: "dev", args: func(s *syncSetup) []string {
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				s.t.Fatalf("dev's release (%d):\n%s", code, out)
			}
			s.logs()
			return []string{"--reset", "--yes"}
		}},
		"release-sync": {config: "", env: "dev", args: func(s *syncSetup) []string {
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				s.t.Fatalf("dev's release (%d):\n%s", code, out)
			}
			s.logs()
			return []string{"--release-sync", "--yes"}
		}},
		"restore": {config: "", env: "prod", args: func(s *syncSetup) []string {
			out, code := s.run(nil, "@prod", "--snapshot")
			m := snapshotID.FindStringSubmatch(out)
			if code != 0 || m == nil {
				s.t.Fatalf("take (%d):\n%s", code, out)
			}
			return []string{"--snapshots", "restore", m[1], "--yes"}
		}},
	}
	setup := func(t *testing.T, config string) (*syncSetup, string) {
		s, host := activitySetup(t)
		if config != "" {
			s.envConfig("prod", config)
		}
		s.releaseProd(nil)
		s.releaseProd(nil)
		return s, host
	}
	for name, m := range modes {
		// How many calls this mode makes.
		s, _ := setup(t, m.config)
		count := filepath.Join(t.TempDir(), "count")
		var stdin []byte
		if m.stdin != nil {
			stdin = m.stdin(s)
		}
		if out, code := cutRunIn(s, []string{"FAKE_CUT_COUNT=" + count}, stdin, append([]string{"@" + m.env}, m.args(s)...)...); code != 0 {
			t.Fatalf("%s (%d):\n%s", name, code, out)
		}
		s.waitReleaseTars()
		calls := strings.Count(readString(count), "\n")
		t.Logf("%s: %d calls", name, calls)
		for _, h := range how {
			for at := 1; at <= calls; at++ {
				sub := fmt.Sprintf("%s/%s/%d", name, h, at)
				if !mine(sub) {
					continue
				}
				t.Run(sub, func(t *testing.T) {
					t.Parallel()
					s, host := setup(t, m.config)
					args := m.args(s)
					var stdin []byte
					if m.stdin != nil {
						stdin = m.stdin(s)
					}
					from := len(activityLines(t, host))
					base := filepath.Join(s.root, "shop", m.env)
					was := s.current(m.env)
					count := filepath.Join(t.TempDir(), "count")
					out, code := cutRunIn(s, []string{"FAKE_CUT_COUNT=" + count, fmt.Sprintf("FAKE_CUT_AT=%d", at), "FAKE_CUT_HOW=" + h}, stdin, append([]string{"@" + m.env}, args...)...)
					to := len(activityLines(t, host))
					cutAt := readString(count)
					if n := strings.Split(strings.TrimSpace(cutAt), "\n"); len(n) >= at {
						cutAt = n[at-1]
					}
					s.waitReleaseTars()
					said := func() string {
						docker, _ := s.logs()
						return fmt.Sprintf("the cut (%d) at %q:\n%s\n--- docker since:\n%s", code, cutAt, out, docker)
					}
					// A destroy cut anywhere is finished by the next destroy, which removes the
					// environment and whatever the cut one left moved aside, and ends what it
					// left in the log: one end each.
					if m.destroy {
						if again, c := cutRun(s, nil, "@"+m.env, "--destroy", "--yes"); c != 0 {
							t.Errorf("the next destroy (%d):\n%s\n%s", c, again, said())
						}
						if left, _ := filepath.Glob(base + "*"); len(left) != 0 {
							t.Errorf("after the next destroy, %v left:\n%s", left, said())
						}
						if bad := endedOnce(t, host, from, to); bad != "" {
							t.Errorf("after the next destroy, the cut's activity: %s\n%s", bad, said())
						}
						return
					}
					// current is a whole release.
					cur := s.current(m.env)
					if cur == "" || !fileExists(filepath.Join(base, cur, "code", ".devopsy")) {
						t.Errorf("current %q (was %q) is no whole release: %s", cur, was, said())
					}
					// --status works, and what a cut left needs attention there
					// (statusWarned): stops recorded, a release cut off past its
					// switch, a mark.
					if st, c := cutRun(s, nil, "@"+m.env, "--status"); c != 0 && c != statusWarned && !strings.Contains(st, "did not complete") {
						t.Errorf("--status after it (%d):\n%s\n%s", c, st, said())
					}
					// A mark has its own way out, which a release refuses by
					// design, and so has a killed holder's sync, whose files the
					// next lock-taker reads as one that did not complete; a reset
					// cut in its wipe has a reset alone.
					wayOut := func() {
						t.Helper()
						way := []string{"--sync", "--yes"}
						if mark := readMark(base); mark != nil && mark.IsRestore() {
							way = []string{"--snapshots", "restore", mark.From, "--yes"}
						} else if mark.IsImport() {
							way = []string{"--import", mark.From, "--resolved", "--yes"}
						} else if fileExists(filepath.Join(base, remote.SyncWipingFile)) {
							way = []string{"--reset", "--yes"}
						}
						if again, c := cutRun(s, nil, append([]string{"@" + m.env}, way...)...); c != 0 {
							t.Errorf("the mark's way out %v (%d):\n%s\n%s", way, c, again, said())
						}
					}
					if readMark(base) != nil || fileExists(filepath.Join(base, remote.SyncWipingFile)) {
						wayOut()
					}
					if m.next != nil {
						if again, c := cutRun(s, nil, append([]string{"@" + m.env}, m.next...)...); c != 0 {
							t.Errorf("what settles it, %v (%d):\n%s\n%s", m.next, c, again, said())
						}
					}
					nextArgs := []string{"@" + m.env, "--release"}
					if m.env == "dev" {
						nextArgs = []string{"@dev", "--release-no-sync"}
					}
					next, c := cutRun(s, nil, nextArgs...)
					if c != 0 && strings.Contains(next, "did not complete") {
						wayOut()
						next, c = cutRun(s, nil, nextArgs...)
					}
					s.waitReleaseTars()
					if c != 0 {
						t.Errorf("the next release (%d):\n%s\n%s", c, next, said())
						return
					}
					// A sync's parent settles at its own next lock.
					if m.env == "dev" {
						if st, c := cutRun(s, nil, "@prod", "--release"); c != 0 {
							t.Errorf("the parent's next release (%d):\n%s\n%s", c, st, said())
						}
						s.waitReleaseTars()
					}
					for _, p := range []string{"shop-prod", "shop-dev"} {
						if left := fakeDown(s, p); len(left) != 0 {
							t.Errorf("after the next release, %s has %v left down:\n%s\n%s", p, left, next, said())
						}
					}
					for _, f := range []string{remote.ActivatingFile, remote.SyncIncompleteFile} {
						if fileExists(filepath.Join(base, f)) {
							t.Errorf("after the next release, %s left: %q\n%s\n%s", f, readString(filepath.Join(base, f)), next, said())
						}
					}
					if rec := readString(filepath.Join(base, syncState)); strings.TrimSpace(rec) != "" {
						t.Errorf("after the next release, the record holds %q\n%s\n%s", rec, next, said())
					}
					if fileExists(filepath.Join(base, s.current(m.env), remote.PendingFile)) {
						t.Errorf("after the next release, current is pending:\n%s\n%s", next, said())
					}
					if bad := endedOnce(t, host, from, to); bad != "" {
						t.Errorf("after the next release, the cut's activity: %s\n%s", bad, said())
					}
				})
			}
		}
	}
}

// cutShare reads DEVOPSY_TEST_CUTS: 1, every cut; <k>/<n>, the cuts whose subtest's name
// hashes to the k-th of n shares, by the name alone, so jobs that count a mode's calls apart
// never skip or repeat another mode's cuts.
func cutShare(gate string) (func(name string) bool, error) {
	if gate == "1" {
		return func(string) bool { return true }, nil
	}
	ks, ns, ok := strings.Cut(gate, "/")
	k, kerr := strconv.Atoi(ks)
	n, nerr := strconv.Atoi(ns)
	if !ok || kerr != nil || nerr != nil || n < 1 || k < 1 || k > n {
		return nil, fmt.Errorf("DEVOPSY_TEST_CUTS=%q: 1, or <k>/<n> with 1 <= k <= n", gate)
	}
	return func(name string) bool {
		h := fnv.New32a()
		_, _ = h.Write([]byte(name))
		return int(h.Sum32()%uint32(n)) == k-1
	}, nil
}

// The shares of DEVOPSY_TEST_CUTS hold every cut once, and nearly as many each.
func TestCutShares(t *testing.T) {
	t.Parallel()
	all, err := cutShare("1")
	if err != nil {
		t.Fatal(err)
	}
	var shares []func(string) bool
	for k := 1; k <= 2; k++ {
		mine, err := cutShare(fmt.Sprintf("%d/2", k))
		if err != nil {
			t.Fatal(err)
		}
		shares = append(shares, mine)
	}
	counts := make([]int, len(shares))
	for _, mode := range []string{"release", "take", "import"} {
		for _, h := range []string{"fail", "kill"} {
			for at := 1; at <= 100; at++ {
				name := fmt.Sprintf("%s/%s/%d", mode, h, at)
				in := 0
				for i, mine := range shares {
					if mine(name) {
						in++
						counts[i]++
					}
				}
				if in != 1 || !all(name) {
					t.Errorf("%s is in %d shares", name, in)
				}
			}
		}
	}
	if counts[0] < 250 || counts[1] < 250 {
		t.Errorf("shares of 600 cuts: %v", counts)
	}
	for _, bad := range []string{"0/2", "3/2", "x", "1/0", "2"} {
		if _, err := cutShare(bad); err == nil {
			t.Errorf("DEVOPSY_TEST_CUTS=%s taken", bad)
		}
	}
}
