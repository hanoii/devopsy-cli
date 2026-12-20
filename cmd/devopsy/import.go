package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
	"github.com/hanoii/devopsy-cli/internal/vocab"
	"golang.org/x/term"
)

// --import on the server: the spool checked, the services stopped, the data landed, its mark,
// record and images, and --resolved.

// runImport implements devopsy --import <service> [--accept-image
// <service>] [--yes] [--resolved]: stdin, spooled to a file until complete, into the service. --yes is
// what a target's session passes after asking: without a target nothing asks.
//
// Nothing is replaced until the data has fully arrived. Before the first
// write a failure restores what was stopped; from it (devopsy asks Docker
// to start the writer: the import hook, or the first container that empties
// and extracts), on a target the environment is marked (an import's
// mark, IncompleteImport) and what was stopped is recorded, both before
// the write, and a failure keeps it all down, the imported service and
// what depends on it stopped too, until a complete import of that
// service or --resolved. Without a target there is no mark: the error says
// what stays down.
func runImport(cwd string, args []string) int {
	name, _, resolved, accept, u := importArgs(args)
	if u != nil {
		return usage(nil, *u)
	}
	// On a server the operator's --accept-image comes as
	// remote.ImagesAcceptEnv; without a target nothing is held, so
	// nothing to accept.
	if len(accept) > 0 {
		return usage(nil, cli.UsageError{Flag: cli.ImportFlag + " " + vocab.NoTarget, Word: "--accept-image", Details: []string{"--accept-image is for a target, whose data services are checked against their data's history: without one nothing is checked"}})
	}
	if resolved {
		// On a server, in a release; without a target, no mark records what an import kept down.
		if projectDir, err := cli.FindProjectDir(cwd); err == nil && !cli.InRelease(projectDir) {
			return usage(nil, cli.UsageError{Flag: cli.ImportFlag + " " + vocab.NoTarget, Word: "--resolved", Details: []string{"--resolved works on a target only: without one nothing records what a failed import kept down"},
				Remedies: []report.Remedy{report.Offer(report.Fix, "start each service the import's error says it kept down:", report.Cmd("devopsy start "+report.ServicePlaceholder.Word, report.ServicePlaceholder))}})
		}
		return runResolved(cwd, name)
	}
	projectDir, err := cli.FindProjectDir(cwd)
	if err != nil {
		return failErr(err)
	}
	// On a target the import keeps a mark and a record next to the
	// release (none without a target: a release in place has nothing
	// to guard), and is an operation of the activity log's (import),
	// started once it catches signals and before its checks, so every
	// return ends it.
	onTarget := cli.InRelease(projectDir)
	base := filepath.Dir(cwd)
	ctx, stop := interruptible()
	defer stop()
	op := startOp(projectDir, base, activity.KindImport, func(l *activity.Line) { setService(l, name) })
	op.phase = phaseCheck
	if term.IsTerminal(int(os.Stdin.Fd())) {
		return op.fail(report.Refused(stdinFailure(name)))
	}
	_, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		return op.fail(err)
	}
	s, err := dataService(services, name)
	if err != nil {
		return op.fail(err)
	}
	if s.Copy == cli.CopyCustom && !isExecutable(dataHookFile(projectDir, "import")) {
		return op.fail(report.Refused(fmt.Errorf("%s is labeled %s=%s: the project needs an executable .devopsy/capabilities/%s/import", name, cli.DataCopyLabel, cli.CopyCustom, cli.DataCapability)))
	}
	// What an mnt import extracts goes to its owner.
	owners, err := cli.MntOwners(services)
	if err != nil {
		return op.fail(fmt.Errorf("%w: nothing imported", err))
	}
	var prior syncRecord
	// inSync: a data hook's own import inside its sync (importInSync).
	inSync := false
	if onTarget {
		var err error
		if prior, inSync, err = importOnTarget(cwd, base, name, services); err != nil {
			return op.fail(err)
		}
		// What it starts again after its stop (a custom stream's up, a volumes import's up for a
		// service whose held image changed) meets the server's door, which may refuse it: judged
		// before stdin is read, nothing of the tar needed.
		if code, err := checkStart(cwd, false); code != 0 {
			// The check said its error: this is the outcome, its exit the check's (a wait of the
			// door's that ran out kept), before stdin is read or anything changed.
			report.Info("nothing imported")
			return op.exit(err, remote.CheckedExit(code))
		}
	}
	if ctx.Err() != nil {
		return op.fail(fmt.Errorf("%w: nothing imported", errInterrupted))
	}

	// stdin first, whole, into the spool: nothing changes before it is
	// all here. From devopsy @<target> --import (its end line set), the
	// data ends with the end line, a pause longer than dataQuiet is the
	// session gone, silently (the release lock is held meanwhile), and
	// stdin stays open after the end line, for the byte the first write
	// waits for.
	op.phase = phaseSpool
	f, err := importSpool(projectDir, name)
	if err != nil {
		return op.fail(fmt.Errorf("the spool for %s: %w", name, err))
	}
	spool := f.Name()
	defer os.Remove(spool)
	end := os.Getenv(remote.ImportEndEnv)
	_ = os.Unsetenv(remote.ImportEndEnv)
	quiet := time.Duration(0)
	if end != "" {
		quiet = dataQuiet()
	}
	in := newChunks(os.Stdin)
	// Said first: a long receive is silence otherwise, read as a hang.
	receiving := report.Default().Start("receiving " + name + "'s data (nothing stops until it is all here)")
	rest, err := readSpool(ctx, in, f, end, quiet)
	if err != nil {
		return op.fail(err)
	}
	if fi, err := os.Stat(spool); err == nil {
		receiving.Stop("received " + report.Bytes(fi.Size()))
	}

	var it importTar
	var idmap uids.Map
	if s.Copy == cli.CopyVolumes {
		op.phase = phaseTar
		if it, err = checkImportTar(ctx, s, services, projectDir, spool); err != nil {
			return op.fail(interrupted(ctx, err))
		}
		// The environment's own uids, which what the tar carries takes (extractEntry).
		if idmap, err = ownMap(cwd); err != nil {
			return op.fail(fmt.Errorf("this environment's own uids, which its data takes: %w: nothing imported", err))
		}
	}
	// The data lands on a target (images.Landing): the service's labels
	// checked against its export's history before anything stops, as a
	// sync's against its parent's, then, once the data is in, that history
	// taken over and its hold derived again. A tar without it (made by
	// hand) starts the history over.
	var imgs *images.Set
	var record string
	rel := remote.ReleaseFile(filepath.Join(cwd, cli.ProjectDirName), "")
	if s.Copy == cli.CopyVolumes && onTarget {
		op.phase = phaseImages
		imgs, record, err = importLandingCheck(ctx, cwd, base, rel, name, spool)
		if errors.Is(err, images.ErrRefused) {
			// Said by the landing's check.
			return op.exit(report.Refused(err), 1)
		} else if err != nil {
			return op.fail(fmt.Errorf("%w: nothing imported", interrupted(ctx, err)))
		}
	}

	set := cli.DataStops(services, cli.ImportOne, name)
	dependentNotices(cwd, services, []string{name}, set)
	// What it stops it starts again: refused before anything stops when a
	// bind source leads out of its entry through a link in what the
	// import keeps (the start gate would refuse that start, the set left
	// down under the mark: review); the entries its tar replaces are no
	// matter.
	if onTarget {
		var carried []string
		for _, e := range it.entries {
			if e.volume == nil {
				carried = append(carried, e.name)
			}
		}
		if err := cli.CheckLeavingBinds(services, carried, "the import: nothing imported"); err != nil {
			return op.fail(report.Refused(err))
		}
	}
	op.phase = phaseStop
	stopped, restore, err := stopSet(cwd, set, onTarget)
	// What was stopped comes back (and a stream's up undone), as a local
	// import's end does; what does not is said, with who starts it. It
	// returns its exit, what it left down, and whether its own up stayed (down failed: what it
	// brought up for itself may still run).
	down := func() error { return nil }
	bringBack := func() (int, []string, bool) {
		code := 0
		var left []string
		upLeft := false
		if err := down(); err != nil {
			code, upLeft = failErr(err), true
		}
		if err := restore(); err != nil {
			// The state first, the error under it, then who starts them: the next lock-taker on a
			// target, or a command now.
			names := report.Names(stopped)
			them := names.Pick("it", "them")
			f := &report.Failure{Msg: names.String() + " " + names.Pick("stays down", "stay down"), Err: err,
				Remedies: []report.Remedy{report.Fix("start "+them+" on the data as it is:", "devopsy start "+strings.Join(stopped, " "))}}
			if onTarget {
				f.Details = []string{"the next release or import here starts " + them}
				f.Remedies = []report.Remedy{report.Offer(report.Fix, "start "+them+" now:", sessionHint(cwd).On("up -d"))}
			}
			code = failErr(f)
			left = stopped
			if rec, ok := readSyncRecord(cwd); onTarget && ok {
				left = rec.stops
			}
		}
		return code, left, upLeft
	}
	// Up to the first write, a failure brings them back, and ends the
	// operation by err, failed in its start where what it stopped stays
	// down, or where its own up stays (a change: what it started may
	// run), with bringBack's exit.
	before := func(err error) int {
		code := failErr(fmt.Errorf("%w: nothing imported", err))
		back, left, upLeft := bringBack()
		switch {
		case len(left) > 0:
			return op.failedDown(phaseStart, left, code)
		case upLeft:
			op.changed, op.phase = true, phaseStart
			return op.exit(err, back)
		}
		return op.exit(err, code)
	}
	if err != nil {
		return before(err)
	}
	// A stream not stopped is up for its import, never its dependencies
	// (one the set stopped, or a failed import left down), and down again
	// after it if it was down; one a failed import kept down (in the
	// record) stays up once its import completes. Whether it ran before
	// says whether a failure records it (one down on purpose stays so).
	wasUp := true
	if s.Copy == cli.CopyCustom && !slices.Contains(cli.StoppedNames(set), name) {
		var was string
		if down, was, err = upFor(ctx, cwd, name, false, true); err != nil {
			return before(interrupted(ctx, err))
		}
		wasUp = was == "running"
	}
	// The first write, from here: on a target only once the session
	// answers the marker with a byte, so a session gone since the data
	// came imports nothing; then nothing from the session interrupts.
	if end != "" {
		// A marker for the operator's devopsy, never a message: proven, as the session's own
		// lines are.
		if !errOut.Own(remote.ImportMarker + "\n") {
			_, _ = io.WriteString(errOut, remote.ImportMarker+"\n")
		}
		if !awaitByte(ctx, in, rest, quiet) {
			return before(sessionEnded{errors.New("the session ended before the import started")})
		}
	}
	if ctx.Err() != nil {
		return before(errInterrupted)
	}
	if onTarget {
		signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP, syscall.SIGINT)
		errOut.keep(base)
		report.Info("from here the import of " + name + " goes on whatever happens to the session (its output also goes to " + filepath.Join(base, syncLog) + ")")
		op.phase = phaseWrite
		// Inside its sync, the sync's mark covers what it writes: a mark of its own would replace
		// it, then clear it at its end.
		if !inSync {
			if err := markIncomplete(base, name, remote.IncompleteImport, "it failed or was cut after its first write: its data may be partial", invocationOp(), false); err != nil {
				return before(err)
			}
		}
	}
	// From its mark on, every failure is a change's (resultOf), and its record knows it wrote: a
	// cut there is never before its first write, mark or not (inside its sync it writes none).
	op.phase, op.changed = phaseWrite, true
	op.set(func(l *activity.Line) { l.At = activity.AtData })
	run := importRun{cwd: cwd, base: base, projectDir: projectDir, name: name, spool: spool, rel: rel, record: record,
		services: services, custom: s.Copy == cli.CopyCustom, onTarget: onTarget, wasUp: wasUp, inSync: inSync,
		tar: it, owners: owners, set: set, stopped: stopped, restore: restore, imgs: imgs, prior: prior, uidMap: idmap}
	timer := report.Default().Timer()
	if err := run.write(ctx); err != nil {
		err = interrupted(ctx, err)
		return op.exit(err, run.failed(err))
	}
	var code int
	if !onTarget {
		code, _, _ = bringBack()
	} else {
		code = run.complete(op, down)
	}
	if code == 0 {
		timer.Stop("imported " + name)
	}
	return code
}

// importInSync is whether this import, in the environment at base, is a data hook's own inside
// its sync: the sync of its op claimed the environment (childClaimed).
func importInSync(base string) bool {
	op := invocationOp()
	return op != "" && childClaimed(base, op)
}

// importOnTarget is what a target's import does under the release lock
// before it reads stdin: the fds its children must not keep, composeLock,
// the refusals of an earlier copy's mark (report.Refused), and an end to
// what a killed import of this service left running. It returns the record
// as that leaves it.
func importOnTarget(cwd, base, name string, services []cli.SyncService) (prior syncRecord, inSync bool, err error) {
	// The writer never holds the release lock (fd 9, from
	// ImportScript), nor fd 8, a script's image lock should one that
	// holds it run this: one a killed devopsy left would block every
	// command for its whole load. This devopsy keeps them to its end.
	syscall.CloseOnExec(8)
	syscall.CloseOnExec(9)
	// Its compose calls keep the release lock (composeLock): a stop
	// or a start a killed devopsy left running holds it, so the next
	// lock-taker waits for it instead of racing it (Docker finishes a
	// stop whose client went).
	composeLock = os.NewFile(9, "release lock")
	// A data hook's own import inside its sync, by the sync's claim on the environment (its op,
	// childClaimed), whatever mark is there: part of that sync, whose end decides what the data
	// is. It ends no leftover writer: the sync's own hook, its caller, is one.
	inSync = importInSync(base)
	if m := readMark(base); m != nil && !inSync {
		switch {
		case m.IsRestore():
			return syncRecord{}, false, report.Refused(errors.New("the restore of snapshot " + m.From + " did not complete, and only a restore completes it: nothing imported"))
		case !m.IsImport():
			return syncRecord{}, false, report.Refused(errors.New("this environment's data is from a sync that did not complete, and only a sync completes it: nothing imported"))
		case m.From != name:
			return syncRecord{}, false, report.Refused(errors.New("the import of " + m.From + " did not complete, and only " + m.From + " can be imported until one does: nothing imported"))
		default:
			// Holding the lock, no import runs: what a killed one left
			// may still load.
			if err := endLeftoverImport(cwd, base, services, name); err != nil {
				return syncRecord{}, false, fmt.Errorf("%w: nothing imported", err)
			}
		}
	}
	prior, _ = readSyncRecord(cwd)
	return prior, inSync, nil
}

// readSpool reads stdin whole into f, closed then. It returns what came
// after the end line, for the byte the first write waits for.
func readSpool(ctx context.Context, in <-chan chunk, f *os.File, end string, quiet time.Duration) ([]byte, error) {
	type spooled struct {
		n    int64
		rest []byte
		err  error
	}
	done := make(chan spooled, 1)
	go func() {
		n, rest, err := spoolUntil(in, f, end, quiet)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		done <- spooled{n, rest, err}
	}()
	var c spooled
	select {
	case c = <-done:
	case <-ctx.Done():
		return nil, fmt.Errorf("%w while reading stdin: nothing imported", errInterrupted)
	}
	if c.err != nil {
		return nil, fmt.Errorf("%w: nothing imported", c.err)
	}
	if c.n == 0 {
		return nil, report.Refused(errors.New("nothing on stdin: nothing imported"))
	}
	return c.rest, nil
}

// importTar is what a tar of a volumes service's data replaces: its entries,
// those that land in mnt by name, and mnt.
type importTar struct {
	entries []tarEntry
	names   []string
	mnt     string
}

// checkImportTar reads the spool and refuses a tar that does not fit the
// service (report.Refused), before anything stops, making sure of the image
// that will extract it on the way. Each error is the whole message.
func checkImportTar(ctx context.Context, s cli.SyncService, services []cli.SyncService, projectDir, spool string) (importTar, error) {
	var it importTar
	var err error
	var failed copyFailure
	if it.entries, err = canonSpool(ctx, spool); errors.Is(err, errOutside) || errors.Is(err, errMember) {
		return it, report.Refused(fmt.Errorf("the tar has %w: nothing imported", err))
	} else if errors.As(err, &failed) || errors.Is(err, context.Canceled) {
		// Cancelled, an interrupt as every other: its words and its exit (130).
		return it, fmt.Errorf("%w: nothing imported", interrupted(ctx, err))
	} else if err != nil {
		return it, report.Refused(fmt.Errorf("stdin is not a complete tar (%w): nothing imported", err))
	}
	// The image extracts the tar.
	if err := ensureUtilImage(ctx); err != nil {
		return it, err
	}
	if it.names, err = importEntries(it.entries, s, services); err != nil {
		return it, report.Refused(err)
	}
	if it.mnt, err = dataMnt(projectDir); err != nil {
		return it, fmt.Errorf("the project's mnt: %w", err)
	}
	if e := symlinkEntry(it.mnt, it.names); e != "" {
		return it, report.Refused(errors.New("mnt/" + e + " is a symlink: the import would not reach what it points to: make it a directory, mounting that there, to import into it: nothing imported"))
	}
	for _, e := range it.entries {
		if e.volume != nil {
			continue
		}
		if as, is, differs := entryKindDiffers(it.mnt, e.name, e.file); differs {
			return it, report.Refused(fmt.Errorf("the tar carries mnt/%s as %s, and it is %s here: nothing imported", e.name, as, is))
		}
	}
	return it, nil
}

// importEntries judges what a tar carries against the service's labels and
// every service's binds, touching nothing: each entry a volume (set on it), or
// a name in mnt (returned), or the refusal.
func importEntries(entries []tarEntry, s cli.SyncService, services []cli.SyncService) ([]string, error) {
	var names []string
	for i, t := range entries {
		e := t.name
		v := slices.IndexFunc(s.Volumes, func(v cli.Volume) bool { return v.Key == e })
		switch {
		case slices.Contains(s.Excluded, e):
			return nil, fmt.Errorf("the tar carries %s, which %s's %s leaves out here: nothing imported", e, s.Name, cli.DataExcludeLabel)
		case v >= 0 && t.file:
			return nil, fmt.Errorf("the tar carries %s as a file, and it is the volume %s here: nothing imported", e, e)
		case v >= 0:
			entries[i].volume = &s.Volumes[v]
		case !slices.Contains(s.Dirs, e):
			return nil, fmt.Errorf("the tar carries %s, which is not %s's data (%s): nothing imported", e, s.Name, dataOf(s))
		default:
			names = append(names, e)
		}
		// Its links may lead anywhere, but none may make a bind
		// source lead out of its entry: Docker follows it on the host
		// (an import's own check as a restore's, without a target
		// too, where no mounts check runs).
		if entries[i].volume == nil {
			if err := linkAtBind(t, services); err != nil {
				return nil, fmt.Errorf("the tar has %w: nothing imported", err)
			}
		}
	}
	return names, nil
}

// importLandingCheck checks the service's labels against the tar's history
// before anything stops, as a sync's against its parent's. It returns what
// the landing needs once the data is in.
func importLandingCheck(ctx context.Context, cwd, base, rel, name, spool string) (*images.Set, string, error) {
	record := images.DataFor(tarRecord(spool), name)
	imgs, err := copyImages(cwd)
	if err != nil {
		return nil, "", err
	}
	imgs.Marked = readMark(base) != nil
	// Before anything of the import changes (its caller's first act): the lock's give-up is
	// nothing changed (lockGaveUp).
	unlock, err := imagesShared(ctx)
	if err != nil {
		return nil, "", lockGaveUp(err)
	}
	err = imgs.CheckLanding(rel, imgs.ImportLanding(record, name))
	unlock()
	return imgs, record, err
}

// importRun is what an import's first write and its end read.
type importRun struct {
	cwd, base, projectDir, name, spool, rel, record string
	services                                        []cli.SyncService
	custom, onTarget, wasUp                         bool
	// inSync: a data hook's own import inside its sync (importInSync), which starts only what it
	// stopped itself (restore) and leaves the record's other stops and the mark to its sync.
	inSync  bool
	tar     importTar
	owners  map[string]string
	set     []cli.Stopped
	stopped []string
	// restore starts what it stopped itself, its own stop lines with them (stopSet).
	restore func() error
	imgs    *images.Set
	prior   syncRecord
	// uidMap is the environment's own uids, which what it extracts takes.
	uidMap uids.Map
}

// write puts the data in: the import hook, or the tar's extraction and its
// entries to their owners.
func (r importRun) write(ctx context.Context) error {
	in2, err := os.Open(r.spool)
	if err != nil {
		return err
	}
	defer in2.Close()
	if r.custom {
		report.Info("importing " + r.name)
		// On a target its group is recorded before it runs, so
		// the next lock-taker can end it (endLeftoverImport).
		var started func(pid int) error
		if r.onTarget {
			started = func(pid int) error { return recordWriter(r.cwd, pid, true, !r.wasUp) }
		}
		err = runDataHook(ctx, r.cwd, r.projectDir, dataHookEnv(r.services, cli.StoppedNames(r.set)), in2, nil, started, "import", r.name)
		if r.onTarget {
			_ = recordWriter(r.cwd, 0, false, false)
		}
		return err
	}
	report.Info("importing " + r.name + ": mnt/" + strings.Join(r.tar.names, ", mnt/") + " replaced")
	cname := importContainer(r.cwd)
	err = extractEntries(ctx, r.cwd, r.tar.mnt, r.spool, r.tar.entries, cname, composeName(r.cwd), r.services, r.uidMap)
	// What it extracted goes to its owner before the import counts
	// as complete: a tar made anywhere carries its maker's owners.
	// Not on macOS without a target, as localMnt: Docker Desktop's
	// file sharing may refuse the chown, and both it and OrbStack
	// let any container user write the Mac's files anyway.
	if err == nil && (r.onTarget || runtime.GOOS != "darwin") {
		err = ownMnt(ctx, r.tar.mnt, ownedEntries(r.owners, r.tar.names), cname.with("-owners"))
	}
	// Its owned volumes' roots too, on macOS as well: volumes keep real owners there.
	if err == nil {
		err = ownProjectVolumes(ctx, r.cwd, cname.with("-owners"))
	}
	return err
}

// complete is a target's end of an import whose write went through: what
// the record holds comes back (a retry's too, kept down by an earlier
// failure), and only once all of it is healthy do the mark and the record
// go. A service in the record that was down before stays up: the earlier
// import stopped it.
//
// It ends op: ok, failed in its land or its start step, or live-services-down where what it
// stopped did not all come back.
func (r importRun) complete(op *goOp, down func() error) int {
	code := 0
	var downErr error
	op.phase = phaseStart
	// What it brought up for itself goes down again, but for a plain import a service the record
	// keeps down, which its restoreServices starts next; inside its sync nothing follows, and
	// what the record keeps down stays down.
	if r.inSync || !slices.Contains(r.prior.stops, r.name) {
		if downErr = down(); downErr != nil {
			code = failErr(downErr)
		}
	}
	// It lands before anything starts on it: the data's version is the
	// export's now, which the next check compares, and the service runs
	// its own image, its hold derived again (restoreServices makes it
	// again, running or not). A failure ends what still runs on the data,
	// as a failed write does (endImport), and keeps the mark (one policy:
	// images.Landing).
	if r.imgs != nil {
		if err := land(r.imgs, r.base, r.rel, r.imgs.ImportLanding(r.record, r.name)); err != nil {
			if _, stopErr := endImport(r.cwd, r.name, r.services, true, r.wasUp); stopErr != nil {
				report.Fail(stopErr)
			}
			op.phase = phaseLand
			return op.exit(err, failErr(fmt.Errorf("the import of %s completed, but %w: what it stopped stays down, and the mark until %s completes", r.name, err, r.completer()),
				r.landedFix(sessionHint(r.cwd))...))
		}
	}
	if r.inSync {
		// Inside its sync, only what it stopped itself comes back: the record's other stops and
		// the mark are its sync's, whose finish decides.
		if err := r.restore(); err != nil {
			code := failErr(fmt.Errorf("%w: the import completed inside its sync, and what it stopped did not all come back", err))
			return op.leftDown(r.stopped, code)
		}
		return op.exit(downErr, code)
	}
	if err := restoreServices(r.cwd, r.services, restoreOpts{recreate: r.imgs != nil, written: []string{r.name}}); err != nil {
		code := failErr(report.Wrapf([]report.Remedy{report.Offer(report.Fix, "start them:", sessionHint(r.cwd).On(cli.ImportFlag+" "+r.name+" --resolved"))}, "%w: the import completed, and what it stopped did not all come back: the mark stays until it does", err))
		// Its data is in: what did not start again is left down, live-services-down.
		rec, _ := readSyncRecord(r.cwd)
		return op.leftDown(rec.stops, code)
	}
	if r.imgs != nil {
		// What runs on the data now, for whatever reads its history next
		// (an export, a parent's sync, a snapshot), as after a run step.
		_ = r.imgs.RanCut(r.base, r.rel)
	}
	clearImportMark(r.base, r.name)
	return op.exit(downErr, code)
}

// acceptedImages are the services the operator's --accept-image named
// (remote.ImagesAcceptEnv).
func acceptedImages() map[string]bool {
	m := map[string]bool{}
	for _, svc := range strings.Fields(os.Getenv(remote.ImagesAcceptEnv)) {
		m[svc] = true
	}
	return m
}

// copyImages is the images.Set a copy lands with: serverImages, with the
// target's address for its fix lines and the operator's --accept-image.
func copyImages(cwd string) (*images.Set, error) {
	set, err := serverImages(cwd, composeName(cwd), errOut)
	if err != nil {
		return nil, err
	}
	set.Address, set.Accept = sessionHint(cwd).Hint, acceptedImages()
	return set, nil
}

// land lands l on the environment at base (images.Set.Land), under the
// server's image lock, shared.
func land(set *images.Set, base, rel string, l images.Landing) error {
	unlock, err := imagesShared(context.Background())
	if err != nil {
		return err
	}
	defer unlock()
	return set.Land(base, rel, l)
}

// resolvedLanding lands an mnt import of name, accepted as it is, whose
// mark is since (images.Set.ResolvedLanding), calling changing before the
// landing. A stream's goes through the service's own image, which keeps
// its history.
func resolvedLanding(cwd, base, name string, services []cli.SyncService, since time.Time, changing func()) error {
	s, ok := cli.SyncFind(services, name)
	if !ok || s.Copy != cli.CopyVolumes {
		return nil
	}
	set, err := copyImages(cwd)
	if err != nil {
		return err
	}
	changing()
	return land(set, base, remote.ReleaseFile(filepath.Join(cwd, cli.ProjectDirName), ""), set.ResolvedLanding(name, since))
}

// failed is a failure from the first write: whatever may still
// write ends (endImport), and what was stopped stays down, the imported
// service and what depends on it stopped too; on a target recorded and
// marked, with the ways out, said as its outcome, info, after a cause said above as its own
// error (the door's refusal: report.Outcome). Its exit is 130 for an interrupt, as every
// interrupt's, else 1.
func (r importRun) failed(cause error) int {
	exit := 1
	if errors.Is(cause, errInterrupted) {
		exit = 130
	}
	report.Fail(fmt.Errorf("import %s: %w", r.name, cause))
	more, err := endImport(r.cwd, r.name, r.services, r.onTarget, r.wasUp)
	if err != nil {
		report.Fail(err)
	}
	down := slices.Clone(r.stopped)
	for _, s := range more {
		if !slices.Contains(down, s) && (s != r.name || r.wasUp) {
			down = append(down, s)
		}
	}
	if r.onTarget {
		if rec, ok := readSyncRecord(r.cwd); ok {
			down = rec.stops
		}
	}
	restartAlwaysNotice(r.services, down)
	what := "nothing was stopped"
	if len(down) > 0 {
		what = report.Names(down).String() + " " + report.Names(down).Pick("stays down", "stay down")
	}
	lv := report.Outcome(report.ErrorLevel, cause)
	msg := "the import of " + r.name + " did not complete: " + r.name + "'s data may be partial"
	if !r.onTarget {
		fixes := []report.Remedy{report.Fix("import it again, a complete file on its stdin:", "devopsy "+cli.ImportFlag+" "+r.name)}
		if len(down) > 0 {
			fixes = append(fixes, report.Fix("start "+report.Names(down).Pick("it", "them")+" on the data as it is:", "devopsy start "+strings.Join(down, " ")))
		}
		report.SayErr(lv, &report.Failure{Msg: msg, Details: []string{what}, Remedies: fixes})
		return exit
	}
	report.Say(lv, msg, []string{what, "nothing runs on " + r.name + "'s data until " + r.completer() + " completes"}, report.Offer(report.Hint, "to see the ways out:", sessionHint(r.cwd).On("--status")))
	return exit
}

// completer is what completes the data r leaves partial, in words: inside its sync that sync,
// else an import of its service.
func (r importRun) completer() string {
	if r.inSync {
		return "the sync the import is part of"
	}
	return "an import of " + r.name
}

// landedFix is the way out of a landing that failed once r completed, by h's address, else its
// placeholder: inside its sync, the sync mark's (remote.SyncFixes: a sync, a release that syncs, a
// reset), never --resolved, which refuses a sync's mark; else --resolved, which accepts the
// data and starts what it stopped.
func (r importRun) landedFix(h remote.Session) []report.Remedy {
	const fixed = "once that is fixed (the registry, Docker), "
	if r.inSync {
		return remote.SyncFixes(h.Hint, remote.ReleaseSyncFix(h.Hint))
	}
	return []report.Remedy{report.Offer(report.Fix, fixed+"accept the data and start them:", h.On(cli.ImportFlag+" "+r.name+" --resolved"))}
}

// clearImportMark removes the environment's mark at base while it is
// still the import of name's: never a sync's that replaced it.
func clearImportMark(base, name string) {
	_ = clearMark(base, func(m *remote.Incomplete) bool { return m.IsImport() && m.From == name })
}

// readMark is the environment's mark at base, nil without one or when it
// does not read (markOf).
func readMark(base string) *remote.Incomplete {
	m, _ := markOf(base)
	return m
}

// markOf is the environment's mark at base, nil without one; an error
// when it is there and does not read.
func markOf(base string) (*remote.Incomplete, error) {
	path := filepath.Join(base, remote.SyncIncompleteFile)
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("the environment's mark does not read: %w", err)
	}
	return remote.ParseMark(string(data)), nil
}

// runResolved implements devopsy --import <service> --resolved on a
// server, under the release lock (ResolvedScript): the import of service
// did not complete, and the data as it is now is accepted. It checks the
// mark again, ends a writer a killed devopsy left, starts what the
// record holds and only once all of it is healthy removes the mark and
// the record. Without a target there is neither: refused. It is an
// operation of the activity log's (import-resolved), started before its
// checks; an interrupt stops it between its steps, the mark kept.
func runResolved(cwd, name string) int {
	projectDir, err := cli.FindProjectDir(cwd)
	if err != nil {
		return failErr(err)
	}
	base := filepath.Dir(cwd)
	ctx, stop := interruptible()
	defer stop()
	signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP)
	op := startOp(projectDir, base, activity.KindImportResolved, func(l *activity.Line) { setService(l, name) })
	op.phase = phaseCheck
	m := readMark(base)
	switch {
	case m == nil:
		return op.fail(report.Refused(errors.New("no import of " + name + " to resolve: the environment has no mark")))
	case m.IsRestore():
		return op.fail(report.Refused(&report.Failure{Msg: "the restore of snapshot " + m.From + " did not complete: --resolved is for imports: nothing resolved", Remedies: restoreRemedies(cwd, m.From)}))
	case !m.IsImport():
		return op.fail(report.Refused(&report.Failure{Msg: "this environment's data is from a sync that did not complete, and only a sync completes it: nothing resolved", Remedies: []report.Remedy{report.Offer(report.Fix, "sync it:", sessionHint(cwd).Releasing("--sync"))}}))
	case m.From != name:
		return op.fail(report.Refused(errors.New("the import that did not complete is " + m.From + "'s, not " + name + "'s: nothing resolved")))
	}
	_, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		return op.fail(err)
	}
	// Between its steps, an interrupt stops it, the mark kept.
	cut := func() int {
		return op.fail(fmt.Errorf("%w: the mark stays", errInterrupted))
	}
	if ctx.Err() != nil {
		return cut()
	}
	// What a killed import left ends first, the earlier import's to settle, never a change of
	// this one's: its own first change is the first of its steps that writes (an owner given, its
	// landing, its start), each setting op.changed as it begins.
	op.phase = phaseStart
	if err := endLeftoverImport(cwd, base, services, name); err != nil {
		return op.fail(err)
	}
	removeSpools(base, name)
	// The command the operator ran, else this one on its environment.
	hint := sessionHint(cwd)
	rerun := hint.Again(hint.On(cli.ImportFlag + " " + name + " --resolved"))
	again := report.Offer(report.Fix, "fix what does not start, then run it again:", rerun)
	// What an mnt import may have extracted goes to its owners first, as
	// a complete import does: a tar made anywhere carries its maker's
	// owners, and the services would start on them.
	op.phase = phaseLand
	if ctx.Err() != nil {
		return cut()
	}
	if err := resolvedOwners(cwd, projectDir, services, name, func() { op.changed = true }); err != nil {
		err = interrupted(ctx, err)
		return op.exit(err, failErr(fmt.Errorf("%w: the mark stays", err), again))
	}
	// The data accepted as it is: its history started over (unless the
	// import took the export's over since its mark), its hold derived
	// again, before anything starts on it.
	since := time.Time{}
	if m := readMark(base); m != nil {
		since, _ = time.Parse(time.DateTime, m.Since)
	}
	// One that fails keeps the mark, and what the import kept down down
	// (review round 4: it warned, then started the held image on the
	// imported data).
	if ctx.Err() != nil {
		return cut()
	}
	if err := resolvedLanding(cwd, base, name, services, since, func() { op.changed = true }); err != nil {
		return op.exit(err, failErr(fmt.Errorf("%s's imported data did not land, as %w: the mark stays, and what the import kept down stays down", name, err),
			report.Offer(report.Fix, "once that is fixed (the registry, Docker), run it again:", rerun)))
	}
	// Made again where devopsy's compose file gives a service another
	// image than its container's (another activation's container, a hold
	// gone): started, the old container would run its image on the
	// imported data.
	op.phase = phaseStart
	if ctx.Err() != nil {
		return cut()
	}
	op.changed = true
	if err := restoreServices(cwd, services, restoreOpts{recreate: true, written: []string{name}}); err != nil {
		code := failErr(fmt.Errorf("%w: the mark stays", err), again)
		rec, _ := readSyncRecord(cwd)
		return op.failedDown(phaseStart, rec.stops, code)
	}
	// What runs on the data now, as after an import that completed.
	if s, ok := cli.SyncFind(services, name); ok && s.Copy == cli.CopyVolumes {
		if set, err := copyImages(cwd); err == nil {
			_ = set.RanCut(base, remote.ReleaseFile(projectDir, ""))
		}
	}
	clearImportMark(base, name)
	report.Info("resolved: " + name + "'s data is accepted as it is, and what the import kept down runs again")
	return op.ok()
}

// resolvedOwners gives the owned entries of name, when it is an mnt
// service, to their owners (ownMnt), in containers named as an import's
// owners' are (importContainer), for --resolved, calling changing before
// the first entry is made or given.
func resolvedOwners(cwd, projectDir string, services []cli.SyncService, name string, changing func()) error {
	s, ok := cli.SyncFind(services, name)
	if !ok || s.Copy != cli.CopyVolumes {
		return nil
	}
	owners, err := cli.MntOwners(services)
	if err != nil {
		return err
	}
	owned := ownedEntries(owners, s.Dirs)
	if len(owned) == 0 {
		return nil
	}
	mnt, err := dataMnt(projectDir)
	if err != nil {
		return err
	}
	changing()
	return ownMnt(context.Background(), mnt, owned, importContainer(cwd).with("-owners"))
}
