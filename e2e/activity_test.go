//go:build e2e

package e2e

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// activityDir is the directory of the server's activity log (activity.Path).
var activityDir = filepath.Dir(activity.Path)

// activityLog makes the server's activity log as --server-setup makes it (the e2e servers have
// no systemd for the setup itself), with the setup record the writer needs, both removed after
// the test (resetLane too).
func activityLog(t *testing.T) {
	t.Helper()
	setupRecord(t)
	t.Cleanup(func() { asRoot(t, server, "rm -rf "+activityDir) })
	if out, code := asRoot(t, server, "install -d -m 0751 -o root -g devopsy "+activityDir+" && install -m 0640 -o devopsy -g devopsy /dev/null "+activity.Path); code != 0 {
		t.Fatalf("the activity log (%d): %s", code, out)
	}
}

// activityJSON is what --activity --json lists of the address, a parsed line each, an open
// operation's start with its state.
func activityJSON(t *testing.T, dir, address string) []activity.Entry {
	t.Helper()
	out, code := op(t, dir, "devopsy "+address+" --activity --json")
	if code != 0 {
		t.Fatalf("--activity --json (%d):\n%s", code, out)
	}
	var es []activity.Entry
	for _, raw := range strings.Split(strings.TrimSpace(out), "\n") {
		if raw == "" {
			continue
		}
		e := activity.Parse(raw)
		if !e.Parsed {
			t.Fatalf("a line that is no JSON: %q", raw)
		}
		es = append(es, e)
	}
	return es
}

// The activity of releases on a real server, its locks real: a release under way is running,
// one killed outright past its switch is cut until the next release locks the environment,
// whose sweep ends it as cut at its switch, and --activity shows the three as rows.
func TestActivityE2E(t *testing.T) {
	activityLog(t)
	dir := project(t, "activitye2e", map[string]string{
		".devopsy/config.yaml":  "project: activitye2e\nenvironments:\n  prod:\n    mode: image\n    release: {prepare: [wait], run: deploy}\n",
		".devopsy/compose.yaml": "services:\n  app:\n    image: busybox:1.37\n    command: [sleep, infinity]\n",
		".devopsy/commands/wait": "#!/bin/sh\n## Description: waits while ~/act-wait exists\n" +
			"while [ -e \"$HOME/act-wait\" ]; do : >\"$HOME/act-waiting\"; sleep 0.2; done\n",
		// Once ~/act-kill exists, the activation's shell killed outright (SIGKILL, a reboot): the
		// topmost ancestor running the script, its command line's script first its needs.
		".devopsy/commands/deploy": "#!/bin/sh\n## Description: starts, its activation killed once ~/act-kill exists\n" +
			"if [ -e \"$HOME/act-kill\" ]; then rm -f \"$HOME/act-kill\"; p=$PPID; k=\n" +
			"  while [ \"$p\" -gt 1 ]; do ! tr '\\0' '\\n' </proc/$p/cmdline | grep -q '^devopsy_needs=' || k=$p; p=$(cut -d' ' -f4 /proc/$p/stat); done\n" +
			"  [ -z \"$k\" ] || kill -KILL \"$k\"; exit 0\nfi\nexec devopsy up -d --wait\n",
	})
	t.Cleanup(func() { srv(t, "rm -f act-wait act-waiting act-kill") })

	// Under way: running, its record's lock held.
	srv(t, "touch act-wait")
	background(t, dir, "devopsy @server:prod --release", "/tmp/activitye2e")
	eventually(t, time.Minute, "the release's prepare waiting", func() bool { return exists(t, "act-waiting") })
	es := activityJSON(t, dir, "@server:prod")
	if len(es) == 0 || es[len(es)-1].Open != activity.OpenRunning || es[len(es)-1].Line.Kind != activity.KindRelease {
		t.Fatalf("a release under way: %+v", es)
	}
	srv(t, "rm -f act-wait")
	eventually(t, time.Minute, "the release ended", func() bool {
		ls := activityJSON(t, dir, "@server:prod")
		return len(ls) > 0 && ls[len(ls)-1].Line.Phase == activity.PhaseEnd
	})
	if es := activityJSON(t, dir, "@server:prod"); es[len(es)-1].Line.Result != activity.ResultOK {
		t.Fatalf("the release: %+v", es[len(es)-1])
	}

	// Killed past its switch: cut, by its record, until the next release sweeps it.
	srv(t, "touch act-kill")
	out, _ := op(t, dir, "devopsy @server:prod --release")
	cur, _ := srv(t, "readlink activitye2e/prod/current")
	cut := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(cur), "releases/"), "/code")
	es = activityJSON(t, dir, "@server:prod")
	if last := es[len(es)-1]; last.Open != activity.OpenCut || last.Line.Release != cut {
		t.Fatalf("a release killed past its switch (current %s): %+v\n%s", cut, last, out)
	}
	if out, code := op(t, dir, "devopsy @server:prod --release"); code != 0 {
		t.Fatalf("the next release (%d):\n%s", code, out)
	}
	var ends []string
	for _, e := range activityJSON(t, dir, "@server:prod") {
		if e.Open != "" {
			t.Errorf("open after the next release: %s", e.Raw)
		}
		if e.Line.Phase == activity.PhaseEnd {
			b, _ := json.Marshal(e.Line.Exit)
			ends = append(ends, e.Line.Result+" "+e.Line.At+" "+string(b))
		}
	}
	if strings.Join(ends, ", ") != "ok  null, cut switch null, ok  null" {
		t.Errorf("the releases' ends: %q", ends)
	}
	view, code := op(t, dir, "devopsy @server:prod --activity")
	if rows := regexp.MustCompile(`(?m)^\S+ \S+ +activitye2e/prod +release +(ok|cut) `).FindAllString(view, -1); code != 0 || len(rows) != 3 {
		t.Errorf("--activity (%d):\n%s", code, view)
	}
}
