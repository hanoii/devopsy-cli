package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// A reload runs, under the release lock and in the current release,
// devopsy's own up of what the release fetched, never the run step; the
// release's reload: once it has one (the checkout's alone is not what
// runs); its log goes to the release's. The owners follow a label a
// variable changed. A variable that gives a service another image, a
// marked environment and a required variable unset refuse it, nothing
// started and nothing of the reload left.
func TestReload(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	rel := filepath.Join(base, s.current("prod"))
	targetEnv := readString(filepath.Join(rel, remote.TargetEnvFile))

	s.labels("FAKE_APP_OWNER=20002:20002")
	out, code := s.run(nil, "@prod", "--reload")
	docker, _ := s.logs()
	locked := readString(s.log + ".locked")
	if code != 0 || strings.Contains(out, "deploy in") || !strings.Contains(out, "giving mnt/storage to 20002:20002") || !strings.Contains(locked, "shop-prod compose up -d --wait --no-build --pull never") {
		t.Fatalf("reload (%d):\n%s\ndocker:\n%s\nlocked:\n%s", code, out, docker, locked)
	}
	if got := readString(filepath.Join(rel, remote.TargetEnvFile)); got != targetEnv || fileExists(filepath.Join(rel, remote.TargetReloadFile)) {
		t.Errorf("devopsy-target.env after a reload with nothing to import:\n%s", got)
	}
	if log, _ := s.run(nil, "@prod", "--log"); !strings.Contains(log, "reloading @prod") || !strings.Contains(log, "running 'devopsy -- up -d --wait --no-build --pull never' (reload)") {
		t.Errorf("--log:\n%s", log)
	}
	s.labels("")

	// The checkout's reload: is not the release's.
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(readString(filepath.Join(s.dot, "config.yaml")), "  release: deploy\n", "  release: deploy\n  reload: deploy\n", 1), 0o644)
	if out, code := s.run(nil, "@prod", "--reload"); code != 0 || strings.Contains(out, "deploy in") {
		t.Errorf("a reload: only in the checkout ran (%d):\n%s", code, out)
	}
	s.releaseProd(nil)
	if out, code := s.run(nil, "@prod", "--reload"); code != 0 || !strings.Contains(out, "deploy in shop-prod") {
		t.Errorf("the release's reload: did not run (%d):\n%s", code, out)
	}
	s.logs()

	refused := func(what string, want ...string) {
		t.Helper()
		out, code := s.run(nil, "@prod", "--reload")
		docker, _ := s.logs()
		if code == 0 || !strings.Contains(out, "nothing reloaded") || strings.Contains(out, "deploy in") || strings.Contains(docker, " up ") || fileExists(filepath.Join(base, s.current("prod"), remote.TargetReloadFile)) {
			t.Errorf("%s (%d):\n%s\ndocker:\n%s", what, code, out, docker)
		}
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("%s: no %q in:\n%s", what, w, out)
			}
		}
	}
	s.labels("FAKE_DB_IMAGE=mariadb:12")
	refused("another image", "db's image is mariadb:12 now, the release fetched shop-prod-db", "$ devopsy @prod --release")
	s.labels("")

	write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-10-27 10:00:00", "db", remote.IncompleteImport, "cut", ""), 0o644)
	refused("a marked environment", "the import of db into @prod did not complete")
	os.Remove(filepath.Join(base, remote.SyncIncompleteFile))

	write(t, filepath.Join(base, s.current("prod"), remote.CodeDir, ".devopsy", "compose.yaml"), "services:\n  app:\n    image: x\n    environment: [\"KEY=${REQUIRED:?}\"]\n  db:\n    image: y\n", 0o644)
	refused("a required variable unset", "REQUIRED")

	os.Remove(filepath.Join(base, "current"))
	if out, code := s.run(nil, "@prod", "--reload"); code == 0 || !strings.Contains(out, "has no current release: nothing to reload") {
		t.Errorf("no current release (%d):\n%s", code, out)
	}
}

// In build mode, a variable that changes a build argument refuses a
// reload, naming it: the image runs what the release built it with.
func TestReloadBuildArgument(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  release: deploy\nenvironments:\n  prod: {}\n", 0o644)
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-qm", "x"}} {
		testfile.Git(t, s.project, args...)
	}
	s.labels("FAKE_APP_BUILD=1")
	s.releaseProd(nil)
	if out, code := s.run(nil, "@prod", "--reload"); code != 0 {
		t.Fatalf("an unchanged build (%d):\n%s", code, out)
	}
	s.logs()
	// A value of letters: digits also show in a release id, by its time.
	s.labels("FAKE_APP_BUILD=1\nFAKE_APP_UID=other-uid")
	out, code := s.run(nil, "@prod", "--reload")
	if docker, _ := s.logs(); code == 0 || !strings.Contains(out, "app's build changed since the release built its image: APP_UID") || strings.Contains(out, "other-uid") || strings.Contains(docker, " up ") {
		t.Errorf("APP_UID changed (%d):\n%s\ndocker:\n%s", code, out, docker)
	}
}

// A session gone silent during a reload's checks ends it, nothing done:
// the watcher's signal (Linux, where the script leads a group) or the
// operator's quiet time.
func TestReloadSessionGone(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	start := time.Now()
	out, code := s.run([]string{remote.HeartbeatEveryEnv + "=1", "FAKE_SILENT=1"}, "@prod", "--reload")
	if docker, _ := s.logs(); code == 0 || strings.Contains(docker, " up ") || !strings.Contains(out, "interrupted: nothing reloaded") && !strings.Contains(out, "lost before the reload's checks passed, or its devopsy on the server was killed: nothing changed there") {
		t.Errorf("a silent session's reload (%d) in %s:\n%s\ndocker:\n%s", code, time.Since(start), out, docker)
	}
}

// --reload without a target runs defaults:' reload step in place, else
// devopsy's own up, once compose's required variables are set.
func TestLocalReload(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, ".devopsy")
	write(t, filepath.Join(dir, "compose.yaml"), "services: {app: {image: x}}\n", 0o644)
	write(t, filepath.Join(dir, "config.yaml"), "project: app\ndefaults: {release: deploy}\nenvironments: {prod: {}}\n", 0o644)
	write(t, filepath.Join(dir, "commands", "deploy"), "#!/bin/sh\n## Description: d\necho DEPLOYED\n", 0o755)
	write(t, filepath.Join(dir, "commands", "apply"), "#!/bin/sh\n## Description: a\necho APPLIED in $PWD\n", 0o755)
	out, code := runDevopsy(t, tmp, nil, "--reload")
	if code != 0 || strings.Contains(out, "DEPLOYED") || !strings.Contains(out, "[up][-d][--wait][--no-build][--pull][never]") {
		t.Errorf("--reload without a step (%d):\n%s", code, out)
	}
	write(t, filepath.Join(dir, "config.yaml"), "project: app\ndefaults: {release: deploy, reload: apply}\nenvironments: {prod: {}}\n", 0o644)
	if out, code := runDevopsy(t, tmp, nil, "--reload"); code != 0 || !strings.Contains(out, "APPLIED in "+tmp) {
		t.Errorf("--reload with a step (%d):\n%s", code, out)
	}
	write(t, filepath.Join(dir, "compose.yaml"), "services: {app: {image: \"x:${TAG:?}\"}}\n", 0o644)
	if out, code := runDevopsy(t, tmp, nil, "--reload"); code == 0 || strings.Contains(out, "APPLIED") || !strings.Contains(out, "TAG") {
		t.Errorf("--reload with a required variable unset (%d):\n%s", code, out)
	}
}

// A sync reruns the child's run step on its images: a variable that now
// needs another image refuses it before anything stops, the parent's
// inherited ones included (the pending file the sync reads).
func TestSyncChecksImages(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(readString(filepath.Join(s.dot, "config.yaml")), "  prod: {}\n", "  prod: {inherit: [FAKE_DB_IMAGE]}\n", 1), 0o644)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	s.logs()
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "FAKE_DB_IMAGE=mariadb:12\n", 0o644)
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(out, "db's image is mariadb:12 now") || !strings.Contains(out, "nothing changed") || strings.Contains(docker, " stop ") || strings.Contains(out, "deploy in") {
		t.Errorf("a sync whose inherited variable needs another image (%d):\n%s\ndocker:\n%s", code, out, docker)
	}
}

// A --no-code restore reruns the run step on the current release's
// images: with --with-env, under the snapshot's variables, refused before
// anything stops when they need another image; without, the current
// ones, which do not.
func TestRestoreNoCodeChecksImages(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	shared := filepath.Join(s.root, "shop", "prod", "shared", ".env")
	write(t, shared, "FAKE_DB_IMAGE=mariadb:12\n", 0o600)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	write(t, shared, "", 0o600)
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--no-code", "--with-env", "--yes")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(out, "db's image is mariadb:12 now") || !strings.Contains(out, "nothing restored") || strings.Contains(docker, " stop ") || readString(shared) != "" {
		t.Errorf("--with-env needing another image (%d):\n%s\ndocker:\n%s", code, out, docker)
	}
	if out, code := s.run(nil, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes"); code != 0 || !strings.Contains(out, "deploy in shop-prod") {
		t.Errorf("without --with-env (%d):\n%s", code, out)
	}
}

// --vars set and unset say what applies the change, under a first line naming the
// change and its scope, never the file, and what it did to each key (a set of the value
// it had, an unset of a key not there, changed nothing): a reload, a release when the variables now need
// another image, or nothing until compose's required variables are set, refusing none.
// A variable missing after the change gets one fix, by what made it go: a required one
// the change unset, set again; one the env capability says it needs a key for, that key,
// again when the change unset it, never the computed one by hand; compose's own words
// carried.
// The instance's and the project's files reach several environments: each one with a
// current release is checked under its own lock, taken without waiting (one held is said
// not checked), environments with the same outcome on one detail, the fix at that level.
func TestVarsApply(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	vars := func(extra []string, args ...string) string {
		t.Helper()
		out, code := s.run(extra, args...)
		if code != 0 {
			t.Fatalf("%v (%d):\n%s", args, code, out)
		}
		return out
	}
	if out := vars([]string{"SITE_NAME=shop"}, "@prod", "--vars", "set", "SITE_NAME"); !strings.Contains(out, "devopsy: SITE_NAME saved on @prod\n") || !strings.Contains(out, "to apply it now:\ndevopsy: | $ devopsy @prod --reload") || strings.Contains(out, s.root) {
		t.Errorf("a plain value:\n%s", out)
	}
	// A value it already had: nothing changed, so nothing applies it (the head has no
	// detail nor hint past where the value came from).
	head := "devopsy: SITE_NAME already had that value on @prod, so nothing changed\ndevopsy: | the value from an environment variable\n"
	if out := vars([]string{"SITE_NAME=shop"}, "@prod", "--vars", "set", "SITE_NAME"); !strings.HasPrefix(out, head) || strings.HasPrefix(out[len(head):], "devopsy: | ") {
		t.Errorf("a value it already had:\n%s", out)
	}
	if out := vars([]string{"FAKE_DB_IMAGE=mariadb:12"}, "@prod", "--vars", "set", "FAKE_DB_IMAGE"); !strings.Contains(out, "db's image is mariadb:12 now") || !strings.Contains(out, "$ devopsy @prod --release") || strings.Contains(out, "--reload") {
		t.Errorf("an image's name:\n%s", out)
	}
	vars(nil, "@prod", "--vars", "unset", "FAKE_DB_IMAGE")
	code := filepath.Join(s.root, "shop", "prod", s.current("prod"), remote.CodeDir, ".devopsy")
	write(t, filepath.Join(code, "compose.yaml"), "services:\n  app:\n    image: x\n    environment: [\"KEY=${REQUIRED:?}\", \"AUTH=${AU:?set A, or run secrets}\"]\n  db:\n    image: y\n", 0o644)
	write(t, filepath.Join(code, "capabilities", "env", "compute"), "#!/bin/sh\nif [ -n \"${A:-}\" ]; then echo \"AU=u-$A\"; else echo '# needs: AU A'; fi\n", 0o755)
	vars([]string{"REQUIRED=1", "A=1"}, "@prod", "--vars", "set", "REQUIRED", "A")
	if out := vars(nil, "@prod", "--vars", "unset", "REQUIRED"); !strings.Contains(out, "warning: REQUIRED removed from @prod, so its next reload or release will fail\ndevopsy: | compose needs REQUIRED\n") || !strings.Contains(out, "set REQUIRED again:\ndevopsy: | $ devopsy @prod --vars set REQUIRED\n") {
		t.Errorf("a required variable unset:\n%s", out)
	}
	vars([]string{"REQUIRED=1"}, "@prod", "--vars", "set", "REQUIRED")
	out := vars(nil, "@prod", "--vars", "unset", "A")
	if !strings.Contains(out, "warning: A removed from @prod, so its next reload or release will fail\ndevopsy: | compose needs AU, which the project's env capability computes from A, not set\n") ||
		!strings.Contains(out, "required variable AU is missing a value: set A, or run secrets") ||
		!strings.Contains(out, "set A again:\ndevopsy: | $ devopsy @prod --vars set A\n") || strings.Contains(out, "--vars set AU") {
		t.Errorf("a key the env capability computed from unset:\n%s", out)
	}
	// The same unset again changed nothing, and says so: what fails failed before, and
	// its fix still sets what the capability needs, never what it computes.
	// A key typed twice is one.
	if out := vars(nil, "@prod", "--vars", "unset", "A", "A"); !strings.Contains(out, "warning: A was not set on @prod, so nothing changed, but its next reload or release will still fail, as before\ndevopsy: | compose needs AU, which the project's env capability computes from A, not set\n") ||
		!strings.HasSuffix(out, "devopsy: | to fix it:\ndevopsy: | set A:\ndevopsy: | $ devopsy @prod --vars set A\n") {
		t.Errorf("an unset of a key not set:\n%s", out)
	}
	vars([]string{"A=1"}, "@prod", "--vars", "set", "A")

	// The project's file: prod and dev, each checked.
	vars(nil, "@dev", "--release")
	if out := vars([]string{"X=1"}, "@prod", "--vars-project", "set", "X"); !strings.Contains(out, "devopsy: X saved in project shop on devopsy@one\ndevopsy: | the value from an environment variable\ndevopsy: | dev and prod: running containers keep their old values until a reload recreates them\n") {
		t.Errorf("the project's file:\n%s", out)
	}
	// dev's lock held (the loop's first try fails): not checked, never waited for.
	s.fake("flock", "#!/bin/sh\nif [ \"$*\" = '-n 7' ] && [ ! -e \""+filepath.Join(filepath.Dir(s.root), "tried")+"\" ]; then : > \""+filepath.Join(filepath.Dir(s.root), "tried")+"\"; exit 1; fi\nexit 0\n")
	if out := vars(nil, "@prod", "--vars-project", "unset", "X"); !strings.Contains(out, "devopsy: | dev: not checked, its lock is held now\ndevopsy: | prod: running containers keep their old values until a reload recreates them\n") {
		t.Errorf("an environment busy:\n%s", out)
	}
	// A key prod's capability computed from, unset in the project's file: its fix there.
	vars([]string{"A=1"}, "@prod", "--vars-project", "set", "A")
	vars(nil, "@prod", "--vars", "unset", "A")
	out = vars(nil, "@prod", "--vars-project", "unset", "A")
	if !strings.Contains(out, "warning: A removed from project shop on devopsy@one, so prod's next reload or release will fail\n") ||
		!strings.Contains(out, "devopsy: | dev: running containers keep their old values until a reload recreates them\ndevopsy: | prod: compose needs AU, which the project's env capability computes from A, not set\n") ||
		!strings.Contains(out, "set A again:\ndevopsy: | $ devopsy @prod --vars-project set A\n") {
		t.Errorf("a project's key prod's capability computed from:\n%s", out)
	}
}

// A release refuses, before its upload, a reload: step naming a command
// that only runs on the operator's machine: the server runs it, past a
// reload's checks.
func TestReloadStepScope(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "commands", "here"), "#!/bin/sh\n## Description: local only\n## Run: local\necho here\n", 0o755)
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(readString(filepath.Join(s.dot, "config.yaml")), "  release: deploy\n", "  release: deploy\n  reload: here\n", 1), 0o644)
	out, code := s.run(nil, "@prod", "--release")
	if code == 0 || !strings.Contains(out, "a remote step") || s.current("prod") != "" {
		t.Errorf("a release with a local-only reload: step (%d):\n%s", code, out)
	}
}

// A release refuses, before its upload, a step whose word is neither a project command nor a
// compose command (a typo in its run step), naming the nearest and where the step is: past
// the upload, it would switch current, fail, and restart the previous release. The word is the
// one past devopsy's global words, as the server's devopsy reads them (cli.GlobalWord).
func TestReleaseStepWordTypo(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	config := readString(filepath.Join(s.dot, "config.yaml"))
	for step, want := range map[string][]string{
		"  release: depoly\n":                        {"error: the run step depoly: not a project command (deploy, show, slow) or a docker compose command (did you mean deploy?)\n", "| prod's release:, from defaults in " + filepath.Join(s.dot, "config.yaml") + "\n"},
		"  release: {prepare: [upp], run: deploy}\n": {"error: a prepare step upp: not a project command (deploy, show, slow) or a docker compose command (did you mean up?)\n", "| prod's release:, from defaults in "},
		"  release: deploy\n  reload: nosuch\n":      {"error: the reload step nosuch: not a project command (deploy, show, slow) or a docker compose command\n", "| prod's reload:, from defaults in "},
		"  release: {prepare: [\"-v --ssh-option ForwardAgent=yes upp\"], run: deploy}\n": {"error: a prepare step upp: not a project command (deploy, show, slow) or a docker compose command (did you mean up?)\n", "| prod's release:, from defaults in "},
	} {
		write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(config, "  release: deploy\n", step, 1), 0o644)
		out, code := s.run(nil, "@prod", "--release")
		_, ssh := s.logs()
		if code != 1 || !strings.Contains(out, want[0]) || !strings.Contains(out, want[1]) || ssh != "" {
			t.Errorf("a release with %q (%d), want %q and no connection:\n%s\nssh:\n%s", step, code, want, out, ssh)
		}
	}
	// A compose command passes, as a project command does.
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(config, "  release: deploy\n", "  release: {prepare: [pull], run: deploy}\n", 1), 0o644)
	if out, code := s.run(nil, "@prod", "--release"); code != 0 {
		t.Errorf("a release with a compose command as a step (%d):\n%s", code, out)
	}
}

// A release cut off past its switch (its run step may not have run) is
// no release to reload: an up alone would start its code without it. The
// reload refuses, in --status' words (Activating.Cut), naming what
// finishes it by the kind of activation cut: a failed run step's restart
// of current too, and a kind this devopsy does not know as a release.
func TestReloadCut(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	id := strings.TrimPrefix(s.current("prod"), "releases/")
	for line, want := range map[string][]string{
		id + "\trelease\t\t\n":               {"release " + id + " was cut off past its switch", "release it again:\ndevopsy: | $ devopsy @prod --release\n"},
		id + "\trollback\t\t\n":              {"the rollback to " + id + " was cut off past its switch", "finish it:\ndevopsy: | $ devopsy @prod --rollback\n"},
		id + "\trestart\t29990101000000\t\n": {"the restart of " + id + " after 29990101000000 failed was cut off", "release it again:\ndevopsy: | $ devopsy @prod --release\n"},
		id + "\trestore\t\t20261027000000\n": {"the restore of snapshot 20261027000000 as " + id + " was cut off past its switch", "run it again:\ndevopsy: | $ devopsy @prod --snapshots restore 20261027000000\n"},
		id + "\trehearsal\t\t\n":             {"release " + id + " was cut off past its switch", "release it again:\ndevopsy: | $ devopsy @prod --release\n"},
		// A sync's holder cut in its run step, its parent the mark's third field.
		id + "\tsync\tvm1:prod\t\n":  {"the sync from vm1:prod was cut off past its copy", "to replace the data with the parent's, sync it again:\ndevopsy: |    $ devopsy @prod --sync\n"},
		id + "\treset\tvm1:prod\t\n": {"the reset from vm1:prod was cut off past its copy", "to replace the data with the parent's, sync it again:\ndevopsy: |    $ devopsy @prod --sync\n"},
	} {
		write(t, filepath.Join(base, remote.ActivatingFile), line, 0o644)
		out, code := s.run(nil, "@prod", "--reload")
		docker, _ := s.logs()
		if code == 0 || !strings.Contains(out, want[0]) || !strings.Contains(out, want[1]) || !strings.Contains(out, "nothing reloaded") || strings.Contains(docker, " up ") {
			t.Errorf("a cut %q (%d), want %q:\n%s\ndocker:\n%s", line, code, want, out, docker)
		}
	}
}

// devopsy --reload typed in a release on a server runs that release's
// environment's reload: step, as --destroy there runs its destroy:, never
// defaults:' alone.
func TestLocalReloadInRelease(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rel := filepath.Join(tmp, "app", "prod", "releases", "20261027000000")
	dir := filepath.Join(rel, remote.CodeDir, ".devopsy")
	write(t, filepath.Join(dir, "compose.yaml"), "services: {app: {image: x}}\n", 0o644)
	write(t, filepath.Join(dir, "config.yaml"), "project: app\ndefaults: {release: deploy, reload: general}\nenvironments:\n  prod: {reload: apply}\n", 0o644)
	write(t, filepath.Join(dir, "commands", "apply"), "#!/bin/sh\n## Description: a\necho APPLIED\n", 0o755)
	write(t, filepath.Join(dir, "commands", "general"), "#!/bin/sh\n## Description: g\necho GENERAL\n", 0o755)
	write(t, filepath.Join(rel, remote.TargetEnvFile), "COMPOSE_PROJECT_NAME='app-prod'\nDEVOPSY_PROJECT='app'\nDEVOPSY_ENVIRONMENT='prod'\n", 0o644)
	if out, code := runDevopsy(t, filepath.Join(rel, remote.CodeDir), nil, "--reload"); code != 0 || !strings.Contains(out, "APPLIED") || strings.Contains(out, "GENERAL") {
		t.Errorf("--reload in a release (%d):\n%s", code, out)
	}
}

// --vars set's follow-up reads compose's required variables with the env
// capability run first, as --missing-vars does for a release and a reload:
// a variable the capability computes is not missing, and the hint names
// --reload, since the reload goes through.
func TestVarsHintComputedRequired(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "compose.yaml"), "services:\n  app:\n    image: x\n    environment: [\"URL=${SITE_URL:?computed by the env capability}\"]\n  db:\n    image: y\n", 0o644)
	write(t, filepath.Join(s.dot, "capabilities", "env", "compute"), "#!/bin/sh\necho SITE_URL=https://shop.example.com\n", 0o755)
	s.releaseProd(nil)

	out, code := s.run([]string{"SITE_NAME=shop"}, "@prod", "--vars", "set", "SITE_NAME")
	if code != 0 {
		t.Fatalf("--vars set (%d):\n%s", code, out)
	}
	reload, rcode := s.run(nil, "@prod", "--reload")
	if rcode != 0 {
		t.Fatalf("the reload the hint should name failed (%d):\n%s", rcode, reload)
	}
	if strings.Contains(out, "SITE_URL") || !strings.Contains(out, "--reload") {
		t.Errorf("--vars set says SITE_URL, which the env capability computes, is missing, though the reload goes through:\n%s", out)
	}
}

// --vars set on a plain directory, or on an environment with nothing
// released yet, names no --reload, which needs a current release and
// refuses there.
func TestVarsHintWithoutRelease(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	out, code := s.run([]string{"SITE_NAME=shop"}, "@solo", "--vars", "set", "SITE_NAME")
	if code != 0 {
		t.Fatalf("--vars set before a release (%d):\n%s", code, out)
	}
	reload, rcode := s.run(nil, "@solo", "--reload")
	if rcode == 0 {
		t.Fatalf("a reload before any release went through:\n%s", reload)
	}
	if strings.Contains(out, "--reload") {
		t.Errorf("before any release, --vars set names --reload, which refuses there (%q):\n%s", strings.TrimSpace(reload), out)
	}

	// A plain directory: nothing, as the plan says.
	plain := filepath.Join(s.root, "shop", "nosnap")
	if err := os.MkdirAll(filepath.Join(plain, ".devopsy"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(plain, ".devopsy", "compose.yaml"), "services:\n  app:\n    image: x\n", 0o644)
	out, code = s.run([]string{"SITE_NAME=shop"}, "@nosnap", "--vars", "set", "SITE_NAME")
	if code != 0 {
		t.Fatalf("--vars set on a plain directory (%d):\n%s", code, out)
	}
	if reload, rcode := s.run(nil, "@nosnap", "--reload"); rcode == 0 {
		t.Fatalf("a reload of a plain directory went through:\n%s", reload)
	}
	if strings.Contains(out, "--reload") {
		t.Errorf("a plain directory's --vars set names --reload, which refuses there:\n%s", out)
	}
}

// fakeRunningProxy makes the fake docker answer, for shop-prod's calls, a
// running proxy (cli.Running: docker ps, then inspect) exporting each
// NAME=value given, through the file the fake sources per compose project.
func fakeRunningProxy(s *syncSetup, exports ...string) {
	s.t.Helper()
	labels := `"com.docker.compose.project":"traefik-prod","devopsy.role":"proxy"`
	for _, e := range exports {
		k, v, _ := strings.Cut(e, "=")
		labels += `,"devopsy.export.` + k + `":"` + v + `"`
	}
	write(s.t, s.log+".shop-prod", `case "$*" in
  "ps -q --no-trunc") echo proxyid; exit 0 ;;
  "inspect --format {{.Id}} {{json .Config.Labels}} proxyid") echo 'proxyid {`+labels+`}'; exit 0 ;;
esac
`, 0o644)
}

// --vars unset of a variable the environment set over an import warns of
// nothing: its release imported nothing for it, but a reload reads the
// imports again and imports it, so the next reload goes through, and the
// follow-up offers that reload, said as info: its check's outcome, which a
// warning's words would not prove absent once reworded.
func TestVarsHintImportUnset(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "compose.yaml"), "services:\n  app:\n    image: x\n    labels: [devopsy.import.BASE=proxy/BASE_DOMAIN]\n    environment: [\"BASE=${BASE:?}\"]\n  db:\n    image: y\n", 0o644)
	fakeRunningProxy(s, "BASE_DOMAIN=vm1.example.com")
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "BASE=mine.example.com\n", 0o600)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--vars", "unset", "BASE")
	if code != 0 {
		t.Fatalf("--vars unset (%d):\n%s", code, out)
	}
	reload, rcode := s.run(nil, "@prod", "--reload")
	if rcode != 0 {
		t.Fatalf("the reload failed (%d):\n%s", rcode, reload)
	}
	rel := filepath.Join(s.root, "shop", "prod", s.current("prod"))
	if got := readString(filepath.Join(rel, "devopsy-target.env")); !strings.Contains(got, "BASE='vm1.example.com'") {
		t.Errorf("the reload did not import BASE:\n%s\n%s", got, reload)
	}
	if !strings.Contains(out, "devopsy: | $ devopsy @prod --reload\n") || strings.Contains(out, report.Head(report.WarnLevel)) {
		t.Errorf("--vars unset does not offer the reload that imports BASE and goes through, or warns:\n%s", out)
	}
}

// When the variable that needs another image is an inherited one (the
// parent's inherit:, the usual case: the images check reads the pending
// inherit file), the fix a sync's images check names must fix it: a plain
// "devopsy @<child> --release" fetches under the child's
// shared/inherit.env as it is and inherits nothing, so the next --sync
// would be refused again, in a loop, and a marked child refuses a plain
// release outright. What applies the parent's value is --release-sync, or
// --inherit then --release.
func TestSyncChecksImagesFix(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(readString(filepath.Join(s.dot, "config.yaml")), "  prod: {}\n", "  prod: {inherit: [FAKE_DB_IMAGE]}\n", 1), 0o644)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	s.logs()
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "FAKE_DB_IMAGE=mariadb:12\n", 0o644)
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	if code == 0 || !strings.Contains(out, "db's image is mariadb:12 now") {
		t.Fatalf("the sync (%d):\n%s", code, out)
	}
	fix := "$ devopsy @dev --release-sync"
	if !strings.Contains(out, fix) {
		t.Fatalf("the sync's fix is not %q:\n%s", fix, out)
	}
	s.logs()
	// The fix as named: a release that syncs, which inherits first.
	if out, code := s.run(nil, "@dev", "--release-sync", "--yes"); code != 0 {
		t.Fatalf("dev's release again (%d):\n%s", code, out)
	}
	s.logs()
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 || strings.Contains(out, "db's image is mariadb:12 now") {
		t.Errorf("the sync after the fix the check named (%d):\n%s", code, out)
	}
}

// A --no-code restore --with-env refused by the images check names a fix
// that fixes it: "devopsy @<target> --release" would not, since the check
// reads the snapshot's shared.env and a release fetches under the
// environment's own shared/.env, so the same restore would be refused
// again, in a loop. What applies the snapshot's variables is a full
// restore (its code, its images, --with-env), or the restore without
// --with-env.
func TestRestoreWithEnvRefusalFix(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	shared := filepath.Join(s.root, "shop", "prod", "shared", ".env")
	write(t, shared, "FAKE_DB_IMAGE=mariadb:11\n", 0o600)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	write(t, shared, "FAKE_DB_IMAGE=mariadb:12\n", 0o600)
	s.releaseProd(nil)
	restore := []string{"@prod", "--snapshots", "restore", m[1], "--no-code", "--with-env", "--yes"}
	out, code = s.run(nil, restore...)
	if code == 0 || !strings.Contains(out, "db's image is mariadb:11 now") {
		t.Fatalf("the restore (%d):\n%s", code, out)
	}
	fix := "$ devopsy @prod --snapshots restore " + m[1] + " --with-env"
	if !strings.Contains(out, fix+"\n") {
		t.Fatalf("the restore names another fix than %q:\n%s", fix, out)
	}
	s.logs()
	// The fix as named: the full restore, the snapshot's code, images and
	// variables together; the environment then reloads as it is.
	if out, code := s.run(nil, "@prod", "--snapshots", "restore", m[1], "--with-env", "--yes"); code != 0 {
		t.Fatalf("the restore the check named (%d):\n%s", code, out)
	}
	s.logs()
	if out, code := s.run(nil, "@prod", "--reload"); code != 0 || strings.Contains(out, "now, the release fetched") {
		t.Errorf("a reload after the fix it named is refused (%d):\n%s", code, out)
	}
}

// A full restore --with-env never goes live on variables that need another
// image than it fetched: its images are restored under the environment's
// shared/.env as it is, then its data step puts the snapshot's in place,
// and the run step would start the services on them (an up pulling the
// other name outside any release, held by no bookmark), leaving an
// environment its own --reload refuses at once.
func TestFullRestoreWithEnvChecksImages(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.labels("FAKE_DB=none")
	shared := filepath.Join(s.root, "shop", "prod", "shared", ".env")
	write(t, shared, "FAKE_DB_IMAGE=mariadb:11\n", 0o600)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	write(t, shared, "FAKE_DB_IMAGE=mariadb:12\n", 0o600)
	s.releaseProd(nil)
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--with-env", "--yes")
	docker, _ := s.logs()
	if code != 0 {
		// Refused before anything changed: what the fix does.
		if !strings.Contains(out, "mariadb:11") {
			t.Errorf("the full restore failed for another reason (%d):\n%s\n%s", code, out, docker)
		}
		return
	}
	if reload, rcode := s.run(nil, "@prod", "--reload"); rcode != 0 {
		t.Errorf("a full restore --with-env went live on variables that need another image than it fetched (its run step ran on them); its --reload refuses at once (%d):\n%s\nthe restore:\n%s\ndocker:\n%s", rcode, reload, out, docker)
	}
}

// On a marked environment (an import, a sync or a restore that did not
// complete), --vars set names no --reload, which refuses there before
// anything (markRefusal).
func TestVarsHintMarkedNoReload(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", remote.SyncIncompleteFile), remote.IncompleteLine("2026-10-27 10:00:00", "db", remote.IncompleteImport, "cut", ""), 0o644)
	out, code := s.run([]string{"SITE_NAME=shop"}, "@prod", "--vars", "set", "SITE_NAME")
	if code != 0 {
		t.Fatalf("--vars set (%d):\n%s", code, out)
	}
	reload, rcode := s.run(nil, "@prod", "--reload")
	if rcode == 0 || !strings.Contains(reload, "nothing reloaded") {
		t.Fatalf("the reload of a marked environment went through (%d):\n%s", rcode, reload)
	}
	if strings.Contains(out, "--reload") {
		t.Errorf("on a marked environment --vars set names --reload, which refuses there:\n%s\nthe reload:\n%s", out, reload)
	}
}

// A --no-code restore --with-env checks its images with the snapshot's
// shared.env standing in for the environment's .env (DotenvPendingEnv,
// read by devopsy alone), and compose reads the .env beside the compose
// file itself, .devopsy/.env, the environment's shared/.env as it is, for
// every variable devopsy's environment leaves unset (checked by hand with
// compose v5.5.0: `devopsy -- config` with DEVOPSY_INTERNAL_DOTENV_FILE
// naming an empty file still interpolates .devopsy/.env's values). A key
// the environment's file has and the snapshot's lacks must not pass the
// check on its current value: the restore then puts the snapshot's file in
// place and the run step starts the services without it, on another image
// than the release fetched. The fake reads that .env as compose does
// (FAKE_DOTENV).
func TestRestoreWithEnvComposeReadsDotenv(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.labels("FAKE_DOTENV=1")
	shared := filepath.Join(s.root, "shop", "prod", "shared", ".env")
	write(t, shared, "OTHER=1\n", 0o600)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	write(t, shared, "FAKE_DB_IMAGE=mariadb:12\n", 0o600)
	s.releaseProd(nil)
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--no-code", "--with-env", "--yes")
	docker, _ := s.logs()
	if readString(shared) != "OTHER=1\n" && code == 0 {
		t.Fatalf("the restore did not bring the snapshot's .env back (%d):\n%s", code, out)
	}
	if code == 0 || !strings.Contains(out, "the release fetched mariadb:12") {
		t.Errorf("a --no-code restore --with-env whose snapshot's .env lacks FAKE_DB_IMAGE (the release fetched mariadb:12 under it) went through (%d): the check read the environment's .env through compose:\n%s\ndocker:\n%s", code, out, docker)
	}
}

// --vars set, --vars unset and --inherit on a marked environment name the
// mark's way out (the import again, --resolved, --sync, --reset), which
// clears it, never --reload, which refuses there (markRefusal, before its
// checks); a release, the images check's fix, refuses there too
// (UploadScript).
func TestVarsHintMarkedWayOut(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(readString(filepath.Join(s.dot, "config.yaml")), "  prod: {}\n", "  prod: {inherit: [SITE_NAME]}\n", 1), 0o644)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	s.logs()
	for _, env := range []string{"prod", "dev"} {
		base := filepath.Join(s.root, "shop", env)
		write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-10-27 10:00:00", "db", remote.IncompleteImport, "cut", ""), 0o644)
	}
	reload, rcode := s.run(nil, "@prod", "--reload")
	if rcode == 0 || !strings.Contains(reload, "did not complete") {
		t.Fatalf("a marked environment's reload went through (%d):\n%s", rcode, reload)
	}
	out, code := s.run([]string{"SITE_NAME=shop"}, "@prod", "--vars", "set", "SITE_NAME")
	if code != 0 {
		t.Fatalf("--vars set (%d):\n%s", code, out)
	}
	if strings.Contains(out, "--reload") || !strings.Contains(out, "did not complete") {
		t.Errorf("--vars set on a marked environment names --reload, which refuses there, and not the mark's way out:\n%s", out)
	}
	out, code = s.run(nil, "@prod", "--vars", "unset", "SITE_NAME")
	if code != 0 {
		t.Fatalf("--vars unset (%d):\n%s", code, out)
	}
	if strings.Contains(out, "--reload") || !strings.Contains(out, "did not complete") {
		t.Errorf("--vars unset on a marked environment names --reload, which refuses there:\n%s", out)
	}
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "SITE_NAME=shop\n", 0o600)
	out, code = s.run(nil, "@dev", "--inherit")
	if code != 0 {
		t.Fatalf("--inherit (%d):\n%s", code, out)
	}
	if strings.Contains(out, "--reload") || !strings.Contains(out, "did not complete") || !strings.Contains(out, "devopsy: inherited into @dev\n") {
		t.Errorf("--inherit into a marked child names --reload, which refuses there, or names no scope:\n%s", out)
	}
}

// A reload of an environment never released (no directory on the server
// yet) says the holder's words before the lock, no current release,
// release it first, never "<path> is gone", the release lock's words for a
// directory removed while it waited.
func TestReloadNeverReleased(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	out, code := s.run(nil, "@solo", "--reload")
	if code == 0 {
		t.Fatalf("a reload of an environment never released went through:\n%s", out)
	}
	if strings.Contains(out, "is gone") || !strings.Contains(out, "no current release") {
		t.Errorf("a reload of an environment never released says it is gone:\n%s", out)
	}
}

// --vars set and --inherit on an environment whose activation was cut off
// past its switch (ActivatingFile, nothing holding the lock), or whose sync's holder was cut in
// its run step, say so, as the reload's refusal (cutRefusal) and --status do, never --reload,
// which refuses there.
func TestVarsHintCut(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(readString(filepath.Join(s.dot, "config.yaml")), "  prod: {}\n", "  prod: {inherit: [SITE_NAME]}\n", 1), 0o644)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	s.logs()
	for env, kind := range map[string]string{"prod": "release\t", "dev": "sync\tprod"} {
		base := filepath.Join(s.root, "shop", env)
		id := strings.TrimPrefix(s.current(env), "releases/")
		write(t, filepath.Join(base, remote.ActivatingFile), id+"\t"+kind+"\t\n", 0o644)
	}
	reload, rcode := s.run(nil, "@prod", "--reload")
	if rcode == 0 || !strings.Contains(reload, "cut off past its switch") {
		t.Fatalf("a cut release's reload went through (%d):\n%s", rcode, reload)
	}
	out, code := s.run([]string{"SITE_NAME=shop"}, "@prod", "--vars", "set", "SITE_NAME")
	if code != 0 {
		t.Fatalf("--vars set (%d):\n%s", code, out)
	}
	if strings.Contains(out, "--reload") {
		t.Errorf("--vars set on a cut release names --reload, which refuses there:\n%s", out)
	}
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "SITE_NAME=shop\n", 0o600)
	out, code = s.run(nil, "@dev", "--inherit")
	if code != 0 {
		t.Fatalf("--inherit (%d):\n%s", code, out)
	}
	if strings.Contains(out, "--reload") || !strings.Contains(out, "a release or a sync there was cut off before its run step ended: a reload applies the change") {
		t.Errorf("--inherit into a child whose holder was cut in its run step names --reload, which refuses there, or not the cut:\n%s", out)
	}
}

// devopsy --reload typed in a release on a server accepts a reload: step
// whose command runs only on a target (## Run: target), since that is
// where it is: the release's own --reload (--release-steps reload run)
// runs it, a release checks it as a remote step (checkStepScopes,
// cli.OnServer), and where a command runs is decided by the directory
// (cli.InRelease).
func TestLocalReloadInReleaseRunTarget(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rel := filepath.Join(tmp, "app", "prod", "releases", "20261027000000")
	dir := filepath.Join(rel, remote.CodeDir, ".devopsy")
	write(t, filepath.Join(dir, "compose.yaml"), "services: {app: {image: x}}\n", 0o644)
	write(t, filepath.Join(dir, "config.yaml"), "project: app\ndefaults: {release: deploy}\nenvironments:\n  prod: {reload: apply}\n", 0o644)
	write(t, filepath.Join(dir, "commands", "apply"), "#!/bin/sh\n## Description: a\n## Run: target\necho APPLIED\n", 0o755)
	write(t, filepath.Join(rel, remote.TargetEnvFile), "COMPOSE_PROJECT_NAME='app-prod'\nDEVOPSY_PROJECT='app'\nDEVOPSY_ENVIRONMENT='prod'\n", 0o644)
	if out, code := runDevopsy(t, filepath.Join(rel, remote.CodeDir), nil, "--reload"); code != 0 || !strings.Contains(out, "APPLIED") {
		t.Errorf("--reload in a release, its step a target's command (%d):\n%s", code, out)
	}
}

// A level's edit that changed nothing says, of its environments, only what fails (as
// before) and what was not checked: the others have nothing to apply. --inherit's
// outcome is unknown, so what fails ends "and", never "as before" nor "so", and its fix
// sets nothing "again".
//
// Not parallel: it sets report's default logger.
func TestUnchangedOrUnknownEditsSayWhatFails(t *testing.T) {
	old := report.Default()
	defer report.SetDefault(old)
	var said strings.Builder
	report.SetDefault(report.New(&said, false, 0))
	tg := &remote.Target{Name: "prod", Host: "vm1", Address: "vm1:prod", Path: "shop/prod"}
	level := &remote.Level{Name: "project", Dir: "shop", Link: "project.env"}
	missing := (&cli.Missing{Names: []string{"X"}}).Lines()
	sayApplied(tg, level, "X was not set in "+varsScope(tg, level)+", so nothing changed", nil, cli.Edit{File: "project.env", Known: true, Unchanged: true}, []remote.Applied{
		{Dir: "dev", Word: "0"},
		{Dir: "qa", Word: "busy"},
		{Dir: "prod", Word: "4", Lines: missing},
	})
	if got := said.String(); got != "devopsy: warning: X was not set in project shop on vm1, so nothing changed, but prod's next reload or release will still fail, as before\n"+
		"devopsy: | qa: not checked, its lock is held now\ndevopsy: | prod: compose needs X, which is not set\n"+
		"devopsy: | to fix it:\ndevopsy: | set X:\ndevopsy: | $ devopsy @vm1:prod --vars-project set X\n" {
		t.Errorf("a level's edit that changed nothing:\n%s", got)
	}
	said.Reset()
	sayApplied(tg, nil, "inherited into "+varsScope(tg, nil), nil, cli.Edit{File: ".env"}, []remote.Applied{{Word: "4", Lines: missing}})
	if got := said.String(); !strings.HasPrefix(got, "devopsy: warning: inherited into @vm1:prod, and its next reload or release will fail\n") || !strings.Contains(got, "set X:\n") {
		t.Errorf("--inherit:\n%s", got)
	}
}

// A level's fix offers each command once: a key two environments miss for different
// reasons (one has no other value, a file below sets it empty in the other) is one
// command, never "set X again, then set X again".
//
// Not parallel: it sets report's default logger.
func TestLevelFixOffersEachCommandOnce(t *testing.T) {
	old := report.Default()
	defer report.SetDefault(old)
	var said strings.Builder
	report.SetDefault(report.New(&said, false, 0))
	tg := &remote.Target{Name: "prod", Host: "vm1", Address: "vm1:prod", Path: "shop/prod"}
	level := &remote.Level{Name: "project", Dir: "shop", Link: "project.env"}
	edit := cli.Edit{File: "project.env", Known: true, Gone: map[string]bool{"X": true}}
	sayApplied(tg, level, "X removed from "+varsScope(tg, level), nil, edit, []remote.Applied{
		{Dir: "dev", Word: "4", Lines: (&cli.Missing{Names: []string{"X"}}).Lines()},
		{Dir: "prod", Word: "4", Lines: (&cli.Missing{Names: []string{"X"}, Empty: map[string]string{"X": remote.TargetEnvFile}}).Lines()},
	})
	cmd := "set X again:\ndevopsy: | $ devopsy @vm1:prod --vars-project set X\n"
	if got := said.String(); strings.Count(got, "--vars-project set X") != 1 || !strings.Contains(got, cmd) || !strings.Contains(got, ", so the next reload or release of dev and prod will fail") {
		t.Errorf("the fix repeats a command:\n%s", got)
	}
}

// A refusal of the checks before a start (startChecks: a sync's holder, a reload, a --no-code
// restore) ends on one error, the check's own, its outcome after it as info (saidOutcome), as
// not_live's "said" does before a release's switch.
func TestStartCheckRefusalsSayOneError(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(readString(filepath.Join(s.dot, "config.yaml")), "  prod: {}\n", "  prod: {inherit: [FAKE_DB_IMAGE]}\n", 1), 0o644)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	shared := filepath.Join(s.root, "shop", "prod", "shared", ".env")
	write(t, shared, "FAKE_DB_IMAGE=mariadb:12\n", 0o600)
	one := func(what, outcome string, args ...string) {
		t.Helper()
		out, code := s.run(nil, args...)
		if code == 0 || !strings.Contains(out, "db's image is mariadb:12 now") || !strings.Contains(out, outcome) {
			t.Fatalf("%s was not refused by its images' check (%d):\n%s", what, code, out)
		}
		if n := strings.Count(out, "devopsy: error: "); n != 1 {
			t.Errorf("%s refused by a check that said its own error ends on %d errors:\n%s", what, n, out)
		}
	}
	one("a sync", "nothing changed", "@dev", "--sync", "--yes")
	one("a reload", "nothing reloaded", "@prod", "--reload")
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	write(t, shared, "", 0o600)
	one("a --no-code restore", "nothing restored", "@prod", "--snapshots", "restore", m[1], "--no-code", "--with-env", "--yes")
}
