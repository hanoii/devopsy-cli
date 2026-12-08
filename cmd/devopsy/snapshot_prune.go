package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// What removes snapshots: a take's leftovers, a removal asked for, pruning to the keep, and the
// snapshots a release took, listed.

// pruneSnapshots removes, under the snapshot lock, the oldest manual
// snapshots past their keep (remote.SnapshotKeepEnv, at most the
// server's snapshots: max_keep), every release snapshot whose release is
// gone and the oldest past theirs (remote.SnapshotReleaseKeepEnv,
// remote.KeepAll for every one whose release is kept), never the one a
// restore's mark names (running that restore again is the way out of
// it; it still counts), each by remove (snapshotRemover).
func pruneSnapshots(p snapshotPaths, remove snapshotPrune) {
	keep, _ := strconv.Atoi(os.Getenv(remote.SnapshotKeepEnv))
	if keep < 1 {
		keep = remote.DefaultManualSnapshots.Keep
	}
	if r, err := remote.ReleaseSettings(); err == nil && keep > r.Snapshots.MaxKeep {
		report.Warn(fmt.Sprintf("keeping %d snapshots, this server's snapshots: max_keep, not %d", r.Snapshots.MaxKeep, keep))
		keep = r.Snapshots.MaxKeep
	}
	marked, err := restoreMarked(p.base)
	if err != nil {
		report.SayErr(report.WarnLevel, fmt.Errorf("%w: nothing pruned", err))
		return
	}
	ids := manualSnapshots(p)
	for n := len(ids); n > keep; n-- {
		i := slices.IndexFunc(ids, func(id string) bool { return id != marked })
		if i < 0 {
			break
		}
		if !remove(ids[i], "", "keep "+strconv.Itoa(keep)) {
			return
		}
		ids = slices.Delete(ids, i, i+1)
	}
	rkeep, err := strconv.Atoi(os.Getenv(remote.SnapshotReleaseKeepEnv))
	if err != nil || rkeep == 0 {
		rkeep = remote.DefaultReleaseSnapshots.Keep
	}
	if !pruneGone(p, remove) {
		return
	}
	// Every one counts, a release tried again keeping its own: the one
	// before a failed run step holds the only copy of the data that step
	// then wrote over (decided over one per release, review).
	var kept []string
	for _, rs := range releaseSnapshots(p) {
		kept = append(kept, rs.id)
	}
	for n := len(kept); rkeep != remote.KeepAll && n > rkeep; n-- {
		i := slices.IndexFunc(kept, func(id string) bool { return id != marked })
		if i < 0 {
			break
		}
		if !remove(kept[i], "", "keep "+strconv.Itoa(rkeep)+" release snapshots") {
			return
		}
		kept = slices.Delete(kept, i, i+1)
	}
}

// snapshotPrune is how pruning removes the snapshot id, a release snapshot
// whose release gone is gone ("" for one past its keep), said with why: false
// when it failed.
type snapshotPrune func(id, gone, why string) bool

// snapshotRemover is how pruning removes a snapshot of p by its id: said
// with why, a failure warned, false then. wait bounds a wait for the
// image lock.
func snapshotRemover(cwd string, p snapshotPaths, wait time.Duration) snapshotPrune {
	return (&snapshotRemoval{cwd: cwd, p: p, wait: wait}).remove
}

// snapshotRemoval is a pruning's removal of p's snapshots (removeSnapshotDir, from cwd, for the
// compose name name, composeName's when empty), each said with of before its id when set (an
// environment's path, for a removal across environments), its image lock waited for up to wait.
// ended says a wait for that lock ended without it.
type snapshotRemoval struct {
	// ctx ends its waits for the image lock, none when nil.
	ctx           context.Context
	cwd, name, of string
	p             snapshotPaths
	wait          time.Duration
	ended         bool
}

// remove removes the snapshot id, said with why, a failure warned: false then; once removed, a
// snapshot-pruned note on its environment, naming gone, the release a release snapshot outlived.
func (r *snapshotRemoval) remove(id, gone, why string) bool {
	which := id
	if r.of != "" {
		which = r.of + " " + id
	}
	// Interrupted (ctx), between two: the rest stays for the next take, removal or --gc.
	if r.ctx != nil && r.ctx.Err() != nil {
		report.Info("snapshot " + which + " stays, interrupted: the next take, removal or --gc prunes it")
		return false
	}
	report.Info("removing snapshot " + which + " (" + why + ")")
	if err := removeSnapshotDir(cmp.Or[context.Context](r.ctx, context.Background()), r.cwd, r.name, r.p, filepath.Join(r.p.snaps, id), r.wait); err != nil {
		r.ended = r.ended || errors.As(err, new(waitEnded))
		report.SayErr(report.WarnLevel, err)
		return false
	}
	goNote(r.p.base, activity.KindSnapshotPruned, func(l *activity.Line) { l.Snapshot, l.Release = id, gone })
	return true
}

// pruneGone removes by remove (snapshotRemover), under the snapshot
// lock, every release snapshot whose release is gone (goneSnapshots); false
// when a removal failed, or what decides does not read (said).
func pruneGone(p snapshotPaths, remove snapshotPrune) bool {
	gone, err := goneSnapshots(p)
	for _, rs := range gone {
		if !remove(rs.id, rs.release, "its release "+rs.release+" is gone") {
			return false
		}
	}
	if err != nil {
		report.SayErr(report.WarnLevel, err)
		return false
	}
	return true
}

// goneSnapshots are p's release snapshots whose release is gone, oldest first, never the one a
// restore's mark names. A mark there that does not read gives none, and a release that does
// not stat, but for not being there, is never read as gone: what came before it, with a
// report.Failure saying why the rest stays.
func goneSnapshots(p snapshotPaths) ([]releaseSnapshot, error) {
	marked, err := restoreMarked(p.base)
	if err != nil {
		return nil, report.Wrapf(nil, "%w: nothing pruned", err)
	}
	var gone []releaseSnapshot
	for _, rs := range releaseSnapshots(p) {
		if rs.id == marked {
			continue
		}
		_, err := os.Lstat(filepath.Join(p.base, "releases", rs.release))
		switch {
		case err == nil:
			continue
		case !errors.Is(err, os.ErrNotExist):
			return gone, &report.Failure{Msg: "snapshot " + rs.id + " stays, and nothing more is pruned: whether its release " + rs.release + " is gone does not read", Err: err}
		}
		gone = append(gone, rs)
	}
	return gone, nil
}

// restoreMarked is the snapshot a restore's mark at base names, "" for
// none; an error when the mark is there and does not read: it may name
// any snapshot, the one a restore that did not complete runs again from.
func restoreMarked(base string) (string, error) {
	m, err := markOf(base)
	if err != nil {
		return "", err
	}
	if m.IsRestore() {
		return m.From, nil
	}
	return "", nil
}

// releaseSnapshot is a release snapshot's id and the release it belongs
// to (the one its release replaced).
type releaseSnapshot struct{ id, release string }

// releaseSnapshots are the environment's release snapshots, oldest first.
func releaseSnapshots(p snapshotPaths) []releaseSnapshot {
	ents, _ := os.ReadDir(p.snaps)
	var rs []releaseSnapshot
	for _, e := range ents {
		if !e.IsDir() || !remote.ReleaseIDFormat.MatchString(e.Name()) {
			continue
		}
		if m, err := readManifest(filepath.Join(p.snaps, e.Name())); err == nil && m.kind == "release" {
			rs = append(rs, releaseSnapshot{e.Name(), m.release})
		}
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].id < rs[j].id })
	return rs
}

// snapshotLeftovers is what a snapshot lock's holder does first: a take or
// a release snapshot's tars cut off are ended as cut (sweepHeld, self the
// caller's own record, a take's), before anything changes what words their
// cut; a take cut after its stopped pass (the mirror's marker names it) is
// finished from the mirror, any other .tmp removed with its bookmarks, each
// a note (snapshot-finished, snapshot-dropped).
func snapshotLeftovers(cwd string, p snapshotPaths, self string) error {
	sweepHeld(p.base, self, true)
	note := func(kind, id string) {
		goNote(p.base, kind, func(l *activity.Line) { l.Snapshot = id })
	}
	// An import holds the snapshot lock from before its extraction to its
	// end, so one found while holding it was killed outright: nothing of
	// it is bookmarked before it is renamed into place.
	imports, _ := filepath.Glob(filepath.Join(p.snaps, ".import.*"))
	for _, d := range imports {
		report.Info("removing " + filepath.Base(d) + ", a snapshot import cut off before it was complete")
		if err := os.RemoveAll(d); err != nil {
			report.SayErr(report.WarnLevel, err)
		}
	}
	tmps, _ := filepath.Glob(filepath.Join(p.snaps, "*.tmp"))
	marker, _ := os.ReadFile(filepath.Join(p.mirror, remote.SnapshotComplete))
	for _, tmp := range tmps {
		id := strings.TrimSuffix(filepath.Base(tmp), ".tmp")
		complete := takeComplete(tmp)
		cloned := strings.TrimSpace(fileText(filepath.Join(p.clone(), id, remote.SnapshotComplete))) == id
		if complete && (strings.TrimSpace(string(marker)) == id || cloned) {
			report.Info("finishing snapshot " + id + ", cut off after its stopped pass")
			if err := snapshotTar(cwd, p, id); err != nil {
				return err
			}
			note(activity.KindSnapshotFinished, id)
			continue
		}
		// A take without a mirror marks its tars complete before its
		// manifest: one cut before its rename is complete.
		if complete && fileExists(filepath.Join(tmp, snapshotTarredFile)) {
			report.Info("finishing snapshot " + id + ", cut off before its rename")
			if err := os.Rename(tmp, filepath.Join(p.snaps, id)); err != nil {
				return err
			}
			note(activity.KindSnapshotFinished, id)
			continue
		}
		report.Info("removing snapshot " + id + ", cut off before it was complete")
		if err := removeSnapshotDir(context.Background(), cwd, "", p, tmp, 0); err != nil {
			report.SayErr(report.WarnLevel, err)
		} else {
			note(activity.KindSnapshotDropped, id)
		}
	}
	// A FIFO's directory a devopsy killed outright left (unzstd): only
	// one whose devopsy is gone, a check may be reading beside it.
	ents, _ := os.ReadDir(p.snaps)
	for _, e := range ents {
		if pid, ok := strings.CutPrefix(e.Name(), fifoPrefix); ok {
			if n, err := strconv.Atoi(pid); err == nil && n != os.Getpid() && syscall.Kill(n, 0) != nil {
				_ = os.RemoveAll(filepath.Join(p.snaps, e.Name()))
			}
		}
	}
	// A clone whose take is gone (renamed and its clone not removed, or
	// removed with its .tmp) is nobody's.
	clones, _ := os.ReadDir(p.clone())
	for _, c := range clones {
		// The reflink check's own file, left by a check killed outright: a
		// reflink of a data file, growing as the services write.
		if strings.HasPrefix(c.Name(), ".reflink.") {
			_ = os.Remove(filepath.Join(p.clone(), c.Name()))
			continue
		}
		if c.IsDir() && !fileExists(filepath.Join(p.snaps, c.Name()+".tmp")) {
			if err := snapshotRemoveClone(context.Background(), cwd, p, c.Name()); err != nil {
				report.SayErr(report.WarnLevel, fmt.Errorf("removing a leftover clone: %w", err))
			}
		}
	}
	return nil
}

// takeComplete is whether a take's .tmp at tmp is complete but for its tars, past its stopped
// pass: its manifest, written last, and the images listing a restore needs.
func takeComplete(tmp string) bool {
	return fileExists(filepath.Join(tmp, remote.SnapshotManifest)) && fileExists(filepath.Join(tmp, images.ListFile))
}

// removeSnapshotDir removes a snapshot's directory, its bookmarks first,
// under the exclusive image lock, waited for up to wait, never when zero
// (else it stays, for the next holder of the snapshot lock); one an
// export holds locked stays. name is the environment's compose name, the
// release's at cwd when empty (composeName).
func removeSnapshotDir(ctx context.Context, cwd, name string, p snapshotPaths, dir string, wait time.Duration) error {
	// An export reading it holds its directory locked (SnapshotExportScript):
	// it stays, never waited for.
	if d, err := os.Open(dir); err == nil {
		defer d.Close()
		if ok, _ := tryFlock(d, syscall.LOCK_EX); !ok {
			return errors.New("snapshot " + filepath.Base(dir) + " is being exported: it stays")
		}
	}
	// The image lock, exclusive, kept to the end.
	root, err := imagesDir()
	if err != nil {
		return err
	}
	unlock, err := imagesLock{root: root, how: syscall.LOCK_EX, bound: wait, now: wait == 0}.take(ctx, report.Default())
	switch {
	case errors.Is(err, errImagesBusy):
		return fmt.Errorf("%w: %s stays until the next snapshot", err, filepath.Base(dir))
	case err != nil:
		return fmt.Errorf("%w: %s stays", err, filepath.Base(dir))
	}
	defer unlock()
	set, err := serverImages(cwd, cmp.Or(name, composeName(cwd)), errOut)
	if err != nil {
		return err
	}
	if err := set.Remove(dir); err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

// removeSnapshot removes the snapshot id by hand (--snapshots remove),
// waiting for the server's images up to 10 minutes or until ctx ends; one a
// restore's mark names stays.
func removeSnapshot(ctx context.Context, cwd string, p snapshotPaths, id string) error {
	dir := filepath.Join(p.snaps, id)
	if !remote.ReleaseIDFormat.MatchString(id) || !fileExists(filepath.Join(dir, remote.SnapshotManifest)) {
		return report.Refused(errors.New("no snapshot " + id + ": nothing removed"))
	}
	marked, err := restoreMarked(p.base)
	if err != nil {
		return fmt.Errorf("%w: nothing removed", err)
	}
	if marked == id {
		return report.Refused(&report.Failure{Msg: "the restore of snapshot " + id + " did not complete: it stays until a restore completes", Remedies: restoreRemedies(cwd, id)})
	}
	report.Info("removing snapshot " + id)
	return removeSnapshotDir(ctx, cwd, "", p, dir, 10*time.Minute)
}

// runSnapshotsRemove is --snapshot-step remove <id>...: each snapshot removed in turn
// (removeSnapshot), then, once one went, the release snapshots whose release is gone, as a
// take's pruning removes them (counts need the environment's keeps, which only a take is sent).
// An operation of the activity log's (snapshot-remove), the ids asked on its start and the ids
// removed on its end, its record learning each as it goes: ok when all went; refused when none
// went and each was refused; busy, exit 75, when none went, none failed and a wait for the image
// lock gave up, since nothing changed; failed else. A signal or its session gone stops it
// between ids and ends its wait: cancelled before the first went, failed past it. Its prune, past
// the ids, has an interrupt of its own: one there ends its wait and skips the rest, which the
// next take, removal or --gc prunes, the removal ending by what went.
func runSnapshotsRemove(cwd string, p snapshotPaths, ids []string) int {
	ctx, stop := interruptible()
	defer stop()
	projectDir, _ := cli.FindProjectDir(cwd)
	op := startOp(projectDir, p.base, activity.KindSnapshotRemove, func(l *activity.Line) {
		for _, id := range ids {
			if remote.ReleaseIDFormat.MatchString(id) {
				l.Changed = append(l.Changed, id)
			}
		}
	})
	op.phase = phaseRemove
	// From here the record holds the ids removed, set as each goes: a removal cut, or ended by
	// whoever takes its record, names what went.
	op.set(func(l *activity.Line) { l.Changed = nil })
	r := removeAsked(ctx, ids, func(ctx context.Context, id string) error { return removeSnapshot(ctx, cwd, p, id) }, func(removed []string) {
		op.changed = true
		op.set(func(l *activity.Line) { l.Changed = slices.Clone(removed) })
	})
	removed := r.removed
	if r.cut {
		// Cancelled before the first went, failed past it, as any Go operation.
		return op.fail(fmt.Errorf("%w: %s", errInterrupted, removedWords(removed)))
	}
	// The release snapshots whose release is gone go with a removal that removed one of its own:
	// a refused or busy removal removes nothing. Every asked id tried, the prune is interruptible
	// on its own (an interrupt during the last id cuts nothing): a dead session never holds the
	// snapshot lock through its wait.
	if len(removed) > 0 {
		pctx, pstop := interruptible()
		pruneGone(p, (&snapshotRemoval{ctx: pctx, cwd: cwd, p: p, wait: 10 * time.Minute}).remove)
		pstop()
	}
	err, code := removalEnd(len(ids), removed, r.refusal, r.failure, r.wait)
	if err == nil {
		return op.ok()
	}
	return op.exit(err, code)
}

// asked is what a removal of asked ids did: the ids removed, whether an interrupt cut it, and its
// last refusal, failure and wait for the image lock that gave up, each said as it came.
type asked struct {
	removed                []string
	cut                    bool
	refusal, failure, wait error
}

// removeAsked removes each of ids through remove, in order, calling went with the ids removed so
// far after each: an interrupt (ctx) cuts it only between ids or in an id's removal that it made
// fail, never once the last id went.
func removeAsked(ctx context.Context, ids []string, remove func(context.Context, string) error, went func([]string)) asked {
	var r asked
	for _, id := range ids {
		if ctx.Err() != nil {
			r.cut = true
			break
		}
		err := remove(ctx, id)
		switch {
		case err == nil:
			r.removed = append(r.removed, id)
			went(r.removed)
			continue
		case ctx.Err() != nil:
			r.cut = true
			continue
		case errors.As(err, new(waitEnded)):
			r.wait = err
		case errors.As(err, new(*report.Refusal)):
			r.refusal = err
		default:
			r.failure = err
		}
		report.Fail(err)
	}
	return r
}

// removedWords says which snapshots a removal removed before it stopped.
func removedWords(removed []string) string {
	if len(removed) == 0 {
		return "nothing removed"
	}
	return "snapshots " + strings.Join(removed, ", ") + " removed"
}

// removalEnd is how a removal of asked snapshots that removed these ends, from its last
// refusal, failure and wait for the image lock that gave up: nil when all went; a failure, or
// with some gone a refusal or a wait, fails it whole; none gone, a wait is a give-up (75,
// nothing changed), else the refusal its own.
func removalEnd(asked int, removed []string, refusal, failure, wait error) (error, int) {
	switch {
	case len(removed) == asked:
		return nil, 0
	case failure != nil:
		return failure, 1
	case len(removed) > 0:
		return cmp.Or(wait, refusal), 1
	case wait != nil:
		return lockGaveUp(wait), remote.LockGaveUpExit
	}
	return refusal, 1
}

// snapshotList prints p's snapshots for SnapshotsScript, newest first:
// id, kind, release, taken, size in bytes, state.
func snapshotList(p snapshotPaths) {
	ents, _ := os.ReadDir(p.snaps)
	// A take runs while its holding file is there and the lock is held, as
	// --status reads it (SnapshotRunning): any other holder removed the
	// file of a take killed outright.
	busy := false
	if f, err := os.OpenFile(filepath.Join(p.base, remote.SnapshotLockFile), os.O_RDONLY, 0); err == nil {
		if fileExists(filepath.Join(p.base, remote.SnapshotHoldingFile)) {
			free, _ := tryFlock(f, syscall.LOCK_SH)
			busy = !free
		}
		f.Close()
	}
	var lines []string
	for _, e := range ents {
		id, tmp := strings.CutSuffix(e.Name(), ".tmp")
		if !e.IsDir() || !remote.ReleaseIDFormat.MatchString(id) {
			continue
		}
		dir := filepath.Join(p.snaps, e.Name())
		m, err := readManifest(dir)
		if err != nil {
			m = &manifest{}
		}
		bytes := treeBytes(dir)
		state := ""
		if tmp {
			state = "incomplete"
			if busy {
				state = "in progress"
			}
		}
		how := m.copy
		if m.imported {
			how = ""
		}
		lines = append(lines, strings.Join([]string{id, m.kind, m.release, m.taken, strconv.FormatInt(bytes, 10), state, how}, "\t"))
	}
	sort.Sort(sort.Reverse(sort.StringSlice(lines)))
	for _, l := range lines {
		fmt.Println(l)
	}
	// Whether a mirror is kept (root's: its size is not the deploy user's
	// to read), on a line of its own the snapshots' parsers skip.
	if _, err := os.Lstat(p.mirror); err == nil {
		fmt.Println("mirror\tkept")
	}
}

// treeBytes is the size of the regular files under dir, what it can read of them.
func treeBytes(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// manualSnapshots are the ids of p's manual snapshots, oldest first.
func manualSnapshots(p snapshotPaths) []string {
	ents, _ := os.ReadDir(p.snaps)
	var ids []string
	for _, e := range ents {
		if !e.IsDir() || !remote.ReleaseIDFormat.MatchString(e.Name()) {
			continue
		}
		if m, err := readManifest(filepath.Join(p.snaps, e.Name())); err == nil && m.kind == "manual" {
			ids = append(ids, e.Name())
		}
	}
	sort.Strings(ids)
	return ids
}
