package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// A sync's push, the parent's side (--sync-push): its checks before anything stops, the stop,
// the clone, the copy and what it starts again.

// syncEnv reads the sync's variables in a push: the child's directory and
// project are required.
func syncEnv(flag string) (toDir, toProject string, err error) {
	toDir, toProject = os.Getenv(remote.SyncToDirEnv), os.Getenv(remote.SyncToProjectEnv)
	if toDir == "" || toProject == "" {
		return "", "", &report.Failure{Msg: flag + " only runs in a sync's push, on the parent's server", Remedies: []report.Remedy{report.Hint("a sync runs it (--sync on the child)")}}
	}
	return toDir, toProject, nil
}

// runSyncPush implements the hidden --sync-push, on the parent's server
// in its current release: the data capability's prepare parent, then the
// parent side's set stopped (cli.DataStops), the entries of mnt its mnt
// services bind-mount rsynced, each custom service exported into a spool
// in the child's directory and imported there, the stopped services
// started again, and finish parent go|abort.
func runSyncPush(cwd string, args []string) int {
	if _, _, err := syncEnv(cli.SyncPushFlag); err != nil {
		return failErr(err)
	}
	keyed := false
	for _, a := range args {
		switch a {
		case "reset":
			// The child's first write wipes it first: this side's own, and
			// the child's devopsy's (its imports) through --sync-exec.
			os.Setenv(remote.SyncResetEnv, "1")
		case "key":
			keyed = true
		default:
			return usage(nil, cli.UsageError{Flag: cli.SyncPushFlag, Word: a, Usage: cli.SyncPushFlag + " [reset] [key]"})
		}
	}
	reset := os.Getenv(remote.SyncResetEnv) != ""
	projectDir, err := cli.FindProjectDir(cwd)
	if err != nil {
		return failErr(err)
	}
	base, project := filepath.Dir(cwd), composeName(cwd)
	// Across servers, the sync's key first on stdin, before the session's
	// beats: its sessions to the child go with it alone.
	if keyed {
		done, err := takeSyncKey(base)
		if err != nil {
			return failErr(fmt.Errorf("the sync's key: %w", err))
		}
		defer done()
	}
	ctx, stop := interruptible()
	defer stop()
	if os.Getenv(remote.SyncWatchEnv) != "" {
		ctx = watchSession(ctx)
	}
	// Cancelled before the end (a signal, the session's EOF): nobody
	// reads this session any more, so the rest goes to the log too. cwd
	// is $base/current, as the push script's cd left it.
	ctx, kept := keptOnCut(ctx, base)
	defer kept()
	// What an operation cut off here left (killed outright) is ended first, as cut, under the
	// sync lock this push holds (the release lock is held shared, so no script's sweep runs),
	// before this push's own record is made and before its checks: no start replaces a record,
	// and settleStops starts what one left stopped after its cut.
	sweepHeld(base, "", false, "")
	// The push's activity, on the parent's environment, named by the child's address: every
	// return from here ends it (op.exit, op.ok, op.leftDown).
	op := startOp(projectDir, base, activity.KindPush, func(l *activity.Line) { setSides(l, "", os.Getenv(remote.SyncToTargetEnv)) })
	op.phase = phaseCheck

	// Every end of the push and its exit are one decision (exitRefusing): refused before
	// writing anything, said, the sync's other ends say no more of it (PushRefusedExit);
	// interrupted, 130 (failErr's), which the operator answers as a cancel; any other failure
	// exits its own code.
	ends := func(err error, code int) int { return op.exitRefusing(err, code, remote.PushRefusedExit) }
	in, err := pushChecks(ctx, cwd, projectDir, reset)
	if err != nil {
		return ends(err, failErr(err))
	}
	if in == nil {
		return op.ok()
	}
	services, streams, dirs, vols, child, childUIDs := in.services, in.streams, in.dirs, in.vols, in.child, in.childUIDs

	set := cli.DataStops(services, cli.SyncParent, "")
	// What it stopped comes back: restoring reads the containers' state. down is what the
	// record still names after a restore that failed (nil after one that did), noted at once.
	var down []string
	restoreParent := func() error {
		err := restoreServices(cwd, services, restoreOpts{fallback: cli.StoppedNames(set)})
		down = nil
		if err != nil {
			rec, _ := readSyncRecord(cwd)
			down = rec.stops
			op.noteDown(down)
		}
		return err
	}
	env := dataHookEnv(services, cli.StoppedNames(set))
	// finish parent runs whatever happened, after the services are back,
	// and never with the sync's context: it restores too. Its word is the
	// copy's, as the child's: go once the copy completed, even when a
	// service here did not come back (that fails the command, said). err
	// is what failed before it, said already, code its exit; what the
	// parent left stopped (down) is on its end, live-services-down after a
	// complete copy its finish accepted, else failed in its start.
	finish := func(err error, code int, copied bool) int {
		answer := "go"
		if !copied {
			answer = "abort"
		}
		if herr := runDataHook(context.Background(), cwd, projectDir, env, nil, nil, nil, "finish", "parent", answer); herr != nil {
			herr = fmt.Errorf("the data capability's finish parent %s: %w", answer, herr)
			code = failErr(herr)
			// Its failure is the push's, but for an earlier one's: a refusal or a cancel whose
			// hook failed ends failed in its finish.
			if r, _, _ := resultOf(err, op.changed, op.phase, code); r != activity.ResultFailed {
				err, op.phase = herr, phaseFinish
			}
		}
		switch {
		case len(down) == 0:
		case copied && err == nil:
			return op.leftDown(down, code)
		default:
			return op.failedDown(phaseStart, down, code)
		}
		return ends(err, code)
	}
	// fails says err and finishes with it, nothing copied.
	fails := func(err error) int { return finish(err, failErr(err), false) }
	op.phase = phasePrepare
	// What a take killed outright left stopped here starts first, as for
	// an export (PushScript holds the release lock, shared, so no take's
	// stopped pass runs): the push's restore removes the record whole, its
	// snapshot lines with it (review of 2026-10-25, round 3).
	if err := settleStops(cwd, base); err != nil {
		return fails(err)
	}
	if err := runDataHook(ctx, cwd, projectDir, env, nil, nil, nil, "prepare", "parent"); err != nil {
		return fails(fmt.Errorf("the data capability's prepare parent: %w", err))
	}
	// On the same server, a child that decided already (its gate closed)
	// is seen before anything stops here: the claim would refuse later.
	if os.Getenv(remote.SyncToEnv) == "" {
		if toBase := os.Getenv(remote.SyncToBaseEnv); !fileExists(filepath.Join(toBase, remote.SyncOpenFile(os.Getenv(remote.SyncIDEnv)))) && !fileExists(filepath.Join(toBase, remote.SyncStartedFile)) {
			return fails(report.Refused(errors.New("the child's side ended already (" + toBase + "): nothing copied")))
		}
	}
	// The parent starts again on its own data what it stops: refused
	// before anything stops when that start would be (gateBeforeStop:
	// nothing when none of the set runs, as for a take and an export).
	op.phase = phaseStop
	if err := gateBeforeStop(cwd, cwd, set); err != nil {
		return fails(fmt.Errorf("the parent: %w", err))
	}
	// What an earlier push or export left (its devopsy killed outright):
	// this push holds the sync lock, so nothing else is using it.
	if err := removeLeftoverClones(project, base); err != nil {
		return fails(err)
	}
	var src dataSet
	if len(dirs)+len(vols) > 0 {
		if src, err = syncData(ctx, projectDir, dirs, vols); err != nil {
			return fails(err)
		}
		if err := kindMismatch(src, child, reset, os.Getenv(remote.SyncToEnv) != ""); err != nil {
			return fails(err)
		}
	}
	// Where the data clones by reflinks, the services stopped for its
	// copy are down for the clone only: the copy is made from the clone,
	// they run again meanwhile. Only a stop the labels ask for of what the
	// rsync copies: with none of it stopped (a database dumped, storage
	// under a running app), the copy reads the live data as before. The
	// check before anything stops: only the clone is downtime.
	copiesStopped := func(names []string) bool {
		return slices.ContainsFunc(services, func(s cli.SyncService) bool {
			return s.HasData && s.Copy == cli.CopyVolumes && slices.Contains(names, s.Name)
		})
	}
	id := os.Getenv(remote.SyncIDEnv)
	checked := filepath.Join(base, remote.SyncClonePrefix+id)
	canClone := copiesStopped(cli.StoppedNames(set)) && cloneCheck(ctx, project, base, id, src)
	if ctx.Err() != nil {
		// Cancelled during the check: nothing stopped, nothing copied.
		_ = os.Remove(checked)
		return fails(fmt.Errorf("%w: nothing copied", errInterrupted))
	}
	stopped, err := stopServices(cwd, set)
	if err != nil {
		_ = os.Remove(checked)
		// What it stopped before failing comes back: restoring reads the
		// containers' state, not what stopping did.
		code := failErr(err)
		if rerr := restoreParent(); rerr != nil {
			failErr(rerr)
		}
		return finish(err, code, false)
	}
	from, cloned := src, false
	if canClone && copiesStopped(stopped) {
		op.phase = phaseClone
		var clone string
		if clone, cloned = syncClone(ctx, project, base, id, src); cloned {
			from = src.in(clone)
			defer func() {
				if err := removeClone(context.Background(), cloneContainer(project, id).with("-unclone"), base, filepath.Base(clone)); err != nil {
					report.SayErr(report.WarnLevel, fmt.Errorf("removing the sync's clone: %w", err))
				}
			}()
		}
	}
	if !cloned {
		_ = os.Remove(checked)
	}
	// The child's side writes remote.SyncStartedFile before its first
	// change and SyncDoneFile after the last (the rsync's or the last
	// import's): what its holder decides from, answer or not.
	// copyErr is the copy's first failure, said where it comes, copyCode its exit, copyPhase
	// the phase it came in, its end's step.
	var copyErr error
	copyCode, copyPhase := 0, ""
	failed := func(err error) {
		copyErr, copyCode, copyPhase = err, failErr(err), op.phase
	}
	copyFiles := func(last bool) {
		if copyErr == nil && len(dirs)+len(vols) > 0 {
			op.phase = phaseCopy
			if ctx.Err() != nil {
				// Before the rsync's claim: none of its files written.
				failed(fmt.Errorf("%w: the files not copied", errInterrupted))
				return
			}
			// The copy says when it starts changing the child: its claim of the child's gate on
			// one server, its first receive session across servers.
			if err := syncRsync(ctx, from, project, childOwners(child), childShares(child), childUIDs, last, func() { op.changed = true }); err != nil {
				failed(err)
			}
		}
	}
	eachStream := func(verb string, writes bool, do func(i int, name string) error) {
		for i, name := range streams {
			if copyErr != nil {
				break
			}
			op.phase = phaseStreams
			if ctx.Err() != nil {
				failed(fmt.Errorf("%w: %s not %s", errInterrupted, name, verb))
				break
			}
			// An import's claim of the child's gate is its first write there: on one server read
			// from the child's files once the import ended (childClaimed); across servers no sign
			// of it comes back, so the push counts it from the import's start.
			sameServer := os.Getenv(remote.SyncToEnv) == ""
			op.changed = op.changed || (writes && !sameServer)
			err := do(i, name)
			op.changed = op.changed || (writes && sameServer && childClaimed(os.Getenv(remote.SyncToBaseEnv), os.Getenv(remote.SyncIDEnv)))
			if err != nil {
				failed(err)
			}
		}
	}
	exportStreams := func(env []string) {
		eachStream("exported", false, func(_ int, name string) error {
			return exportStream(ctx, cwd, projectDir, name, env)
		})
	}
	importStreams := func(last bool) {
		eachStream("imported", true, func(i int, name string) error {
			return importStream(ctx, name, last && i == len(streams)-1)
		})
	}
	var restoreErr error
	for _, step := range copyOrder(cloned, slices.ContainsFunc(stopped, func(name string) bool {
		s, _ := cli.SyncFind(services, name)
		return slices.Contains(streams, name) || s.Stop == cli.StopAlways
	}), len(streams) > 0) {
		switch step.do {
		case copyFilesStep:
			copyFiles(step.last)
		case exportStep:
			if step.nothingStopped {
				exportStreams(dataHookEnv(services, nil))
			} else {
				exportStreams(env)
			}
		case startStep:
			op.phase = phaseStart
			restoreErr = restoreParent()
		case importStep:
			importStreams(step.last)
		}
	}
	copied := copyErr == nil
	if !copied {
		op.phase = copyPhase
	}
	if restoreErr != nil {
		code := failErr(restoreErr)
		if !copied {
			return finish(copyErr, code, false)
		}
		// The copy completed and the parent's services did not all start again: what its
		// record still names stays down, said as it is.
		op.phase = phaseStart
		if len(down) == 0 {
			return finish(restoreErr, code, true)
		}
		return finish(nil, code, true)
	}
	return finish(copyErr, copyCode, copied)
}

// A copy's steps, in the order copyOrder gives them.
const (
	copyFilesStep = iota
	exportStep
	startStep
	importStep
)

// copyStep is one step of a push's copy: last says it is the child's last
// write, nothingStopped that an export runs told nothing is stopped.
type copyStep struct {
	do                   int
	last, nothingStopped bool
}

// copyOrder is the order of a push's copy. Every stream is exported into
// the child's spools first, then the parent's services start, then the
// child imports them: an import reads its spool, never the parent, so the
// parent is not down through a load. From a clone the rsync comes last, and
// the exports come before the start only when the set holds a stream or a
// service stopped for every copy (held: down while another's data is
// exported, so its files and the dump are of one moment); after it
// otherwise, told nothing is stopped.
func copyOrder(cloned, held, streams bool) []copyStep {
	if !cloned {
		return []copyStep{{do: copyFilesStep, last: !streams}, {do: exportStep}, {do: startStep}, {do: importStep, last: true}}
	}
	if held {
		return []copyStep{{do: exportStep}, {do: startStep}, {do: importStep}, {do: copyFilesStep, last: true}}
	}
	return []copyStep{{do: startStep}, {do: exportStep, nothingStopped: true}, {do: importStep}, {do: copyFilesStep, last: true}}
}

// pushInputs is what a push copies, as its checks read it.
type pushInputs struct {
	services []cli.SyncService
	streams  []string
	dirs     []string
	vols     []cli.Volume
	child    []childService
	// childUIDs are the child's own uids, from its list: what the copy maps the parent's
	// owners to (uids.Map).
	childUIDs uids.Map
}

// pushChecks is everything that can refuse a push before it changes
// anything on this side: its error, not said, a refusal marked so where it
// is made (report.Refused); nil and no error is nothing to copy.
func pushChecks(ctx context.Context, cwd, projectDir string, reset bool) (*pushInputs, error) {
	// The data's history the child's side checked and takes over: this
	// side's must be the ones the preflight read (a release of this
	// environment since would copy data another image wrote).
	if sum := os.Getenv(images.SyncImagesSumEnv); sum != "" {
		rel := remote.ReleaseFile(projectDir, "")
		set, err := serverImages(cwd, composeName(cwd), errOut)
		if err != nil {
			return nil, err
		}
		data, err := set.ParentData(filepath.Dir(cwd), rel)
		if err != nil {
			return nil, err
		}
		if images.Sum(data) != sum {
			h := sessionHint(cwd)
			who := "this environment"
			if h.Address != "" {
				who = "@" + h.Address
			}
			// Again by the operator's command, else by the child's address the push carries
			// (childHint), as the fixes after this one.
			again := "--sync"
			if reset {
				again = "--reset"
			}
			return nil, report.Refused(&report.Failure{Msg: who + "'s data changed while this sync waited (a release of it, a restore or an import): nothing copied",
				Remedies: []report.Remedy{report.Offer(report.Fix, "sync again:", cmp.Or(h.Command, remote.Session{Address: childHint()}.On(again)))}})
		}
	}
	// Labels that do not read refuse it (marked where they are read); compose not answering
	// fails it.
	_, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		return nil, err
	}
	streams, err := cli.SyncCustomServices(services)
	if err != nil {
		return nil, err
	}
	dirs := cli.SyncDirs(services)
	vols := copiedVolumes(services)
	// What the rsync would change under a running service of the child,
	// left running by its own labels, and a stream the child would not
	// import, are mismatches, not a sync: refused before anything stops.
	// So is an import's mark on the child for a service this side does
	// not copy: only a sync that writes it may clear it. Asked even with
	// nothing to copy here, for that mark.
	child, mark, restoreMark, childUIDs, err := childServices(ctx)
	if err != nil {
		return nil, err
	}
	// One plan for the copy, on one server or across two: an entry or a volume the child's
	// labels do not name (its release mounts another) is not copied, said here, before
	// anything stops.
	dirs, vols = childNamed(dirs, vols, child)
	// A restore that did not complete on the child: a sync clears its
	// mark only by copying every service of the snapshot, all of each.
	if len(restoreMark) > 0 && !reset {
		var missing []string
		for _, r := range restoreMark {
			if m, ok := copiesService(ctx, projectDir, services, streams, r.Name, r.Dirs, r.Volumes); !ok {
				missing = append(missing, r.Name+cmp.Or(" ("+strings.Join(m, ", ")+")", ""))
			}
		}
		if len(missing) > 0 {
			return nil, report.Refused(&report.Failure{Msg: "a restore into the child did not complete, and the parent does not copy all of " + strings.Join(missing, ", ") + ": a sync completes it only by copying every service of the snapshot: nothing changed",
				Remedies: []report.Remedy{report.Fix("restore it again on the child (its snapshots):", "devopsy @"+childHint()+" --snapshots"),
					report.Fix("start it over from the parent:", "devopsy @"+childHint()+" --reset")}})
		}
	}
	// A reset wipes the child whatever its mark: completed, it starts
	// over from this side's data.
	if mark != "" && !reset {
		var childDirs, childVols []string
		for _, c := range child {
			if c.Name == mark {
				childDirs, childVols = c.Dirs, c.Volumes
			}
		}
		if missing, ok := copiesService(ctx, projectDir, services, streams, mark, childDirs, childVols); !ok {
			ref := childHint()
			fixes := remote.ImportFixes(ref, mark, true)
			msg := "the import of " + mark + " into the child did not complete, and the parent does not copy " + mark + ": a sync completes it only by copying it: nothing changed"
			if len(missing) > 0 {
				msg = "the import of " + mark + " into the child did not complete, and the parent does not copy " + strings.Join(missing, ", ") + ", which the child's " + mark + " mounts: a sync completes it only by copying all of it: nothing changed"
			}
			return nil, report.Refused(&report.Failure{Msg: msg, Remedies: fixes})
		}
	}
	nothing := !slices.ContainsFunc(services, cli.SyncService.Copies) || len(dirs) == 0 && len(vols) == 0 && len(streams) == 0
	if reset && !nothing && len(streams) == 0 {
		// The rsync skips an entry or a volume missing here: with none
		// present it would write nothing, and nothing wipes without a
		// write.
		mnt, _ := filepath.EvalSymlinks(filepath.Join(projectDir, "mnt"))
		nothing = (mnt == "" || !slices.ContainsFunc(dirs, func(d string) bool { return fileExists(filepath.Join(mnt, d)) })) &&
			!slices.ContainsFunc(vols, func(v cli.Volume) bool { ok, _ := volumeExists(ctx, v.Name); return ok })
	}
	if nothing && reset {
		// It would only empty the child: --destroy and a release do that.
		return nil, report.Refused(errors.New("the parent has no data to start the child over from (no service with " + cli.DataLabel + "=true whose copy carries entries of mnt or named volumes, or runs its scripts): nothing reset"))
	}
	if !slices.ContainsFunc(services, cli.SyncService.Copies) {
		report.Info("nothing to sync: no service has data a copy carries (" + cli.DataLabel + "=true, " + cli.DataCopyLabel + " not " + cli.CopyNone + ")")
		return nil, nil
	}
	if len(dirs) == 0 && len(vols) == 0 && len(streams) == 0 {
		report.Info("nothing to sync: no bind mounts under .devopsy/mnt or named volumes for the services copied as " + cli.DataCopyLabel + "=" + cli.CopyVolumes)
		return nil, nil
	}
	// Everything that can refuse, before anything changes on this side.
	if len(streams) > 0 && !isExecutable(dataHookFile(projectDir, "export")) {
		return nil, report.Refused(fmt.Errorf("%s labeled %s=%s: the parent's release needs an executable .devopsy/capabilities/%s/export", strings.Join(streams, ", "), cli.DataCopyLabel, cli.CopyCustom, cli.DataCapability))
	}
	// A reset takes the child's services down before it copies: none
	// runs under the copy.
	var conflicts []string
	if !reset {
		conflicts = syncConflicts(services, child)
	}
	mismatches := streamMismatches(services, streams, child)
	if len(conflicts)+len(mismatches) > 0 {
		// A label from a variable the parent's inherit: names follows in
		// the same sync (the child reads the pending inherited file); one
		// in the child's own shared/.env wins over it.
		fixes := []report.Remedy{report.Fix("label it alike on both sides (a variable the parent's inherit: names keeps them so; the child's own shared/.env wins over it)")}
		if len(conflicts) > 0 {
			fixes = append(fixes, report.Fix(cli.DataStopLabel+"="+cli.StopImport+" on the child's service, to stop it for the sync"), report.Fix(cli.DataLabel+"=true on the child's service ("+cli.DataCopyLabel+"="+cli.CopyVolumes+"), to copy under it running"))
		}
		return nil, report.Refused(&report.Failure{Msg: "the child's data labels do not match the parent's: nothing changed", Details: append(conflicts, mismatches...), Remedies: fixes})
	}
	for _, msg := range stopMismatches(services, child) {
		report.Warn(msg)
	}
	if len(dirs)+len(vols) > 0 {
		if err := ensureUtilImage(ctx); err != nil {
			return nil, err
		}
		// Across servers the child's too, before anything stops here: a
		// weekly rebuild there (a pull of its base) would otherwise lengthen
		// this side's downtime, in its receive script.
		if os.Getenv(remote.SyncToEnv) != "" {
			if err := childUtilImage(ctx); err != nil {
				return nil, err
			}
		}
	}
	return &pushInputs{services, streams, dirs, vols, child, childUIDs}, nil
}

// cloneContainer starts the containers of a push's or an export's clone
// (id: its sync's, export.<pid>) in the parent env: remote.TaskSource,
// never the sync's own task (remote.SyncTask), which the child's holder
// removes as writers into the child: it must not end the parent's clone
// removal. The next holder of the parent's sync lock removes what a
// killed devopsy left (removeLeftoverClones).
func cloneContainer(env, id string) container {
	return newContainer("sync", env, "parent-"+id, remote.TaskSource)
}

// cloneCheck says, before anything stops, whether src, the data of the
// environment env, clones into base's SyncClonePrefix<id> by reflinks
// (reflinks), and warns when the room for the clone is short there:
// neither belongs in the downtime.
func cloneCheck(ctx context.Context, env, base, id string, src dataSet) bool {
	dir := filepath.Join(base, remote.SyncClonePrefix+id)
	if !reflinks(ctx, cloneContainer(env, id).with("-reflink"), dir, src) {
		_ = os.Remove(dir)
		return false
	}
	if data, err := duData(ctx, newContainer("sync", env, "", remote.TaskSource), src); err == nil && freeBytes(base) < data {
		report.Warn(fmt.Sprintf("%s free beside %s of data at %s: the clone takes room as the services write while the copy is made", size(freeBytes(base)), size(data), base))
	}
	return true
}

// syncClone clones src into base's SyncClonePrefix<id> (cloneCheck said
// it clones), saying so, and reports where; false for a clone that fails
// though the check passed (another filesystem inside an entry), warned
// and removed: the copy is made from the stopped data then.
func syncClone(ctx context.Context, env, base, id string, src dataSet) (string, bool) {
	dir := filepath.Join(base, remote.SyncClonePrefix+id)
	if err := cloneData(ctx, cloneContainer(env, id).with("-clone"), dir, src); err != nil {
		if ctx.Err() == nil {
			report.Default().Sayf(report.WarnLevel, "%v: copying from the stopped data instead", err)
		}
		if rerr := removeClone(context.Background(), cloneContainer(env, id).with("-unclone"), base, filepath.Base(dir)); rerr != nil {
			report.SayErr(report.WarnLevel, fmt.Errorf("removing the sync's clone: %w", rerr))
		}
		return "", false
	}
	report.Info("the data clones by reflinks: the services start again while the copy is made from the clone")
	return dir, true
}

// removeLeftoverClones removes the clones a push or an export of the
// environment env killed outright left in base (remote.SyncClonePrefix),
// and their containers (remote.TaskSource), as root: the caller holds
// the sync lock, so none is in use.
func removeLeftoverClones(env, base string) error {
	left, _ := filepath.Glob(filepath.Join(base, remote.SyncClonePrefix+"*"))
	if len(left) == 0 {
		return nil
	}
	if err := removeLeft(env, remote.TaskSource); err != nil {
		return err
	}
	for _, dir := range left {
		report.Info("removing " + filepath.Base(dir) + ", a clone an earlier copy left")
		if err := removeClone(context.Background(), newContainer("sync", env, strconv.Itoa(os.Getpid())+"-unclone", remote.TaskSource), base, filepath.Base(dir)); err != nil {
			return fmt.Errorf("removing %s: %w", dir, err)
		}
	}
	return nil
}

// copiesService reports whether this side's copy writes all of service
// on the child: a custom one among streams, or a volumes one whose every
// entry the child mounts (childDirs, from its list; this side's own
// entries without them) this side copies and has (syncRsync skips a
// missing one, and the copy of the others would complete, leaving what
// a cut import half wrote there). missing are the entries it lacks.
func copiesService(ctx context.Context, projectDir string, services []cli.SyncService, streams []string, service string, childDirs, childVols []string) (missing []string, ok bool) {
	s, found := cli.SyncFind(services, service)
	switch {
	case !found || !s.Copies():
		return nil, false
	case s.Copy == cli.CopyCustom:
		return nil, slices.Contains(streams, service)
	}
	mnt, err := filepath.EvalSymlinks(filepath.Join(projectDir, "mnt"))
	if err != nil {
		return nil, false
	}
	copied, copiedVols := cli.SyncDirs(services), copiedVolumes(services)
	want, wantVols := childDirs, childVols
	if len(want) == 0 && len(wantVols) == 0 {
		want, wantVols = s.Dirs, cli.VolumeKeys(s.Volumes)
	}
	for _, d := range want {
		if !slices.Contains(copied, d) || !fileExists(filepath.Join(mnt, d)) {
			missing = append(missing, "./mnt/"+d)
		}
	}
	for _, k := range wantVols {
		i := slices.IndexFunc(copiedVols, func(v cli.Volume) bool { return v.Key == k })
		ok := i >= 0
		if ok {
			ok, _ = volumeExists(ctx, copiedVols[i].Name)
		}
		if !ok {
			missing = append(missing, "the volume "+k)
		}
	}
	return missing, len(want)+len(wantVols) > 0 && len(missing) == 0
}
