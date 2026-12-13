package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Every script that reads a snapshot's directory holds the snapshot lock
// (fd 6) while it does: a full restore reads the snapshot's tars and then
// writes its mark naming it, while a take's pruning and --snapshots remove
// remove snapshots under that lock alone, with the release lock gone, so
// without it the snapshot being restored can go halfway through.
//
// Held to the data step, with release snapshots on too: their setup
// reopening fd 6, or giving it up when it takes none (a marked
// environment, nothing with data), would let a removal or a take's
// pruning in before the restore's mark names the snapshot.
func TestRestoreScriptsTakeSnapshotLock(t *testing.T) {
	t.Parallel()
	tg := &Target{Name: "prod", Host: "h", Path: "app/prod", Mode: ModeImage}
	on := &Target{Name: "prod", Host: "h", Path: "app/prod", Mode: ModeImage, SnapshotsRelease: SnapshotSetting{Enabled: true, Keep: 1}}
	for name, s := range map[string]string{
		"restore":                         RestoreScript(tg, "app-prod", &RestoreOptions{Snapshot: "20261025120000"}),
		"restore data":                    RestoreDataScript(tg, "app-prod", &RestoreOptions{Snapshot: "20261025120000"}),
		"restore, release snapshots":      RestoreScript(on, "app-prod", &RestoreOptions{Snapshot: "20261025120000"}),
		"restore data, release snapshots": RestoreDataScript(on, "app-prod", &RestoreOptions{Snapshot: "20261025120000"}),
	} {
		lock := strings.Index(s, `exec 6>"$base/`+SnapshotLockFile+`"`)
		check := strings.Index(s, quoteAll([]string{SnapshotStepFlag, "check-tars"}))
		if lock < 0 || check < 0 || lock > check {
			t.Errorf("%s: the snapshot lock (at %d) is not held before the snapshot's tars are read (at %d)", name, lock, check)
		}
		data := strings.Index(s, quoteAll([]string{SnapshotStepFlag, "restore-data"}))
		if data < 0 || lock < 0 {
			continue
		}
		for _, give := range []string{"exec 6>", "exec 6>&-"} {
			if i := strings.Index(s[lock+1:data], give); i >= 0 {
				t.Errorf("%s: the snapshot lock given up or reopened (%q at %d) before the data step (at %d)", name, give, lock+1+i, data)
				break
			}
		}
	}
}

// Whatever holds the snapshot lock but a take removes a take's holding
// file first (one a take killed outright left), so --status, which
// reads the file with the lock held as a take running, never says a
// snapshot is taken while a removal, an export or a restore holds it.
func TestSnapshotLockHolders(t *testing.T) {
	t.Parallel()
	tg := &Target{Name: "prod", Host: "h", Path: "app/prod", Mode: ModeImage}
	r := &RestoreOptions{Snapshot: "20261025120000"}
	clear := `rm -f "$base/` + SnapshotHoldingFile + `"`
	for name, s := range map[string]string{
		"remove":       SnapshotsRemoveScript(tg, "app-prod", []string{"20261025120000"}),
		"restore":      RestoreScript(tg, "app-prod", r),
		"restore data": RestoreDataScript(tg, "app-prod", r),
		"export":       SnapshotExportScript(tg, "20261025120000"),
		"import":       SnapshotImportScript(tg, "app-prod"),
		"destroy":      DestroyScript(tg, "app-prod"),
	} {
		lock := strings.Index(s, `exec 6>"$base/`+SnapshotLockFile+`"`)
		if lock < 0 || !strings.Contains(s[lock:], clear) {
			t.Errorf("%s: takes the snapshot lock (at %d) and leaves a take's holding file", name, lock)
		}
	}
	if s := SnapshotScript(tg, "app-prod", 3); strings.Contains(s, clear) {
		t.Error("a take removes its own holding file")
	}
}

// restoreFake is a devopsy for the scripts of a release, a rollback and a full restore of an
// environment app-prod whose app is built and whose mariadb:11 is pulled, each into
// fakeImageTools' store: a restore's release is made from $FAKE_SNAP_REL under the id 9, its
// data step exits $FAIL_RESTORE_DATA, and a settle writes the image the live release 2 runs app
// on into $FAKE_ROOT/settled-on. With $FAKE_CALLS, each call is a line there, where it runs
// (current, else its release's id) and its arguments.
var restoreFake = `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
id=$(pwd -P); id=${id%/code}; id=${id##*/}
case $PWD in */current) at=current ;; *) at=$id ;; esac
[ -z "${FAKE_CALLS:-}" ] || echo "$at: $*" >>"$FAKE_CALLS"
mkdir -p "$FAKE_ROOT/images"
case "$1 ${2:-}" in
  "--release-id "*) echo 9; exit 0 ;;
  "--snapshot-step make-release")
    cp -a "$FAKE_SNAP_REL" "$4" && rm -f "$4/` + FailedFile + `" && : >"$4/` + PendingFile + `"; exit ;;
  "--snapshot-step restore-data") exit "${FAIL_RESTORE_DATA:-0}" ;;
  # What the live release's file runs app on when a settle starts what is recorded.
  "--sync-services settle") cp "$FAKE_ROOT/images/app-prod-app:devopsy-app-prod-2" "$FAKE_ROOT/settled-on"; exit 0 ;;
esac
case "$*" in
  "-- config --format json"|"-- --profile * config --format json") printf '%s' '` + cfgJSON("app-prod-app", "mariadb:11") + `' ;;
  "-- --profile * pull --quiet --ignore-buildable") echo "$id" > "$FAKE_ROOT/images/mariadb:11" ;;
  "-- build --pull") ` + fakeFetchTag + `echo "$id" >"$FAKE_ROOT/images/${t:-app-prod-app}" ;;
esac
exit 0
`

// A full restore is a rollback's activation: its fetch builds the
// restored release's own images, moving the environment's build names
// (app-prod-app) to them before the switch. Its data step can still
// refuse or fail after that (a tar no service of the restored code has,
// a stop that fails, an extraction cut), and the release does not go
// live: the live release runs its own images by its bookmarks, which no
// fetch moves, so the next plain up, restart or --no-code restore runs
// its own build, never the snapshot's under its code.
func TestRestoreDataFailureUndoesImages(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), restoreFake)
	fakeImageTools(t, bin)
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild}
	base := filepath.Join(root, tg.Path)
	run := func(script string, env ...string) (string, error) {
		t.Helper()
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root, "FAKE_SNAP_REL=" + filepath.Join(base, "releases", "1")}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for _, id := range []string{"1", "2"} {
		write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		if out, err := run(ActivateScript(tg, id, false, "app-prod", Phases{Run: []string{"deploy"}}, nil)); err != nil {
			t.Fatalf("release %s (%v):\n%s", id, err, out)
		}
	}
	rel2 := filepath.Join(base, "releases", "2")
	if got := releaseRuns(root, rel2, "app", "app-prod-app"); got != "2" {
		t.Fatalf("app after release 2: %q", got)
	}
	// The snapshot, taken in release 1.
	write(t, filepath.Join(base, "snapshots", "20261025000000", SnapshotManifest), "format\t1\nkind\tmanual\nrelease\t1\n")
	out, err := run(RestoreScript(tg, "app-prod", &RestoreOptions{Snapshot: "20261025000000"}), "FAIL_RESTORE_DATA=1")
	if l, _ := os.Readlink(filepath.Join(base, "current")); err == nil || l != "releases/2/code" {
		t.Fatalf("a restore whose data step fails (%v), current %q:\n%s", err, l, out)
	}
	if got := releaseRuns(root, rel2, "app", "app-prod-app"); got != "2" {
		t.Errorf("after a restore that did not go live, the live release runs app on %q's image, not its own:\n%s", got, out)
	}

	// Its data step killed outright before its first write, with what it
	// stopped recorded: the settle that starts it again (killedSays) runs
	// the live release's own build, which its bookmark still holds.
	write(t, filepath.Join(base, SyncStateFile), "stop db release.1\n")
	out, err = run(RestoreScript(tg, "app-prod", &RestoreOptions{Snapshot: "20261025000000"}), "FAIL_RESTORE_DATA=137")
	if got := readFile(filepath.Join(root, "settled-on")); err == nil || strings.TrimSpace(got) != "2" {
		t.Errorf("a restore killed in its data step (%v) settled with app-prod-app on %q's image, not the live release 2's:\n%s", err, strings.TrimSpace(got), out)
	}
}

// A --no-code restore lets go of the sync and snapshot locks once its
// data is in, before the deployed run step, which may take minutes: an
// export of a snapshot, a removal or a take's first pass need not wait
// for it. Nothing it started meanwhile may keep them: the tail that
// follows its output to the session (followOutput) runs to the script's
// end.
func TestRestoreDataReleasesLocksForRunStep(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock")
	}
	if err := exec.Command("tail", "--version").Run(); err != nil {
		t.Skip("no GNU tail: followOutput does not tail")
	}
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
case "$*" in
  "--release-steps release run")
    for l in .devopsy-snapshot.lock .devopsy-sync.lock; do
      if flock -n "$FAKE_BASE/$l" true; then echo "$l free"; else echo "$l held"; fi >>"$FAKE_ROOT/locks"
    done ;;
esac
exit 0
`)
	if err := os.Chmod(filepath.Join(bin, "devopsy"), 0o755); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeImage}
	base := filepath.Join(root, tg.Path)
	write(t, filepath.Join(base, "releases", "1", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	if err := os.Symlink("releases/1/"+CodeDir, filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(base, "snapshots", "20261025000000", SnapshotManifest), "format\t1\nkind\tmanual\n")
	cmd := exec.Command("sh", "-c", RestoreDataScript(tg, "app-prod", &RestoreOptions{Snapshot: "20261025000000"}))
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root, "FAKE_BASE=" + base}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("restore (%v):\n%s", err, out)
	}
	if got := readFile(filepath.Join(root, "locks")); got != ".devopsy-snapshot.lock free\n.devopsy-sync.lock free\n" {
		t.Errorf("during the run step, after the script let them go:\n%s", got)
	}
}

// A release with release snapshots that waits for the sync or the
// snapshot lock in vain (an export or a take of another operator's past
// 10 minutes) fails through not_live, the release marked failed with
// what its hook starts, never left pending by a bare exit.
func TestReleaseSnapshotLockWaitFails(t *testing.T) {
	t.Parallel()
	on := &Target{Name: "prod", Host: "h", Path: "app/prod", Mode: ModeImage, SnapshotsRelease: SnapshotSetting{Enabled: true, Keep: 1}}
	path := fakeDevopsy(t)
	bin := strings.SplitN(strings.TrimPrefix(path, "PATH="), ":", 2)[0]
	for _, busy := range []string{"5", "6"} {
		// flock: only the lock on fd busy never comes.
		if err := testfile.Write(filepath.Join(bin, "flock"), []byte("#!/bin/sh\nfor a; do last=$a; done\n[ \"$last\" != "+busy+" ]\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		rel := filepath.Join(dir, "releases", "2")
		if err := os.MkdirAll(rel, 0o755); err != nil {
			t.Fatal(err)
		}
		script := "set -eu\nroot=" + Quote(dir) + " base=" + Quote(dir) + " rel=" + Quote(rel) + " id=2 prev=releases/1 keep=5 max_keep=5\n" + activityHelpers(activity.KindRelease, "app/prod") + NotLive + releaseSnapshotSetup(on, "app-prod", false) + "echo went on\n"
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{path}
		out, err := cmd.CombinedOutput()
		if code := cmd.ProcessState.ExitCode(); err == nil || code != 75 || !fileExists(filepath.Join(rel, FailedFile)) || strings.Contains(string(out), "went on") {
			t.Errorf("fd %s never free: exit %d, failed %v:\n%s", busy, code, fileExists(filepath.Join(rel, FailedFile)), out)
		}
	}
}

// With release snapshots on, a release and a restore (full or
// --no-code) take one of the data they replace, never a rollback, and
// need a server with release snapshots (release-snapshots), which
// nothing without them does.
func TestReleaseSnapshotScripts(t *testing.T) {
	t.Parallel()
	on := &Target{Name: "prod", Host: "h", Path: "app/prod", Mode: ModeImage, SnapshotsRelease: SnapshotSetting{Enabled: true, Keep: 1}}
	off := &Target{Name: "prod", Host: "h", Path: "app/prod", Mode: ModeImage}
	phases := Phases{Run: []string{"deploy"}}
	r := &RestoreOptions{Snapshot: "20261025120000"}
	for name, s := range map[string]string{
		"release":   ActivateScript(on, "20261025120000", false, "app-prod", phases, nil),
		"restore":   RestoreScript(on, "app-prod", r),
		"--no-code": RestoreDataScript(on, "app-prod", r),
	} {
		if !slices.Contains(Needs(s), ReleaseSnapshotsFeature) {
			t.Errorf("%s with release snapshots needs %v", name, Needs(s))
		}
	}
	for name, s := range map[string]string{
		"off":           ActivateScript(off, "20261025120000", false, "app-prod", phases, nil),
		"rollback":      ActivateScript(on, "", true, "app-prod", Phases{}, nil),
		"restore off":   RestoreScript(off, "app-prod", r),
		"--no-code off": RestoreDataScript(off, "app-prod", r),
	} {
		// Its feature they may need all the same: what came with it (the
		// mounts check's words after restored) is under its name.
		if strings.Contains(s, "release-check") || strings.Contains(s, "release-stopped") {
			t.Errorf("%s takes a release snapshot", name)
		}
	}
}

// A sync's done line completes it, over any mark; a copy without one is
// partial.
func TestSyncDecisionRestoreMark(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		mark, done, want string
	}{
		{"", DoneLine("7.1"), "go"},
		{IncompleteImport, DoneLine("7.1"), "go"},
		{IncompleteRestore, DoneLine("7.1"), "go"},
		{IncompleteRestore, "", "partial"},
	} {
		dir := t.TempDir()
		taken, incomplete := filepath.Join(dir, "taken"), filepath.Join(dir, "incomplete")
		if err := os.WriteFile(taken, []byte("writer db 1 up\n"+c.done), 0o644); err != nil {
			t.Fatal(err)
		}
		if c.mark != "" {
			if err := os.WriteFile(incomplete, []byte(IncompleteLine("2026-10-26 00:00:00", "20261026000000", c.mark, "why", "")), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		out, err := exec.Command("sh", "-c", "sync_id=7.1; reply=go\n"+syncDecision(Quote(taken), Quote(incomplete))+"echo \"$sync_word\"").CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != c.want {
			t.Errorf("mark %q, %q: %s (%v), want %s", c.mark, c.done, out, err, c.want)
		}
	}

	// The partial copy over the restore's mark leaves the mark a
	// restore's: its data is as partial as the restore left it, and only
	// a restore or a sync writing every service of the snapshot clears
	// it. Written over as a sync's copy mark, the next sync's done line
	// would clear it, whatever it copied.
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, SyncTakenFile), []byte("writer db 1 up\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(base, SyncIncompleteFile)
	if err := os.WriteFile(mark, []byte(IncompleteLine("2026-10-26 00:00:00", "20261026000000", IncompleteRestore, "why", "")), 0o644); err != nil {
		t.Fatal(err)
	}
	block := syncBlock("app-dev", "the sync fails", false)
	i := strings.Index(block, "*.partial)")
	j := strings.Index(block[i:], ";;")
	if i < 0 || j < 0 {
		t.Fatalf("no *.partial) branch in syncBlock:\n%s", block)
	}
	script := "base=" + Quote(base) + "\n" + readMark + "sync_id=7.1; reply=go\n" + syncDecision(`"$base/`+SyncTakenFile+`"`, `"$base/`+SyncIncompleteFile+`"`) + "case \"$reply.$sync_word\" in\n" + block[i:i+j] + ";;\nesac\n"
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{fakeDevopsy(t), SyncFromTargetEnv + "=vm1:prod"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the partial branch: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(mark)
	if m := ParseMark(string(data)); !m.IsRestore() || m.From != "20261026000000" {
		t.Errorf("a cut copy over a restore's mark wrote it over: %q\n%s", data, out)
	}
}

// Each kind of activation runs its own checks before its images, in one order: a release, a
// rollback and a full restore each make exactly the calls of their column below, in the release
// they make current, between their remote before step and their fetch. A check a kind loses, or
// one it gains, changes what refuses it before anything live changes: a restore without
// --check-names would share a network another project owns here, and a rollback with
// --prepare-release would be refused for its role exactly when it is needed.
func TestActivationChecksByKind(t *testing.T) {
	t.Parallel()
	rows := []struct{ check, release, rollback, restore string }{
		{"its role and imports", "--prepare-release", "", "--prepare-release"},
		{"its prepare steps", "warm", "--release-steps rollback prepare", "--release-steps restart prepare"},
		{"its variables", "--missing-vars", "--missing-vars", "--missing-vars"},
		{"its names", "--check-names $base", "", "--check-names $base"},
		{"its mounts", "--check-mounts", "--check-mounts restored", "--check-mounts restored $snap"},
		{"its snapshot's tars", "", "", "--snapshot-step check-tars $snap"},
		{"what it would start", "--check-start", "--check-start", "--check-start"},
	}
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), restoreFake)
	fakeImageTools(t, bin)
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild}
	base := filepath.Join(root, tg.Path)
	const snapshot = "20261025000000"
	snap := filepath.Join(base, "snapshots", snapshot)
	runs := 0
	// run runs script and gives the calls it made, one a line, the paths by their names.
	run := func(what, script string) []string {
		t.Helper()
		runs++
		calls := filepath.Join(root, "calls."+strconv.Itoa(runs))
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root, "FAKE_SNAP_REL=" + filepath.Join(base, "releases", "1"), "FAKE_CALLS=" + calls}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s (%v):\n%s", what, err, out)
		}
		return strings.Split(strings.TrimSpace(strings.NewReplacer(snap, "$snap", base, "$base").Replace(readFile(calls))), "\n")
	}
	// checks runs script and gives the calls it made in release id between its before step,
	// whose call starts with before, and its fetch, which starts by listing its images
	// (compose's config), and fails on one made anywhere else.
	checks := func(what, script, before, id string) []string {
		t.Helper()
		lines := run(what, script)
		from := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "current: "+before) })
		if from < 0 {
			t.Fatalf("%s: no before step (%q) among its calls:\n%s", what, before, strings.Join(lines, "\n"))
		}
		var got []string
		for _, l := range lines[from+1:] {
			at, call, _ := strings.Cut(l, ": ")
			if strings.HasPrefix(call, "-- ") {
				break
			}
			if at != id {
				t.Errorf("%s: %q runs in %s, not in release %s, the one it makes current", what, call, at, id)
			}
			got = append(got, call)
		}
		return got
	}
	want := func(column func(i int) string) []string {
		var w []string
		for i := range rows {
			if c := column(i); c != "" {
				w = append(w, c)
			}
		}
		return w
	}
	same := func(what string, got, want []string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s ran, before its images:\n  %s\nnot:\n  %s", what, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
		}
	}
	// A role label, so --prepare-release runs where its kind asks it (PrepareScript).
	compose := "services:\n  proxy:\n    labels:\n      devopsy.role: proxy\n"
	p := Phases{Before: [][]string{{"hold"}}, Prepare: [][]string{{"warm"}}, Run: []string{"deploy"}}
	// The first release has nothing current to run its before step in: the second is the one read.
	write(t, filepath.Join(base, "releases", "1", CodeDir, ".devopsy", "compose.yaml"), compose)
	run("release 1", ActivateScript(tg, "1", false, "app-prod", p, nil))
	write(t, filepath.Join(base, "releases", "2", CodeDir, ".devopsy", "compose.yaml"), compose)
	same("a release", checks("release 2", ActivateScript(tg, "2", false, "app-prod", p, nil), "hold", "2"),
		want(func(i int) string { return rows[i].release }))
	same("a rollback", checks("the rollback to 1", ActivateScript(tg, "", true, "app-prod", Phases{}, nil), "--release-steps rollback before", "1"),
		want(func(i int) string { return rows[i].rollback }))
	// The snapshot, taken in release 1, restored as release 9 (restoreFake).
	write(t, filepath.Join(snap, SnapshotManifest), "format\t1\nkind\tmanual\nrelease\t1\n")
	same("a full restore", checks("the restore", RestoreScript(tg, "app-prod", &RestoreOptions{Snapshot: snapshot}), "--release-steps restart before", "9"),
		want(func(i int) string { return rows[i].restore }))
}
