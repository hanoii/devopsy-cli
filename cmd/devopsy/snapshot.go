package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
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

// A snapshot's steps on its server (remote.SnapshotScript holds the
// locks; the comments there say which each runs under). What a snapshot
// is: remote's package comment of SnapshotScript.

// snapshotPaths are where a snapshot's steps work: the environment's
// directory, where its snapshots go, and among them the mirror, when
// its takes keep one (takeMirror).
type snapshotPaths struct{ base, snaps, mirror string }

func snapshotPathsOf(cwd string) snapshotPaths {
	base := cmp.Or(os.Getenv(images.BaseEnv), filepath.Dir(cwd))
	snaps := snapshotsOf(base)
	return snapshotPaths{base: base, snaps: snaps, mirror: filepath.Join(snaps, remote.SnapshotMirror)}
}

// snapshotsOf is where the environment at base keeps its snapshots: what
// a script's prelude exports (images.SnapshotsEnv), else, outside one
// (--sync-exec), from the server's own
// settings as basePrelude finds it.
func snapshotsOf(base string) string {
	if snaps := os.Getenv(images.SnapshotsEnv); snaps != "" {
		return snaps
	}
	snaps := filepath.Join(base, "snapshots")
	if r, err := remote.ReleaseSettings(); err == nil && r.Snapshots.Root != "" {
		if rel, err := filepath.Rel(r.Root, base); err == nil && !strings.HasPrefix(rel, "..") {
			snaps = filepath.Join(r.Snapshots.Root, rel)
		}
	}
	return snaps
}

// snapshotTaken says id is taken, with the take's time when its script
// keeps a clock (a release's snapshot, part of the release, has none).
func snapshotTaken(id string) {
	report.Info(report.SinceEpoch("snapshot "+id+" taken", os.Getenv(remote.SnapshotSinceEnv)))
}

// takeMirror says whether a take keeps a mirror: its environment asks
// (remote.SnapshotMirrorEnv, snapshots: {mirror: true}) and the server
// does not turn mirrors off (its snapshots: {mirror: false}); refused
// says the server refused one asked for.
func takeMirror() (mirror, refused bool) {
	if os.Getenv(remote.SnapshotMirrorEnv) != "1" {
		return false, false
	}
	if r, err := remote.ReleaseSettings(); err == nil && r.Snapshots.MirrorsOff() {
		return false, true
	}
	return true, false
}

// fileText is path's content, "" when it cannot be read.
func fileText(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

// snapshotCheckCopy is snapshotCheck for the way the take copies d,
// saying it: a clone by reflinks, else the mirror or none, warned when
// the server refused a mirror asked for.
func snapshotCheckCopy(ctx context.Context, cwd string, p snapshotPaths, d *snapshotData) error {
	how := takeCopy(ctx, cwd, p, d)
	switch _, refused := takeMirror(); {
	case how == "reflink":
		report.Info("the data clones by reflinks: the services stop for the clone, seconds")
		// The clone shares the data's blocks only until the services write
		// over them, then takes room of its own on the data's filesystem
		// while the tars are made: said when that room is short.
		if data, err := duData(ctx, snapshotContainer(cwd, ""), d.dataSet); err == nil && freeBytes(p.clone()) < data {
			report.Warn(fmt.Sprintf("%s free beside %s of data at %s: the clone takes room as the services write while its tars are made", size(freeBytes(p.clone())), size(data), p.clone()))
		}
	case refused:
		report.Warn("this server keeps no snapshot mirrors (its snapshots: {mirror: false}): the services stay stopped while the tars are written")
	}
	return snapshotCheck(ctx, cwd, p, d, how == "mirror")
}

// snapshotClone, in the environment's own snapshots/ directory (the
// release root's filesystem, whatever the snapshot root), holds a take's
// reflink clone of the data while its tars are made: <id>/mnt, <id>/volumes
// and <id>/.devopsy-complete once the stopped pass completed it.
const snapshotClone = ".clone"

// clone is the clones' directory.
func (p snapshotPaths) clone() string { return filepath.Join(p.base, "snapshots", snapshotClone) }

// takeCopy is how a take copies d: reflink when every entry and volume
// clones into the clone's place by reflinks (reflinks), else mirror when
// it keeps one (takeMirror), else none. Reflinks need no mirror: a take
// that clones removes one left over.
func takeCopy(ctx context.Context, cwd string, p snapshotPaths, d *snapshotData) string {
	if snapshotReflinks(ctx, cwd, p, d) {
		return "reflink"
	}
	if mirror, _ := takeMirror(); mirror {
		return "mirror"
	}
	return "none"
}

// snapshotReflinks is reflinks into the take's clones' place.
func snapshotReflinks(ctx context.Context, cwd string, p snapshotPaths, d *snapshotData) bool {
	// Its image first: a server's first take has none yet.
	if len(d.entries)+len(d.volumes) == 0 || ensureUtilImage(ctx) != nil {
		return false
	}
	return reflinks(ctx, snapshotContainer(cwd, "-reflink"), p.clone(), d.dataSet)
}

// snapshotContainer is the container of a snapshot's step in the
// environment at cwd, named devopsy-snapshot-<compose name><suffix>
// (unique while it runs: every take and restore holds the snapshot lock;
// no name when suffix is ""), remote.TaskSnapshot.
func snapshotContainer(cwd, suffix string) container {
	return newContainer("snapshot", composeName(cwd), strings.TrimPrefix(suffix, "-"), remote.TaskSnapshot)
}

// snapshotCloneData clones d into the clone's <id> (cloneData), then
// marks it complete.
func snapshotCloneData(ctx context.Context, cwd string, p snapshotPaths, d *snapshotData, id string) error {
	dir := filepath.Join(p.clone(), id)
	if err := cloneData(ctx, snapshotContainer(cwd, "-"+id+"-clone"), dir, d.dataSet); err != nil {
		return err
	}
	err := os.WriteFile(filepath.Join(dir, remote.SnapshotComplete), []byte(id+"\n"), 0o600)
	// A project user's clone is the deploy user's: the door marks it.
	if errors.Is(err, fs.ErrPermission) {
		_, err = doorAnswered(true, maxPath, doorAskWait, "mark", dir, id)
	}
	return err
}

// snapshotRemoveClone removes the clone of id (every clone, id "").
func snapshotRemoveClone(ctx context.Context, cwd string, p snapshotPaths, id string) error {
	return removeClone(ctx, snapshotContainer(cwd, "-unclone"), filepath.Join(p.base, "snapshots"), filepath.Join(snapshotClone, id))
}

// removeMirror removes the environment's mirror, root's, as root: a take
// without one finds it left from when it had one.
func removeMirror(ctx context.Context, cwd string, p snapshotPaths) error {
	if _, err := os.Lstat(p.mirror); err != nil {
		return nil
	}
	report.Info("removing the snapshots' mirror: this environment keeps none (snapshots: {mirror: true} keeps one)")
	return dockerRun(ctx, snapshotContainer(cwd, "-unmirror"), "--network", "none", "-v", p.snaps+":/s", remote.UtilImage, "rm", "-rf", "/s/"+remote.SnapshotMirror)
}

// snapshotData is what a snapshot takes: every service with data, its
// entries of mnt (with whether each is a file) and its named volumes,
// whatever its copy label, excluded ones left out; only those there.
type snapshotData struct {
	dataSet
	services []cli.SyncService
	data     []cli.SyncService
}

func readSnapshotData(ctx context.Context, cwd string) (*snapshotData, error) {
	projectDir, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		return nil, err
	}
	d := &snapshotData{services: services}
	if d.mnt, err = dataMnt(projectDir); err != nil {
		return nil, fmt.Errorf("the project's mnt: %w", err)
	}
	for _, s := range services {
		if !s.HasData {
			continue
		}
		d.data = append(d.data, s)
		for _, e := range s.Dirs {
			fi, err := os.Stat(filepath.Join(d.mnt, e))
			if err != nil || slices.Contains(d.entries, e) {
				continue
			}
			d.entries = append(d.entries, e)
			if !fi.IsDir() {
				d.files = append(d.files, e)
			}
		}
		for _, v := range s.Volumes {
			if slices.ContainsFunc(d.volumes, func(x cli.Volume) bool { return x.Key == v.Key }) {
				continue
			}
			ok, err := volumeExists(ctx, v.Name)
			if err != nil {
				return nil, err
			}
			if ok {
				d.volumes = append(d.volumes, v)
			}
		}
	}
	sort.Strings(d.entries)
	sort.Slice(d.volumes, func(i, j int) bool { return d.volumes[i].Key < d.volumes[j].Key })
	return d, nil
}

// snapshotStepUsage is the hidden --snapshot-step's usage: every step it takes.
const snapshotStepUsage = remote.SnapshotStepFlag + " leftovers|check|mirror|stopped|list|remove|make-release|imported|check-fit|check-tars|restore-data|receive|release-check|release-stopped|release-tar|release-record|restored|tar ..."

// runSnapshotStep implements the hidden --snapshot-step <word>: leftovers,
// check, mirror, stopped <id> <release>, tar <id>.
func runSnapshotStep(cwd string, args []string) int {
	if len(args) == 0 {
		return usage(nil, cli.UsageError{Flag: remote.SnapshotStepFlag, Needs: "a step", Usage: snapshotStepUsage})
	}
	p := snapshotPathsOf(cwd)
	switch args[0] {
	case "leftovers":
		// A take's, its record (remote.SnapshotScript's) after it.
		if len(args) > 2 {
			return usage(nil, cli.WordsError(remote.SnapshotStepFlag, args, "leftovers", "[<record>]"))
		}
		// Signals caught, none cuts a settle (an end, a rename, a tar) halfway: it runs to its
		// end, and the take's script reads its watcher after it.
		_, stop := interruptible()
		defer stop()
		if err := snapshotLeftovers(cwd, p, strings.Join(args[1:], "")); err != nil {
			return failErr(err)
		}
		return 0
	case "check":
		ctx, stop := interruptible()
		defer stop()
		d, err := readSnapshotData(ctx, cwd)
		if err != nil {
			return failCheck(interrupted(ctx, err))
		}
		if err := snapshotCheckCopy(ctx, cwd, p, d); err != nil {
			return failCheck(interrupted(ctx, err))
		}
		return 0
	case "mirror":
		ctx, stop := interruptible()
		defer stop()
		d, err := readSnapshotData(ctx, cwd)
		if err != nil {
			return failErr(interrupted(ctx, err))
		}
		if takeCopy(ctx, cwd, p, d) != "mirror" {
			// No first pass: the stopped one clones the data or writes the
			// tars.
			if err := removeMirror(ctx, cwd, p); err != nil {
				return failErr(fmt.Errorf("removing the snapshots' mirror: %w", interrupted(ctx, err)))
			}
			return 0
		}
		_ = os.Remove(filepath.Join(p.mirror, remote.SnapshotComplete))
		if err := copyMirror(ctx, p, d, snapshotContainer(cwd, "-mirror")); err != nil {
			return failErr(interrupted(ctx, err))
		}
		return 0
	case "stopped":
		if len(args) != 3 {
			return usage(nil, cli.WordsError(remote.SnapshotStepFlag, args, "stopped", "<id>", "<release>"))
		}
		return snapshotStopped(cwd, p, args[1], args[2], "")
	case "list":
		snapshotList(p)
		return 0
	case "remove":
		if len(args) < 2 {
			return usage(nil, cli.WordsError(remote.SnapshotStepFlag, args, "remove", "<id>..."))
		}
		return runSnapshotsRemove(cwd, p, args[1:])
	case "make-release":
		if len(args) != 3 {
			return usage(nil, cli.WordsError(remote.SnapshotStepFlag, args, "make-release", "<snapshot>", "<release>"))
		}
		// A check's exit: its refusals come before anything is made (failCheck).
		if err := snapshotMakeRelease(cwd, p, args[1], args[2]); err != nil {
			return failCheck(err)
		}
		return 0
	case "imported":
		if len(args) != 2 {
			return usage(nil, cli.WordsError(remote.SnapshotStepFlag, args, "imported", "<directory>"))
		}
		// The new id on stdout, for its script's activity; a failure by its kind (failCheck).
		id, err := snapshotImported(cwd, p, args[1])
		if err != nil {
			return failCheck(err)
		}
		fmt.Println(id)
		return 0
	case "check-fit":
		if len(args) != 2 {
			return usage(nil, cli.WordsError(remote.SnapshotStepFlag, args, "check-fit", "<snapshot>"))
		}
		if err := snapshotCheckFit(cwd, p, args[1]); err != nil {
			return failCheck(err)
		}
		return 0
	case "restore-look":
		look := map[string]bool{}
		for _, a := range args[min(len(args), 2):] {
			if a != "with-env" && a != "no-code" && a != "env" || look[a] {
				look = nil
				break
			}
			look[a] = true
		}
		if len(args) < 2 || look == nil {
			return usage(nil, cli.WordsError(remote.SnapshotStepFlag, args, "restore-look", "<snapshot>", "[with-env]", "[no-code]", "[env]"))
		}
		if look["env"] {
			// The snapshot's source and the difference alone, at no cost: before a refusal
			// that --with-env may change, and before a restore's first step where no
			// look before its question said them (remote.RestoreSaidEnv).
			restoreSays(cwd, p, args[1], look["with-env"], look["no-code"])
			return 0
		}
		return restoreLook(cwd, p, args[1], look["with-env"], look["no-code"])
	case "check-tars":
		if len(args) != 2 {
			return usage(nil, cli.WordsError(remote.SnapshotStepFlag, args, "check-tars", "<snapshot>"))
		}
		if err := snapshotCheckTars(cwd, p, args[1], true); err != nil {
			return failCheck(err)
		}
		return 0
	case "restore-data":
		if len(args) != 3 && (len(args) != 4 || args[3] != "no-code") {
			return usage(nil, cli.WordsError(remote.SnapshotStepFlag, args, "restore-data", "<snapshot>", "<release>", "[no-code]"))
		}
		return snapshotRestoreData(cwd, p, args[1], args[2], len(args) == 4)
	case "receive":
		if len(args) != 2 {
			return usage(nil, cli.WordsError(remote.SnapshotStepFlag, args, "receive", "<directory>"))
		}
		if err := snapshotReceive(os.Stdin, args[1]); err != nil {
			code := failErr(err)
			if errors.As(err, new(sessionEnded)) {
				return remote.SnapshotReceiveCutExit
			}
			return code
		}
		return 0
	case "release-check":
		// Before a release's fetch: whether it takes the snapshot of what
		// it replaces (remote.SnapshotSkippedExit: skipped, said), and whether it would fit. It
		// holds the snapshot lock: what a take or a detached tar killed
		// outright left is settled first, as a manual take's leftovers.
		ctx, stop := interruptible()
		defer stop()
		if err := snapshotLeftovers(cwd, p, ""); err != nil {
			report.SayErr(report.WarnLevel, fmt.Errorf("a leftover snapshot: %w", err))
		}
		if readMark(p.base) != nil {
			report.Info("no release snapshot: the environment is marked, and a snapshot of its data would restore as complete")
			return remote.SnapshotSkippedExit
		}
		d, err := readSnapshotData(ctx, cwd)
		if err != nil {
			return failCheck(interrupted(ctx, err))
		}
		if len(d.data) == 0 {
			report.Info("no release snapshot: no service has data (" + cli.DataLabel + "=true)")
			return remote.SnapshotSkippedExit
		}
		if err := snapshotCheckCopy(ctx, cwd, p, d); err != nil {
			return failCheck(interrupted(ctx, err))
		}
		return 0
	case "release-stopped":
		if len(args) != 4 {
			return usage(nil, cli.WordsError(remote.SnapshotStepFlag, args, "release-stopped", "<id>", "<release>", "<next release>"))
		}
		return snapshotStopped(cwd, p, args[1], args[2], args[3])
	case "release-tar":
		// Detached, after a release's stopped pass: the tars from the
		// mirror (a take without one wrote them already), then, once the
		// activation (pid) ended, the pruning, which needs the image lock
		// it held. An operation of the activity log's (release-snapshot), in
		// the activation's op, started while that still holds the release
		// lock; a pruning that fails leaves it ok, its notes said.
		if len(args) != 3 {
			return usage(nil, cli.WordsError(remote.SnapshotStepFlag, args, "release-tar", "<id>", "<pid>"))
		}
		signal.Ignore(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
		id := args[1]
		projectDir, _ := cli.FindProjectDir(cwd)
		op := startOp(projectDir, p.base, activity.KindReleaseSnapshot, func(l *activity.Line) {
			l.Snapshot = id
			for _, dir := range []string{id + ".tmp", id} {
				if m, err := readManifest(filepath.Join(p.snaps, dir)); err == nil {
					l.Release = m.release
					break
				}
			}
		})
		op.phase = phaseTar
		if err := snapshotTar(cwd, p, id); err != nil {
			return op.fail(err)
		}
		if pid, err := strconv.Atoi(args[2]); err == nil {
			for start := time.Now(); syscall.Kill(pid, 0) == nil && time.Since(start) < time.Hour; time.Sleep(time.Second) {
			}
		}
		// The release current is now (the activation's or the one it went
		// back to): what its run step left of the record is no take's.
		pruneSnapshots(p, snapshotRemover(filepath.Join(p.base, "current"), p, 10*time.Minute))
		return op.ok()
	case "release-record":
		// After a release's switch (live): its snapshot's lines become
		// the release's own stop lines, which a settle never starts; once
		// its run step ended (done), they go: the run step, or the restart
		// of the release before, started them.
		if len(args) != 3 || (args[1] != "live" && args[1] != "done") {
			return usage(nil, cli.WordsError(remote.SnapshotStepFlag, args, "release-record", "live|done", "<next release>"))
		}
		if err := releaseRecord(cwd, args[1], args[2]); errors.Is(err, errLeftDown) {
			return remote.LeftDownExit
		} else if err != nil {
			return failErr(err)
		}
		return 0
	case "restored":
		if len(args) != 2 {
			return usage(nil, cli.WordsError(remote.SnapshotStepFlag, args, "restored", "<snapshot>"))
		}
		if err := snapshotRestored(cwd, p, args[1]); errors.Is(err, errLeftDown) {
			return remote.LeftDownExit
		} else if err != nil {
			return failErr(err)
		}
		return 0
	case "tar":
		if len(args) != 2 {
			return usage(nil, cli.WordsError(remote.SnapshotStepFlag, args, "tar", "<id>"))
		}
		// Past the stopped pass nothing interrupts it: a signal, a session
		// gone (its writes go to the snapshot log).
		signal.Ignore(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
		if err := snapshotTar(cwd, p, args[1]); err != nil {
			return failErr(err)
		}
		pruneSnapshots(p, snapshotRemover(cwd, p, 0))
		return 0
	}
	return usage(nil, cli.UsageError{Flag: remote.SnapshotStepFlag, Word: args[0], Usage: snapshotStepUsage})
}

// snapshotCheck refuses, before anything stops: nothing with data, a
// service with data writing a bind from outside the project (no copy or
// snapshot carries it), one with data and no entry of mnt or named
// volume (a database in an anonymous volume, copied by its scripts: a
// snapshot would hold nothing of it and restore as complete; one whose
// exclude label leaves nothing chose so), and too little space for the
// mirror and the tars, the data measured as root in the util image
// (volumes are root's).
func snapshotCheck(ctx context.Context, cwd string, p snapshotPaths, d *snapshotData, mirror bool) error {
	if len(d.data) == 0 {
		return report.Refused(errors.New("nothing to snapshot: no service has data (" + cli.DataLabel + "=true)"))
	}
	var bad []string
	for _, s := range d.data {
		for _, b := range s.OutsideBinds {
			bad = append(bad, fmt.Sprintf("%s has data and mounts %s writable, from outside the project: a snapshot cannot hold it", s.Name, b))
		}
		if len(s.Dirs)+len(s.Volumes)+len(s.Excluded) == 0 {
			bad = append(bad, fmt.Sprintf("%s has data (%s=true) and mounts no entry of mnt or named volume: a snapshot would hold nothing of it", s.Name, cli.DataLabel))
		}
	}
	if len(bad) > 0 {
		return report.Refused(&report.Failure{Msg: "no snapshot taken", Details: bad, Remedies: []report.Remedy{report.Fix("mount its data from ./mnt/<name> or a named volume, or that path read-only (:ro), or label a service without data " + cli.DataLabel + "=false")}})
	}
	if err := ensureUtilImage(ctx); err != nil {
		return err
	}
	data, err := duData(ctx, snapshotContainer(cwd, ""), d.dataSet)
	if err != nil {
		return err
	}
	// The tars at most the data again (compressed, usually far less), and
	// a mirror, kept among the snapshots, what it lacks; a tenth more
	// each, a margin.
	need := data * 11 / 10
	if mirror {
		mirrored, err := duDirs(ctx, snapshotContainer(cwd, ""), p.mirror)
		if err != nil {
			return err
		}
		need += max(data-mirrored, 0) * 11 / 10
	}
	if free := freeBytes(p.snaps); free < need {
		return report.Refused(&report.Failure{Msg: fmt.Sprintf("not enough space for a snapshot at %s: %s needed (the data is %s), %s free: nothing stopped", p.snaps, size(need), size(data), size(free)),
			Remedies: []report.Remedy{report.Fix("make room there: remove snapshots it no longer needs (--snapshots lists them, --snapshots remove removes one), or move the server's snapshots: root to a larger disk")}})
	}
	return nil
}

// duData is the size of d's entries and volumes, in bytes, from du -sk
// as root in the util image, in the container c.
func duData(ctx context.Context, c container, d dataSet) (int64, error) {
	if len(d.entries)+len(d.volumes) == 0 {
		return 0, nil
	}
	run := []string{"-v", d.mnt + ":/m:ro"}
	paths := []string{}
	for _, e := range d.entries {
		paths = append(paths, "/m/"+e)
	}
	for _, v := range d.volumes {
		run = append(run, "-v", v.Name+":/v/"+v.Key+":ro")
		paths = append(paths, "/v/"+v.Key)
	}
	return du(ctx, c, run, paths)
}

// duDirs is the size of dirs that exist, as duData measures.
func duDirs(ctx context.Context, c container, dirs ...string) (int64, error) {
	var run, paths []string
	for i, dir := range dirs {
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		run = append(run, "-v", dir+":/d"+strconv.Itoa(i)+":ro")
		paths = append(paths, "/d"+strconv.Itoa(i))
	}
	if len(paths) == 0 {
		return 0, nil
	}
	return du(ctx, c, run, paths)
}

func du(ctx context.Context, c container, mounts, paths []string) (int64, error) {
	args := append(append(append(append([]string{"run", "--rm"}, c.runArgs()...), "--network", "none"), mounts...), append([]string{remote.UtilImage, "du", "-sk"}, paths...)...)
	trace(append([]string{"docker"}, args...))
	out, err := exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		return 0, fmt.Errorf("measuring the data (du): %w", err)
	}
	var total int64
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		k, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("measuring the data (du): %q", line)
		}
		total += k * 1024
	}
	return total, nil
}

func freeBytes(dir string) int64 {
	var st syscall.Statfs_t
	for d := dir; ; d = filepath.Dir(d) {
		if err := syscall.Statfs(d, &st); err == nil {
			return int64(st.Bavail) * int64(st.Bsize)
		}
		if d == filepath.Dir(d) {
			return 0
		}
	}
}

// size is n bytes for people.
func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f kB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// copyMirror rsyncs d into the mirror (mnt/<entry>, volumes/<key>), as
// a sync does (rsyncEntry, rsyncVolume: --delete, so the mirror ends
// equal), and removes what the mirror has that d no longer does. Run
// twice by a take: while everything runs, then stopped.
func copyMirror(ctx context.Context, p snapshotPaths, d *snapshotData, c container) error {
	mnt, vols := filepath.Join(p.mirror, "mnt"), filepath.Join(p.mirror, "volumes")
	if err := os.MkdirAll(mnt, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(vols, 0o700); err != nil {
		return err
	}
	var stale []string
	for _, dir := range []string{mnt, vols} {
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			keep := slices.Contains(d.entries, e.Name())
			if dir == vols {
				keep = slices.ContainsFunc(d.volumes, func(v cli.Volume) bool { return v.Key == e.Name() })
			}
			if !keep {
				stale = append(stale, "/m/"+filepath.Base(dir)+"/"+e.Name())
			}
		}
	}
	if len(stale) > 0 {
		if err := dockerRun(ctx, c.with("-stale"), append([]string{"--network", "none", "-v", p.mirror + ":/m", remote.UtilImage, "rm", "-rf"}, stale...)...); err != nil {
			return fmt.Errorf("the mirror's old entries: %w", err)
		}
	}
	for i, e := range d.entries {
		if err := rsyncEntry(ctx, c.with(fmt.Sprintf("-%d", i)), d.mnt, mnt, e, slices.Contains(d.files, e)); err != nil {
			return err
		}
	}
	for i, v := range d.volumes {
		dst := filepath.Join(vols, v.Key)
		if err := os.MkdirAll(dst, 0o700); err != nil {
			return err
		}
		if err := rsyncVolume(ctx, c.with(fmt.Sprintf("-v%d", i)), v.Name+":/src/"+v.Key+":ro", dst+":/dst/"+v.Key, v.Key); err != nil {
			return err
		}
	}
	return nil
}

// snapshotStopped is a take's stopped pass, under the release, sync and
// snapshot locks: what a killed take left settled first, every service
// with data and what depends on it stopped (recorded as snapshot <id>
// lines), the mirror brought in line, the services started again and
// waited for until healthy; then, nothing stopped any more, the
// snapshot's directory (<id>.tmp) with the release's code and listing,
// the manifest, the environment's variables and image history, and the
// release's images bookmarked for it. A signal or a session gone before
// the services are back cancels it, the services started again.
func snapshotStopped(cwd string, p snapshotPaths, id, rel, next string) int {
	ctx, stopSig := interruptible()
	defer stopSig()
	if err := settleStops(cwd, p.base); err != nil {
		return failErr(err)
	}
	d, err := readSnapshotData(ctx, cwd)
	if err != nil {
		return failErr(err)
	}
	// Stopped: the services with data, and any service writing what the
	// take copies, a label or not (a worker writing the app's entry), as
	// a restore stops what writes what it restores; a service that only
	// reads it runs on.
	var names []string
	for _, s := range d.services {
		writes := slices.ContainsFunc(s.Writable, func(e string) bool { return slices.Contains(d.entries, e) }) ||
			slices.ContainsFunc(s.Volumes, func(v cli.Volume) bool {
				return slices.ContainsFunc(d.volumes, func(x cli.Volume) bool { return x.Key == v.Key })
			})
		if s.HasData || writes {
			names = append(names, s.Name)
		}
	}
	set := cli.WithDependents(d.services, names, "snapshot")
	how := takeCopy(ctx, cwd, p, d)
	mirror := how == "mirror"
	tmp := filepath.Join(p.snaps, id+".tmp")
	// What it stops it starts again on the same data: refused before
	// anything stops when that start would be (checkStartBinds), never
	// after (review: the services stayed down, the snapshot lost). A
	// release snapshot's are started by the new release's run step,
	// under its code: judged by that code (review: the old one's refused
	// a release that dropped the bind).
	gated := cwd
	if next != "" {
		gated = filepath.Join(next, remote.CodeDir)
	}
	if err := gateBeforeStop(cwd, gated, set); err != nil {
		return failErr(err)
	}
	stopped, restore, err := stopSetFor(cwd, set, true, id)
	switch {
	case err != nil:
	case how == "reflink":
		// A clone by reflinks: seconds whatever the size; the tars after.
		// One that fails though the check passed (another filesystem
		// mounted inside an entry, a file that will not reflink) falls back
		// to the tars from the data, stopped already, never failing every
		// take there.
		if err = snapshotCloneData(ctx, cwd, p, d, id); err != nil && ctx.Err() == nil {
			report.Default().Sayf(report.WarnLevel, "%v: writing the tars instead, the services stopped", err)
			_ = snapshotRemoveClone(context.Background(), cwd, p, id)
			how = "none"
			err = dataTars(ctx, cwd, d, tmp, id)
			if err == nil {
				err = os.WriteFile(filepath.Join(tmp, snapshotTarredFile), nil, 0o600)
			}
		}
	case mirror:
		err = copyMirror(ctx, p, d, snapshotContainer(cwd, "-stopped"))
		if err == nil {
			err = os.WriteFile(filepath.Join(p.mirror, remote.SnapshotComplete), []byte(id+"\n"), 0o600)
		}
	default:
		// No mirror: the tars, from the stopped data, are the downtime.
		report.Info("writing snapshot " + id + "'s tars, the services stopped")
		err = dataTars(ctx, cwd, d, tmp, id)
		if err == nil {
			// Its tars are complete: a take cut before its rename is
			// finished by the next (snapshotLeftovers), a mirror take's
			// .tmp, whose tars come after its manifest, never.
			err = os.WriteFile(filepath.Join(tmp, snapshotTarredFile), nil, 0o600)
		}
	}
	undo := func() {
		_ = os.Remove(filepath.Join(p.mirror, remote.SnapshotComplete))
		switch how {
		case "reflink":
			_ = snapshotRemoveClone(context.Background(), cwd, p, id)
		case "none":
			_ = os.RemoveAll(tmp)
		}
	}
	// A release's snapshot (next, the release that replaces rel) leaves
	// them stopped: the release's run step starts them under its code.
	if next == "" || err != nil {
		if rerr := restore(); rerr != nil {
			undo()
			if err != nil {
				report.Fail(err)
			}
			return failErr(fmt.Errorf("%w: no snapshot taken", rerr))
		}
	}
	if err != nil {
		undo()
		if ctx.Err() != nil {
			return failErr(fmt.Errorf("%w: no snapshot taken, the services started again", errInterrupted))
		}
		return failErr(fmt.Errorf("%w: no snapshot taken", err))
	}
	// The mirror, or the tars, hold the snapshot: from here on nothing
	// interrupts.
	stopSig()
	signal.Ignore(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	kind := "manual"
	if next != "" {
		kind = "release"
		// What it left stopped, for the release to clear once its run step
		// ended (release-record done).
		if err := os.WriteFile(filepath.Join(next, releaseStoppedFile), []byte(strings.Join(stopped, "\n")+"\n"), 0o644); err != nil {
			return failErr(err)
		}
	}
	// Complete without a mirror or a clone (its tars written, snapshotTarredFile), it stays
	// <id>.tmp all the same: the tar step renames it, so a take cut from here, or cancelled by its
	// watcher before its disarm, leaves a .tmp the next leftovers finish, whatever its copy.
	if err := writeSnapshotDir(cwd, p, d, tmp, id, rel, kind, how); err != nil {
		return failErr(err)
	}
	return 0
}

// releaseOwnFiles are a release's files a snapshot never takes: its logs and the tokens that prove
// the server's and the snapshot's (the session user's alone, never to leave the server in an
// export), and its tools (images.ToolsFile), which a tar would carry as anyone's word.
var releaseOwnFiles = []string{remote.LogFile, remote.ServerLogFile, remote.SnapshotLogFile, remote.ProofsFile, images.ToolsFile}

// writeSnapshotDir makes the snapshot's directory tmp but its tars.
func writeSnapshotDir(cwd string, p snapshotPaths, d *snapshotData, tmp, id, rel, kind, how string) error {
	if err := os.MkdirAll(filepath.Join(tmp, remote.SnapshotData), 0o700); err != nil {
		return err
	}
	// The release but its own files (releaseOwnFiles): a snapshot bookmarks its listing alone.
	if out, err := exec.Command("cp", "-a", filepath.Join(rel, remote.CodeDir), filepath.Join(tmp, remote.CodeDir)).CombinedOutput(); err != nil {
		return fmt.Errorf("copying the release's code: %w %s", err, out)
	}
	files, _ := os.ReadDir(rel)
	for _, f := range files {
		if f.IsDir() || !f.Type().IsRegular() || slices.Contains(releaseOwnFiles, f.Name()) {
			continue
		}
		if err := copyFile(filepath.Join(rel, f.Name()), filepath.Join(tmp, f.Name())); err != nil {
			return err
		}
	}
	for from, to := range map[string]string{
		filepath.Join(p.base, "shared", ".env"):        "shared.env",
		filepath.Join(p.base, "shared", "inherit.env"): "inherit.env",
		filepath.Join(p.base, images.HistoryFile):      "data-images",
	} {
		if fileExists(from) {
			if err := copyFile(from, filepath.Join(tmp, remote.SnapshotData, to)); err != nil {
				return err
			}
		}
	}
	var m strings.Builder
	fmt.Fprintf(&m, "format\t%s\nkind\t%s\nrelease\t%s\ntaken\t%s\ncopy\t%s\n", remote.SnapshotFormat, kind, filepath.Base(rel), time.Now().UTC().Format(time.RFC3339), how)
	for _, s := range d.data {
		var es []string
		for _, e := range s.Dirs {
			if slices.Contains(d.entries, e) {
				es = append(es, e)
			}
		}
		var vs []string
		for _, v := range s.Volumes {
			if slices.ContainsFunc(d.volumes, func(x cli.Volume) bool { return x.Key == v.Key }) {
				vs = append(vs, v.Key)
			}
		}
		fmt.Fprintf(&m, "service\t%s\t%s\t%s\t%s\n", s.Name, s.Copy, strings.Join(es, " "), strings.Join(vs, " "))
	}
	for _, e := range d.entries {
		kind := "dir"
		if slices.Contains(d.files, e) {
			kind = "file"
		}
		fmt.Fprintf(&m, "entry\t%s\t%s\n", e, kind)
	}
	for _, v := range d.volumes {
		fmt.Fprintf(&m, "volume\t%s\t%s\n", v.Key, v.Name)
	}
	set, err := serverImages(cwd, composeName(cwd), errOut)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, remote.SnapshotData, "images"), []byte(set.SnapshotData(p.base, rel)), 0o600); err != nil {
		return err
	}
	unlock, err := imagesShared(context.Background())
	if err != nil {
		return err
	}
	err = set.BookmarkFrom(tmp, rel)
	unlock()
	if err != nil {
		return fmt.Errorf("bookmarking the release's images: %w", err)
	}
	// The manifest last: a .tmp with one is complete but for its tars,
	// which a take cut off after its stopped pass leaves to the next
	// (snapshotLeftovers); without one it is removed, its bookmarks too.
	return os.WriteFile(filepath.Join(tmp, remote.SnapshotManifest), []byte(m.String()), 0o600)
}

func copyFile(from, to string) error {
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, data, 0o600)
}

// manifest is a snapshot's manifest, read.
type manifest struct {
	// copy is how the take copied the data: reflink, mirror or none;
	// imported, a snapshot taken elsewhere.
	format, kind, release, taken, copy string
	imported                           bool
	entries, files                     []string
	volumes                            map[string]string
	// services are its services with data, each with its entries and
	// volumes' keys.
	services []manifestService
}

type manifestService struct {
	name             string
	entries, volumes []string
}

func readManifest(dir string) (*manifest, error) {
	f, err := os.Open(filepath.Join(dir, remote.SnapshotManifest))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	m := &manifest{volumes: map[string]string{}}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fs := strings.Split(sc.Text(), "\t")
		switch {
		case fs[0] == "format" && len(fs) > 1:
			m.format = fs[1]
		case fs[0] == "copy" && len(fs) > 1:
			m.copy = fs[1]
		case fs[0] == "imported":
			m.imported = true
		case fs[0] == "kind" && len(fs) > 1:
			m.kind = fs[1]
		case fs[0] == "release" && len(fs) > 1:
			m.release = fs[1]
		case fs[0] == "taken" && len(fs) > 1:
			m.taken = fs[1]
		case fs[0] == "entry" && len(fs) > 2:
			m.entries = append(m.entries, fs[1])
			if fs[2] == "file" {
				m.files = append(m.files, fs[1])
			}
		case fs[0] == "volume" && len(fs) > 2:
			m.volumes[fs[1]] = fs[2]
		case fs[0] == "service" && len(fs) > 4:
			m.services = append(m.services, manifestService{name: fs[1], entries: strings.Fields(fs[3]), volumes: strings.Fields(fs[4])})
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	// An imported snapshot's manifest is anyone's: what it names becomes
	// paths and volume mounts as root.
	for _, n := range append(slices.Clone(m.entries), slices.Collect(maps.Keys(m.volumes))...) {
		if n == "" || n == "." || n == ".." || strings.ContainsAny(n, "/\\ \t\n\r") {
			return nil, fmt.Errorf("%s names %q: no entry of mnt or volume key", filepath.Join(dir, remote.SnapshotManifest), n)
		}
	}
	return m, nil
}

// snapshotTar makes a snapshot's tars from the mirror, one .tar.zst per
// entry and volume (tarInto), then renames <id>.tmp into place: only
// then is it a snapshot. A take without a mirror or a clone wrote its tars
// while stopped (dataTars, snapshotTarredFile): it is only renamed.
func snapshotTar(cwd string, p snapshotPaths, id string) error {
	if fileExists(filepath.Join(p.snaps, id, remote.SnapshotManifest)) {
		return nil
	}
	tmp := filepath.Join(p.snaps, id+".tmp")
	if fileExists(filepath.Join(tmp, snapshotTarredFile)) {
		if err := os.Rename(tmp, filepath.Join(p.snaps, id)); err != nil {
			return err
		}
		snapshotTaken(id)
		return nil
	}
	m, err := readManifest(tmp)
	if err != nil {
		return fmt.Errorf("snapshot %s's manifest: %w", id, err)
	}
	ctx := context.Background()
	if err := ensureUtilImage(ctx); err != nil {
		return err
	}
	name := snapshotContainer(cwd, "-"+id+"-tar")
	// From its clone when it has one, else from the mirror.
	clone := filepath.Join(p.clone(), id)
	cloned := strings.TrimSpace(fileText(filepath.Join(clone, remote.SnapshotComplete))) == id
	mount := []string{"-v", p.mirror + ":/m:ro"}
	if cloned {
		mount = []string{"-v", clone + ":/m:ro"}
	}
	for _, e := range m.entries {
		report.Info("snapshot " + id + ": mnt/" + e)
		if err := tarInto(ctx, name, filepath.Join(tmp, remote.SnapshotData, "mnt."+e+".tar.zst"), mount, "mnt", e); err != nil {
			return err
		}
	}
	for _, k := range slices.Sorted(maps.Keys(m.volumes)) {
		report.Info("snapshot " + id + ": the volume " + k)
		if err := tarInto(ctx, name, filepath.Join(tmp, remote.SnapshotData, "volume."+k+".tar.zst"), mount, "volumes", k); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, filepath.Join(p.snaps, id)); err != nil {
		return err
	}
	if cloned {
		if err := snapshotRemoveClone(ctx, cwd, p, id); err != nil {
			report.SayErr(report.WarnLevel, fmt.Errorf("removing snapshot %s's clone: %w", id, err))
		}
	}
	snapshotTaken(id)
	return nil
}

// dataTars writes a take's tars into tmp from d itself, its services
// stopped: a take without a mirror. The data's entries and volumes are
// mounted read-only where the mirror has them (/m/mnt, /m/volumes/<key>),
// so the tars are the same.
func dataTars(ctx context.Context, cwd string, d *snapshotData, tmp, id string) error {
	if err := os.MkdirAll(filepath.Join(tmp, remote.SnapshotData), 0o700); err != nil {
		return err
	}
	if err := ensureUtilImage(ctx); err != nil {
		return err
	}
	name := snapshotContainer(cwd, "-"+id+"-tar")
	for _, e := range d.entries {
		report.Info("snapshot " + id + ": mnt/" + e)
		if err := tarInto(ctx, name, filepath.Join(tmp, remote.SnapshotData, "mnt."+e+".tar.zst"), []string{"-v", d.mnt + ":/m/mnt:ro"}, "mnt", e); err != nil {
			return err
		}
	}
	for _, v := range d.volumes {
		report.Info("snapshot " + id + ": the volume " + v.Key)
		if err := tarInto(ctx, name, filepath.Join(tmp, remote.SnapshotData, "volume."+v.Key+".tar.zst"), []string{"-v", v.Name + ":/m/volumes/" + v.Key + ":ro"}, "volumes", v.Key); err != nil {
			return err
		}
	}
	return nil
}

// tarInto writes file, the tar of /m/<dir>/<entry> compressed, from a
// util container (c) with mounts, under nice, as root (the mirror and
// the volumes are root's), into file's directory mounted, then gives it to
// the deploy user (0600). Never through the container's stdout: Docker's
// stream ran at about 12 MB/s on a small server where the same tar to a
// file took a tenth of the time (measured on DigitalOcean, 2026-10-26).
func tarInto(ctx context.Context, c container, file string, mounts []string, dir, entry string) error {
	args := append(append([]string{"--network", "none"}, mounts...), "-v", filepath.Dir(file)+":/o", remote.UtilImage,
		// Only files, directories and links, as the mirror's rsync --no-D:
		// a FIFO or a device node is nothing a restore takes (tarTypes).
		// Hard links as files of their own (--hard-dereference), as the
		// mirror's rsync (no -H) makes them: a restore refuses a hard link
		// to a symbolic link (tarLinks), and every take's tars are alike.
		// Holes stay holes (--sparse): a database's punched pages came back
		// as zeros, more disk than the data took.
		"sh", "-c", snapshotTarScript,
		"sh", dir, entry, filepath.Base(file), fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()))
	if err := dockerRun(ctx, c, args...); err != nil {
		_ = os.Remove(file)
		return fmt.Errorf("the tar of %s/%s: %w", dir, entry, err)
	}
	return nil
}

// snapshotTarredFile, in a take's <id>.tmp, says its tars, written
// while stopped, are complete (a take without a mirror).
const snapshotTarredFile = "devopsy-tarred"

// releaseStoppedFile, in a release that took a snapshot of the one it
// replaced, names what its stopped pass left stopped (release-record).
const releaseStoppedFile = "devopsy-snapshot-stopped"
