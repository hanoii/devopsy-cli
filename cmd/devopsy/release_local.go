package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// runLocalRelease is --release without a target: a release in place, in
// the local project. defaults:' release steps, the remote phases only
// (before and after steps are the operator's side of a deploy): prepare,
// --missing-vars, the images as build mode would get them on a server
// (a local image-mode project has no image of its own in a registry), then
// run. Nothing to switch or go back to: a failure stops there.
func runLocalRelease(cwd string, args []string) int {
	if len(args) > 0 {
		return usage(nil, cli.UsageError{Flag: "--release " + vocab.NoTarget, Word: args[0], Remedies: []report.Remedy{report.Fix("", "devopsy --release"), report.Fix("a target's, its address before --release")}})
	}
	projectDir, err := cli.FindProjectDir(cwd)
	if err != nil {
		return failErr(err)
	}
	c, err := remote.LoadConfig(projectDir)
	if err != nil {
		return failErr(err)
	}
	if c.Defaults == nil || c.Defaults.Release == nil {
		return failErr(report.Errorf([]string{
			"without a target, --release runs the release steps under defaults: in .devopsy/config.yaml, in place",
		}, "the project has no release steps under defaults:"),
			report.Fix("add them to .devopsy/config.yaml, like:\ndefaults:\n  release: {prepare: secrets, run: deploy}"),
			report.Fix("release to a target instead, its address before --release"))
	}
	steps := c.Defaults.Release
	// Every step runs here: a command that only runs on a target says so
	// before anything runs.
	for _, step := range append(append([]string{}, steps.Prepare...), steps.Run) {
		a := remote.StepArgs(step)
		if len(a) == 0 {
			continue
		}
		if _, err := cli.CheckCommand(projectDir, a[0], cli.Bare); err != nil {
			return failErr(stepScopeErr("a release step", err))
		}
	}
	root := filepath.Dir(projectDir)
	run := func(phase string, a []string) int { return runInPlace(root, phase, a) }
	for _, step := range steps.Prepare {
		if code := run("prepare", remote.StepArgs(step)); code != 0 {
			return code
		}
	}
	if code := run("", []string{"--missing-vars"}); code != 0 {
		return code
	}
	timer := report.Start("pulling and building images")
	if code := run("", append([]string{"--"}, remote.ProfilePull...)); code != 0 {
		return code
	}
	if code := run("", []string{"--", "build", "--pull"}); code != 0 {
		return code
	}
	timer.Stop("images ready")
	if a := remote.StepArgs(steps.Run); len(a) > 0 {
		return run("run", a)
	}
	return 0
}

// runInPlace runs devopsy a in the project's root, as a server runs a
// step in the release, saying so for a phase's step.
func runInPlace(root, phase string, a []string) int {
	var timer *report.Timer
	if phase != "" {
		timer = report.Start(fmt.Sprintf("running 'devopsy %s' (%s)", strings.Join(a, " "), phase))
	}
	self, err := os.Executable()
	if err != nil {
		self = "devopsy"
	}
	cmd := exec.Command(self, a...)
	cmd.Dir = root
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// A step is the project's: the session's token as a project's command gets it, and the
	// nesting this devopsy found (a typed in-place release's words write their lines).
	env, proof := handProof(handNested(os.Environ()))
	defer proof.Close()
	cmd.Env = env
	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return exitErr.ExitCode()
		}
		return failErr(err)
	}
	if timer != nil {
		timer.Stop(fmt.Sprintf("'devopsy %s' done", strings.Join(a, " ")))
	}
	return 0
}

// runStep is the hidden RunStepFlag: a release step's devopsy, args the project's words, exec'd
// in this one's place with the session's token as a project's command gets it (handProof), never
// in the variable --say proves with: its lines are proven, and a --say among its words says the
// step's own, unproven.
func runStep(args []string) int {
	if len(args) == 0 {
		return usage(nil, cli.UsageError{Flag: remote.RunStepFlag, Needs: "a step's words", Usage: remote.RunStepFlag + " <devopsy's words>..."})
	}
	self, err := os.Executable()
	if err != nil {
		return failErr(err)
	}
	// Typed at a target, its words are typed ones: the nesting found, not the one set.
	env, proof := handProof(handNested(os.Environ()))
	err = syscall.Exec(self, append([]string{self}, args...), env)
	runtime.KeepAlive(proof)
	return failErr(err)
}

// runLocalDestroy is --destroy without a target, in place, after asking
// for the project's name (--yes skips it): defaults:' destroy step, when
// there is one, then what runDestroyData takes down. Nothing else: on a
// server devopsy then removes the environment's directory, which without
// a target is the checkout.
func runLocalDestroy(cwd string, args []string) int {
	yes := false
	for _, a := range args {
		switch a {
		case "--yes", "-y":
			yes = true
		default:
			return usage(nil, cli.UsageError{Flag: "--destroy", Word: a})
		}
	}
	projectDir, err := cli.FindProjectDir(cwd)
	if err != nil {
		return failErr(err)
	}
	c, err := remote.LoadConfig(projectDir)
	if err != nil {
		return failErr(err)
	}
	step, err := destroyStep(projectDir)
	if err != nil {
		return failErr(err)
	}
	if len(step) > 0 {
		if _, err := cli.CheckCommand(projectDir, step[0], cli.Bare); err != nil {
			return failErr(stepScopeErr("the destroy step", err))
		}
	}
	root := filepath.Dir(projectDir)
	name := filepath.Base(root)
	if c.Project != nil && c.Project.Name != "" {
		name = c.Project.Name
	}
	if !yes {
		what := ""
		if len(step) > 0 {
			what = "runs 'devopsy " + strings.Join(step, " ") + "', then "
		}
		if err := typeToGoOn(fmt.Sprintf("this %stakes %s's containers, volumes and built images down and empties %s", what, name, filepath.Join(projectDir, "mnt")), nil,
			projectWord(name), "nothing removed", false, yesFix(commandWith(nil), false)); err != nil {
			return failErr(err)
		}
	}
	return destroyData(root, step)
}

// destroyStep is what --destroy runs first in projectDir: in a release
// (a server's), the destroy: step of the environment it was made for, as
// its own config says; without a target defaults:' destroy:. Maybe none.
func destroyStep(projectDir string) ([]string, error) {
	if cli.InRelease(projectDir) {
		t, err := remote.ReleaseEnvironment(projectDir)
		if err != nil {
			return nil, err
		}
		return remote.StepArgs(t.Destroy), nil
	}
	c, err := remote.LoadConfig(projectDir)
	if err != nil {
		return nil, err
	}
	if c.Defaults == nil {
		return nil, nil
	}
	return remote.StepArgs(c.Defaults.Destroy), nil
}

// runDestroyData is the hidden DestroyDataFlag, run by DestroyScript in a
// server's release: destroyData with the release's own destroy step.
func runDestroyData(cwd string, args []string) int {
	if len(args) > 0 {
		return usage(nil, cli.UsageError{Flag: cli.DestroyDataFlag, Word: args[0], Usage: cli.DestroyDataFlag})
	}
	projectDir, err := cli.FindProjectDir(cwd)
	if err != nil {
		return failErr(err)
	}
	step, err := destroyStep(projectDir)
	if err != nil {
		report.Fail(fmt.Errorf("the release's destroy step: %w", err))
		return 1
	}
	return destroyData(filepath.Dir(projectDir), step)
}

// runReleaseInherit is the hidden ReleaseInheritFlag [takes], run in a
// server's current release: the keys its own config's inherit: names for
// the environment it was made for (what it passes on, ParentCheckScript's),
// or with takes the keys it takes from its parent (remote.ReleaseInherits,
// InheritWriteScript's), one per line.
func runReleaseInherit(cwd string, args []string) int {
	takes := len(args) > 0 && args[0] == remote.InheritTakesWord
	if takes {
		args = args[1:]
	}
	if len(args) > 0 {
		return usage(nil, cli.UsageError{Flag: cli.ReleaseInheritFlag, Word: args[0], Usage: cli.ReleaseInheritFlag + " [" + remote.InheritTakesWord + "]"})
	}
	projectDir, err := cli.FindProjectDir(cwd)
	if err != nil {
		return failErr(err)
	}
	var keys []string
	if takes {
		keys, err = remote.ReleaseInherits(projectDir)
	} else {
		var t *remote.Target
		if t, err = remote.ReleaseEnvironment(projectDir); err == nil {
			keys = t.Inherit
		}
	}
	if err != nil {
		report.Fail(fmt.Errorf("the release's inherit: %w", err))
		return 1
	}
	for _, k := range keys {
		fmt.Println(k)
	}
	return 0
}

// reloadArgs is what a reload runs: the step given, else devopsy's own
// up of what the release fetched (remote.ReloadDefault).
func reloadArgs(step string) []string {
	if a := remote.StepArgs(step); len(a) > 0 {
		return a
	}
	return remote.ReloadDefault
}

// runReleaseSteps is the hidden ReleaseStepsFlag:
// <rollback|restart|release|reload> <phase> [<release>], run by an
// activation's script where the phase runs (a rollback's and a full
// restore's own steps, the restart after any failed run step), by a
// sync's holder (release run)
// and by a reload (reload run: its reload:, else remote.ReloadDefault). It runs
// the phase's steps from the config of the release given (default the
// one here), for the environment it was made for: a rollback's are the
// restored release's rollback:, a restart's the previous release's
// rollback: run step, else its release: one, a sync's its release:
// one. Before and after are the remote ones. The first failure ends it, with its code. Its
// phase check runs nothing: it refuses a kind the release gives no run step (failCheck), as a
// rollback's script asks before anything changes.
func runReleaseSteps(cwd string, args []string) int {
	const stepsUsage = cli.ReleaseStepsFlag + " rollback|restart|release|reload check|before|prepare|run|after [<release>]"
	switch {
	case len(args) < 2:
		return usage(nil, cli.UsageError{Flag: cli.ReleaseStepsFlag, Needs: "a kind and a phase", Usage: stepsUsage})
	case len(args) > 3:
		return usage(nil, cli.UsageError{Flag: cli.ReleaseStepsFlag + " " + strings.Join(args[:3], " "), Word: args[3], Usage: stepsUsage})
	}
	kind, phase := args[0], args[1]
	// Its words judged before anything is read: a usage error exits 2 before anything runs.
	phases := map[string]func(*remote.Steps) []string{
		"check":   func(*remote.Steps) []string { return nil },
		"before":  func(s *remote.Steps) []string { return remote.Commands(s.Before, true) },
		"prepare": func(s *remote.Steps) []string { return s.Prepare },
		"run":     func(s *remote.Steps) []string { return []string{s.Run} },
		"after":   func(s *remote.Steps) []string { return remote.Commands(s.After, true) },
	}
	list, ok := phases[phase]
	switch {
	case kind == "reload" && phase != "run":
		// One step, no phases: the release's reload:, else devopsy's own.
		return usage(nil, cli.UsageError{Flag: cli.ReleaseStepsFlag + " reload", Word: phase, Usage: cli.ReleaseStepsFlag + " reload run"})
	case !slices.Contains([]string{"rollback", "restart", "release", "reload"}, kind):
		return usage(nil, cli.UsageError{Flag: cli.ReleaseStepsFlag, Word: kind, Usage: stepsUsage})
	case !ok:
		return usage(nil, cli.UsageError{Flag: cli.ReleaseStepsFlag + " " + kind, Word: phase, Usage: stepsUsage})
	}
	projectDir, err := cli.FindProjectDir(cwd)
	if err != nil {
		return failErr(err)
	}
	from := projectDir
	if len(args) == 3 {
		from = filepath.Join(args[2], ".devopsy")
	}
	t, err := remote.ReleaseEnvironment(from)
	if err != nil {
		return failErr(fmt.Errorf("the release's steps: %w", err))
	}
	steps := t.Release
	switch kind {
	case "reload":
		return runInPlace(filepath.Dir(projectDir), "reload", reloadArgs(t.Reload))
	case "rollback":
		steps = t.Rollback
	case "restart":
		if t.Rollback != nil && len(remote.StepArgs(t.Rollback.Run)) > 0 {
			steps = t.Rollback
		}
	}
	// No run step is the check phase's refusal; any other phase runs only after it passed.
	if steps == nil || len(remote.StepArgs(steps.Run)) == 0 {
		err := fmt.Errorf("the release's config gives environment %s no %s run step", t.Name, kind)
		if phase == "check" {
			return failCheck(report.Refused(err))
		}
		return failErr(err)
	}
	root := filepath.Dir(projectDir)
	for _, step := range list(steps) {
		if code := runInPlace(root, phase, remote.StepArgs(step)); code != 0 {
			return code
		}
	}
	return 0
}

// destroyData is --destroy where the project is, root its directory, with
// step, maybe none: the step, while everything
// runs (a last dump, an outside record); then docker compose down with
// the volumes and the images built without an image: name (--rmi local),
// every profile's; then mnt emptied as root in UtilImage, since container
// users own its files. A failed step changes nothing.
func destroyData(cwd string, step []string) int {
	projectDir, err := cli.FindProjectDir(cwd)
	if err != nil {
		return failErr(err)
	}
	// Before its step and anything it removes: a destroy in place has no operation of its own,
	// and this line says it started.
	destroyLine(projectDir)
	root := filepath.Dir(projectDir)
	if len(step) > 0 {
		if code := runInPlace(root, "destroy", step); code != 0 {
			fail(fmt.Sprintf("the destroy step failed (%d): nothing removed", code))
			return code
		}
	}
	// A sync's record left (its holder killed outright): its writers end
	// first, so nothing writes into mnt while it is emptied.
	if cli.InRelease(projectDir) {
		// In current, or a release's code (no current: a first release
		// that failed).
		base := filepath.Dir(root)
		if filepath.Base(root) == remote.CodeDir {
			base = filepath.Dir(filepath.Dir(base))
		}
		started, taken := filepath.Join(base, remote.SyncStartedFile), filepath.Join(base, remote.SyncTakenFile)
		if fileExists(started) {
			_ = os.Rename(started, taken)
		}
		// Destroy takes everything down anyway: no closure.
		if err := endWriters(root, base, []cli.SyncService{}); err != nil {
			return failErr(fmt.Errorf("%w: nothing removed", err))
		}
		// Every container of devopsy's this environment has, whatever its
		// task, is a leftover of a devopsy killed outright (--destroy holds
		// every lock of it), not Compose's, so down --remove-orphans leaves
		// it: an import's extraction, an owners' step's chown, a sync's
		// rsync into it, a clone's, a snapshot's, writing as root into
		// what goes, would fail the removal of $base.
		if err := removeLeft(composeName(root), ""); err != nil {
			return failErr(fmt.Errorf("%w: nothing removed", err))
		}
	}
	ctx, stop := interruptible()
	defer stop()
	report.Info("taking the containers, volumes and built images down")
	// From the down on a failure leaves the environment half destroyed:
	// said, with the way to finish it.
	again := report.Cmd("devopsy --destroy")
	if cli.InRelease(projectDir) {
		// The command the operator ran, else this one on its environment.
		h := sessionHint(root)
		again = h.Again(h.Releasing("--destroy"))
	}
	half := func(err error) int {
		report.Fail(fmt.Errorf("%w: the destroy stopped halfway, its containers and volumes perhaps gone", err), report.Offer(report.Fix, "run the destroy again, which finishes it:", again))
		return 1
	}
	if err := composeDownProject(ctx, root, errOut, false, "--volumes", "--remove-orphans", "--rmi", "local"); err != nil {
		return half(fmt.Errorf("docker compose down: %w", err))
	}
	destroy := newContainer("destroy", composeName(root), strconv.Itoa(os.Getpid()), remote.TaskDestroy)
	if err := emptyMnt(ctx, projectDir, destroy); err != nil {
		return half(err)
	}
	// The history of the images that ran on the data goes with it: a
	// --destroy whose image removal fails keeps the directory, and the
	// next release must not be judged by data that is gone.
	if cli.InRelease(projectDir) {
		base := filepath.Dir(root)
		if filepath.Base(root) == remote.CodeDir {
			base = filepath.Dir(filepath.Dir(base))
		}
		if err := images.RemoveHistory(base); err != nil {
			return failErr(err)
		}
		// The snapshots' mirror, root's (rsync as root), as root, wherever
		// the server's snapshot root puts them (basePrelude exports it).
		// A take's reflink clone, root's too, among its own snapshots, and
		// one a push or an export killed outright left (--destroy holds the
		// sync lock: none is in use; their containers went above).
		if err := removeClone(ctx, destroy.with("-clone"), filepath.Join(base, "snapshots"), snapshotClone); err != nil {
			return failErr(fmt.Errorf("removing the snapshots' clone: %w", err))
		}
		clones, _ := filepath.Glob(filepath.Join(base, remote.SyncClonePrefix+"*"))
		for _, c := range clones {
			if err := removeClone(ctx, destroy.with("-clone"), base, filepath.Base(c)); err != nil {
				return failErr(fmt.Errorf("removing %s: %w", filepath.Base(c), err))
			}
		}
		snaps := snapshotsOf(base)
		if fileExists(filepath.Join(snaps, remote.SnapshotMirror)) {
			if err := dockerRun(ctx, destroy.with("-mirror"), "-v", snaps+":/s", remote.UtilImage, "rm", "-rf", "/s/"+remote.SnapshotMirror); err != nil {
				return failErr(fmt.Errorf("removing the snapshots' mirror: %w", err))
			}
		}
	}
	return 0
}

// emptyMnt empties the project's mnt as root in remote.UtilImage, in the
// container c (files containers wrote as other users included), never
// removing it: on servers it is a link to shared/mnt.
func emptyMnt(ctx context.Context, projectDir string, c container) error {
	mnt := filepath.Join(projectDir, "mnt")
	if entries, err := os.ReadDir(mnt); err != nil || len(entries) == 0 {
		return nil
	}
	real, err := filepath.EvalSymlinks(mnt)
	if err != nil {
		return err
	}
	return emptyAsRoot(ctx, real, mnt, c)
}

// emptyAsRoot empties real, a directory and no link, as root in remote.UtilImage, in the
// container c, saying it as shown: what containers wrote there as other users included, real
// itself kept. find follows no link inside.
func emptyAsRoot(ctx context.Context, real, shown string, c container) error {
	fi, err := os.Lstat(real)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("emptying %s: %s is no directory", shown, real)
	}
	if entries, err := os.ReadDir(real); err != nil || len(entries) == 0 {
		return err
	}
	if err := ensureUtilImage(ctx); err != nil {
		return err
	}
	report.Info("emptying " + shown)
	if err := dockerRun(ctx, c, "-v", real+":/mnt", remote.UtilImage, "find", "/mnt", "-mindepth", "1", "-delete"); err != nil {
		return fmt.Errorf("emptying mnt: %w", err)
	}
	return nil
}
