//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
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
	activityLogOn(t, server, srv)
}

// activityLogOn is activityLog on the server name, run running as its deploy user (srv, srv2).
func activityLogOn(t *testing.T, name string, run func(*testing.T, string) (string, int)) {
	t.Helper()
	setupRecordOn(t, run)
	t.Cleanup(func() { asRoot(t, name, "rm -rf "+activityDir) })
	if out, code := asRoot(t, name, "install -d -m 0751 -o root -g devopsy "+activityDir+" && install -m 0640 -o devopsy -g devopsy /dev/null "+activity.Path+
		" && install -d -m 0700 -o devopsy -g devopsy "+activity.ProjectsDir); code != 0 {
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

// opLines is what --activity --json lists of the address by operation, a line each as
// "<kind> <phase or note> <result>", an open operation's state an entry after its lines
// ("<kind> start <state>"), and the operations' ids in order.
func opLines(t *testing.T, dir, address string) (map[string][]string, []string) {
	t.Helper()
	ops, order := map[string][]string{}, []string(nil)
	for _, e := range activityJSON(t, dir, address) {
		l := e.Line
		if _, ok := ops[l.Op]; !ok {
			order = append(order, l.Op)
		}
		ops[l.Op] = append(ops[l.Op], strings.Join(strings.Fields(l.Kind+" "+l.Phase+" "+l.Result+" "+e.Open), " "))
	}
	return ops, order
}

// The activity of syncs across two servers, through real sessions and the sync key's forced
// command: one op on both servers' lines, the child's sync naming its parent and the parent's
// push naming its child; a sync whose holder is killed outright mid-copy is cut until the next
// sync locks the child, which ends it cut, marks the child partial as it settles and clears the
// mark once its own copy is complete; the child destroyed keeps its history in the log.
func TestActivitySyncsE2E(t *testing.T) {
	secondServer(t)
	activityLog(t)
	activityLogOn(t, server2, srv2)
	dir := acrossReleased(t, "actsyncs")
	t.Cleanup(func() { srv2(t, "rm -f import-wait-actsyncs-dev importing-actsyncs-dev") })

	if out, code := op(t, dir, noAgent+" devopsy @dev --sync --yes"); code != 0 {
		t.Fatalf("a sync (%d):\n%s", code, out)
	}
	child, order := opLines(t, dir, "@dev")
	parent, _ := opLines(t, dir, "@prod")
	id := order[len(order)-1]
	if got, want := strings.Join(child[id], ", "), "sync start, sync end ok"; got != want {
		t.Errorf("the sync on the child's server: %q, want %q", got, want)
	}
	if got, want := strings.Join(parent[id], ", "), "push start, push end ok"; got != want {
		t.Errorf("the push on the parent's server, by the sync's op %s: %q, want %q (all: %q)", id, got, want, parent)
	}
	es := activityJSON(t, dir, "@dev")
	if l := es[len(es)-1].Line; l.Parent != "server:prod" {
		t.Errorf("the sync's parent: %+v", l)
	}
	es = activityJSON(t, dir, "@prod")
	if l := es[len(es)-1].Line; l.Child != "server2:2222:dev" {
		t.Errorf("the push's child: %+v", l)
	}

	// The holder killed outright while the import writes: cut, by its record, until the next sync.
	srv2(t, "rm -f importing-actsyncs-dev; echo 10 >import-wait-actsyncs-dev")
	background(t, dir, fast()+" "+noAgent+" devopsy @dev --sync --yes; echo exit=$?", "/tmp/actsyncs.log")
	eventually(t, time.Minute, "the import running", func() bool { return exists2(t, "importing-actsyncs-dev") })
	if out, code := srv2(t, `for r in actsyncs/dev/.devopsy-activity.sync.*; do kill -KILL "${r##*.}"; done`); code != 0 {
		t.Fatalf("killing the holder (%d): %s", code, out)
	}
	eventually(t, quiet(18, time.Minute), "the operator's devopsy ended", func() bool {
		out, _ := op(t, "/", "cat /tmp/actsyncs.log")
		return strings.Contains(out, "exit=")
	})
	srv2(t, "rm -f import-wait-actsyncs-dev")
	eventually(t, quiet(18, time.Minute), "the child's lock free", func() bool { return free2(t, "actsyncs/dev/.lock") })
	child, order = opLines(t, dir, "@dev")
	killed := order[len(order)-1]
	if got := strings.Join(child[killed], ", "); got != "sync start, sync start cut" {
		log, _ := op(t, "/", "cat /tmp/actsyncs.log")
		t.Fatalf("the killed sync: %q\n%s", got, log)
	}
	if out, code := op(t, dir, noAgent+" devopsy @dev --sync --yes"); code != 0 {
		t.Fatalf("the next sync (%d):\n%s", code, out)
	}
	child, order = opLines(t, dir, "@dev")
	if got, want := strings.Join(child[killed], ", "), "sync start, sync end cut"; got != want {
		t.Errorf("the killed sync after the next: %q, want %q", got, want)
	}
	if got, want := strings.Join(child[order[len(order)-1]], ", "), "sync start, marked note, cleared note, sync end ok"; got != want {
		t.Errorf("the next sync: %q, want %q", got, want)
	}
	// Nothing open on either server: the killed holder's push ended on its own.
	for _, a := range []string{"@dev", "@prod"} {
		for _, e := range activityJSON(t, dir, a) {
			if e.Open != "" {
				t.Errorf("open on %s after the next sync: %s", a, e.Raw)
			}
		}
	}

	// The child destroyed: its history stays in the server's log, the destroy its last
	// operation, and nothing is left open, its record beside server.yaml gone with its end.
	if out, code := op(t, dir, noAgent+" devopsy @dev --destroy --yes"); code != 0 {
		t.Fatalf("the destroy (%d):\n%s", code, out)
	}
	child, order = opLines(t, dir, "@dev")
	if got, want := strings.Join(child[order[len(order)-1]], ", "), "destroy start, destroy end ok"; got != want {
		t.Errorf("the destroy: %q, want %q", got, want)
	}
	if got, want := strings.Join(child[killed], ", "), "sync start, sync end cut"; got != want {
		t.Errorf("the killed sync after the destroy: %q, want %q", got, want)
	}
	for _, e := range activityJSON(t, dir, "@dev") {
		if e.Open != "" {
			t.Errorf("open on @dev after its destroy: %s", e.Raw)
		}
	}
	if out, _ := srv2(t, "ls -A ~/.config/devopsy/activity 2>/dev/null"); strings.TrimSpace(out) != "" {
		t.Errorf("the destroys' records left: %q", out)
	}
}

// The activity of the data's operations on a real server: a take, an export imported back into
// the same service, and a snapshot's export imported back, each one operation that ends ok,
// the import's mark written and cleared, the snapshot imported under a new id. Through a file:
// piped into the same environment, an import that takes its lock first waits for data the
// export cannot send until it has that lock.
func TestActivityDataE2E(t *testing.T) {
	activityLog(t)
	t.Cleanup(func() { op(t, "/", "rm -f /tmp/actdata.tar") })
	dir := snapshotProject(t, "actdata", "{}")
	if out, code := op(t, dir, "devopsy @prod --release"); code != 0 {
		t.Fatalf("prod (%d):\n%s", code, out)
	}
	last := func() []string {
		ops, order := opLines(t, dir, "@prod")
		return ops[order[len(order)-1]]
	}
	out, code := op(t, dir, "devopsy @prod --snapshot")
	m := takenID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	if got, want := strings.Join(last(), ", "), "snapshot start, snapshot end ok"; got != want {
		t.Errorf("the take: %q, want %q", got, want)
	}
	es := activityJSON(t, dir, "@prod")
	if l := es[len(es)-1].Line; l.Snapshot != m[1] || l.Release == "" {
		t.Errorf("the take's end: %+v", l)
	}

	if out, code := op(t, dir, "devopsy @prod --export app >/tmp/actdata.tar && devopsy @prod --import app --yes </tmp/actdata.tar"); code != 0 {
		t.Fatalf("an export, then an import (%d):\n%s", code, out)
	}
	ops, order := opLines(t, dir, "@prod")
	if len(order) < 2 {
		t.Fatalf("the export and the import: %q", ops)
	}
	pair := []string{strings.Join(ops[order[len(order)-2]], ", "), strings.Join(ops[order[len(order)-1]], ", ")}
	slices.Sort(pair)
	if got, want := strings.Join(pair, " | "), "export start, export end ok | import start, marked note, cleared note, import end ok"; got != want {
		t.Errorf("an export, then an import: %q, want %q", got, want)
	}

	if out, code := op(t, dir, "devopsy @prod --snapshots export "+m[1]+" >/tmp/actdata.tar && devopsy @prod --snapshots import </tmp/actdata.tar"); code != 0 {
		t.Fatalf("a snapshot's export, then its import (%d):\n%s", code, out)
	}
	ops, order = opLines(t, dir, "@prod")
	pair = []string{strings.Join(ops[order[len(order)-2]], ", "), strings.Join(ops[order[len(order)-1]], ", ")}
	slices.Sort(pair)
	if got, want := strings.Join(pair, " | "), "snapshot-export start, snapshot-export end ok | snapshot-import start, snapshot-import end ok"; got != want {
		t.Errorf("a snapshot's export, then its import: %q, want %q", got, want)
	}
	imported := ""
	for _, e := range activityJSON(t, dir, "@prod") {
		if e.Open != "" {
			t.Errorf("open after them: %s", e.Raw)
		}
		if e.Line.Kind == activity.KindSnapshotImport && e.Line.Phase == activity.PhaseEnd {
			imported = e.Line.Snapshot
		}
	}
	if imported == "" || imported == m[1] {
		t.Errorf("the snapshot imported as %q, from %s", imported, m[1])
	}
}

// What is typed on a target writes its line on the server, and what devopsy runs on its own none:
// an up with its services, an exec three times one line and its count once its hour is past
// (moved back here, then written by the next release's sweep), a project command whose script
// calls devopsy exec its own line alone, --env a read, a forward its line, a --shell-host with
// its stdin closed its line on the environment; the releases' own pulls and ups none. A --vars
// set, list and unset write their lines by key, never a value, and a key added and removed on
// the server its line each, by its fingerprint. --gc after a one-off went past its age writes
// its start and its end, by what it removed; its dry run writes nothing.
func TestActivityAccessE2E(t *testing.T) {
	activityLog(t)
	t.Cleanup(func() { srv(t, "rm -f .config/devopsy/activity-counts") })
	dir := project(t, "accesse2e", map[string]string{
		".devopsy/config.yaml":     "project: accesse2e\nenvironments:\n  prod:\n    mode: image\n    release: {run: deploy}\n",
		".devopsy/compose.yaml":    "services:\n  web:\n    image: busybox:1.37\n    command: [sleep, infinity]\n  db:\n    image: busybox:1.37\n    command: [sleep, infinity]\n",
		".devopsy/commands/deploy": "#!/bin/sh\n## Description: starts\nexec devopsy up -d --wait\n",
		".devopsy/commands/inner":  "#!/bin/sh\n## Description: runs a word in web\nexec devopsy exec -T web true\n",
	})
	exec := func(kind string) []activity.Line {
		var ls []activity.Line
		for _, e := range activityJSON(t, dir, "@server:prod") {
			if e.Open == "" && e.Pending == "" && (e.Line.Phase == activity.PhaseExec || e.Line.Kind == activity.KindRead) && (kind == "" || e.Line.Kind == kind) {
				ls = append(ls, e.Line)
			}
		}
		return ls
	}
	run := func(command string) {
		t.Helper()
		if out, code := op(t, dir, command); code != 0 {
			t.Fatalf("%s (%d):\n%s", command, code, out)
		}
	}
	run("devopsy @server:prod --release")
	if ls := exec(""); len(ls) != 0 {
		t.Fatalf("a release's own calls: %+v", ls)
	}
	run("devopsy @server:prod up -d web db")
	for range 3 {
		run("devopsy @server:prod exec -T web true")
	}
	run("devopsy @server:prod inner")
	run("devopsy @server:prod --env >/dev/null")
	run("nohup devopsy @server:prod --forward 0:web:80 >/tmp/accesse2e-fwd 2>&1 </dev/null & echo $! >/tmp/accesse2e-fwd.pid")
	t.Cleanup(func() { op(t, dir, "kill $(cat /tmp/accesse2e-fwd.pid) 2>/dev/null; rm -f /tmp/accesse2e-fwd.pid") })
	eventually(t, time.Minute, "the forward's line", func() bool { return len(exec(activity.KindForward)) == 1 })
	run("kill -INT $(cat /tmp/accesse2e-fwd.pid)")
	run("devopsy @server:prod --shell-host </dev/null")
	var got []string
	for _, l := range exec("") {
		w := l.Kind + " " + l.Verb + l.Command + l.What + " " + l.Service + strings.Join(l.Changed, ",")
		if l.Env != "accesse2e/prod" || l.Release == "" && l.Kind != activity.KindShellHost {
			t.Errorf("%s: env %q release %q", l.Msg, l.Env, l.Release)
		}
		got = append(got, w)
	}
	want := []string{"compose up web,db", "compose exec web", "command inner ", "read env ", "forward  web", "shell-host  "}
	if strings.Join(got, "; ") != strings.Join(want, "; ") {
		t.Errorf("the lines:\n%q\nwant:\n%q", got, want)
	}
	// Its hour moved back: the next release's sweep writes the count, and its own calls nothing.
	if out, code := srv(t, `sed -i 's/"hour":"[^"]*"/"hour":"2026-01-01T00:00:00Z"/g' .config/devopsy/activity-counts`); code != 0 {
		t.Fatalf("moving the counts' hour (%d): %s", code, out)
	}
	run("devopsy @server:prod --release")
	ls := exec("")
	if len(ls) != len(want)+1 || ls[len(ls)-1].Kind != activity.KindCompose || ls[len(ls)-1].Verb != "exec" || ls[len(ls)-1].Count != 2 || ls[len(ls)-1].Hour != "2026-01-01T00:00:00Z" {
		t.Errorf("after the next release: %+v", ls[len(want):])
	}

	// The variables: an edit's line by key, a listing's read, never a value.
	run("LOG_LEVEL=e2e-s3cret-level devopsy @server:prod --vars set LOG_LEVEL")
	run("devopsy @server:prod --vars >/dev/null")
	run("devopsy @server:prod --vars unset LOG_LEVEL")
	var vars []string
	for _, e := range activityJSON(t, dir, "@server:prod") {
		l := e.Line
		switch {
		case strings.Contains(e.Raw, "e2e-s3cret-level"):
			t.Errorf("a value in the log: %s", e.Raw)
		case l.Kind == activity.KindVarsSet || l.Kind == activity.KindVarsUnset:
			vars = append(vars, l.Kind+" "+l.Result+" "+strings.Join(l.Changed, ","))
		case l.Kind == activity.KindRead && l.What == activity.ReadVars:
			vars = append(vars, "read vars")
		}
	}
	if want := []string{"vars-set ok LOG_LEVEL", "read vars", "vars-unset ok LOG_LEVEL"}; !slices.Equal(vars, want) {
		t.Errorf("the variables' lines: %q, want %q", vars, want)
	}

	// A key added and removed on the server: its line each, by its fingerprint.
	if out, code := op(t, "/", "rm -f /tmp/accesse2e-key /tmp/accesse2e-key.pub && ssh-keygen -q -t ed25519 -N '' -C accesse2e@ci -f /tmp/accesse2e-key && ssh-keygen -lf /tmp/accesse2e-key.pub | cut -d' ' -f2"); code != 0 {
		t.Fatalf("the key (%d): %s", code, out)
	} else {
		fp := strings.TrimSpace(out)
		blob, _ := op(t, "/", "cut -d' ' -f2 /tmp/accesse2e-key.pub")
		t.Cleanup(func() {
			srv(t, "grep -v "+quote(strings.TrimSpace(blob))+" ~/.ssh/authorized_keys >~/.ssh/k.tmp; cat ~/.ssh/k.tmp >~/.ssh/authorized_keys; rm -f ~/.ssh/k.tmp")
			op(t, "/", "rm -f /tmp/accesse2e-key /tmp/accesse2e-key.pub")
		})
		run("devopsy @server: --ssh-keys add /tmp/accesse2e-key.pub --restricted")
		run("devopsy @server: --ssh-keys remove " + fp)
		var keys []string
		for _, e := range activityJSON(t, dir, "@server:") {
			if l := e.Line; l.Kind == activity.KindSSHKeyAdded || l.Kind == activity.KindSSHKeyRemoved {
				keys = append(keys, fmt.Sprintf("%s %s %s %v", l.Kind, l.Key, l.Comment, l.Restricted))
			}
		}
		if want := []string{activity.KindSSHKeyAdded + " " + fp + " accesse2e@ci true", activity.KindSSHKeyRemoved + " " + fp + " accesse2e@ci true"}; !slices.Equal(keys, want) {
			t.Errorf("the keys' lines: %q, want %q", keys, want)
		}
	}

	// --gc: a one-off past its age (a second, gcAges) removed, its lines the server's own.
	gcAges(t, "containers: 1s")
	run("devopsy @server:prod run web true")
	gcs := func() []string {
		var out []string
		for _, e := range activityJSON(t, dir, "@server:") {
			if l := e.Line; l.Kind == activity.KindGC {
				out = append(out, l.Phase+" "+l.Result+" "+l.Env+strings.Join(l.Changed, ","))
			}
		}
		return out
	}
	eventually(t, time.Minute, "the one-off past its age", func() bool {
		out, _ := op(t, dir, "devopsy @server: --gc --dry-run 2>&1")
		return strings.Contains(out, "accesse2e-prod-web-run-")
	})
	if got := gcs(); len(got) != 0 {
		t.Errorf("the dry runs wrote %q", got)
	}
	if out, code := op(t, dir, "devopsy @server: --gc --yes 2>&1"); code != 0 && code != 3 {
		t.Fatalf("--gc --yes (%d):\n%s", code, out)
	}
	if got := gcs(); len(got) != 2 || got[0] != "start  " || !regexp.MustCompile(`^end ok [0-9]+ one-offs?(,|$)`).MatchString(got[1]) {
		t.Errorf("--gc's lines: %q", got)
	}
}

// gcAges writes the deploy user's gc: ages (ages its keys) into a config.yaml of the test's own,
// removed after the test (resetLane too): the e2e server has none.
func gcAges(t *testing.T, ages string) {
	t.Helper()
	t.Cleanup(func() {
		srv(t, "c=.config/devopsy; [ ! -e $c/config.yaml.e2e-made ] || rm -f $c/config.yaml $c/config.yaml.e2e-made")
	})
	if out, code := srv(t, "c=.config/devopsy; [ ! -e $c/config.yaml ] && mkdir -p $c && touch $c/config.yaml.e2e-made && printf 'gc:\\n  %s\\n' "+quote(ages)+" >$c/config.yaml"); code != 0 {
		t.Fatalf("gc: in the deploy user's config (%d): %s", code, out)
	}
}
