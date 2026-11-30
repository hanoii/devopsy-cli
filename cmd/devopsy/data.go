package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// --export and --import: one service's data, the way its devopsy.data
// copy label says (custom through the data capability's export and
// import, volumes as a tar of its entries of mnt), without a target or in a
// target's current release (ExportScript, ImportScript run the same code there),
// with what devopsy.data.stop says stopped meanwhile (cli.DataStops).

// dataService finds name among services, with data a copy carries: a
// service without any, or whose copy is none, has nothing to move.
func dataService(services []cli.SyncService, name string) (cli.SyncService, error) {
	s, ok := cli.SyncFind(services, name)
	switch {
	case !ok:
		var names []string
		for _, s := range services {
			if s.Copies() {
				names = append(names, s.Name)
			}
		}
		msg := "no service " + name + " in the project"
		if len(names) > 0 {
			msg += " (with data a copy carries: " + strings.Join(names, ", ") + ")"
		}
		return s, errors.New(msg)
	case !s.HasData:
		return s, fmt.Errorf("%s has no data: label it %s=true (its entries of mnt are copied; %s=%s for the data capability's scripts)", name, cli.DataLabel, cli.DataCopyLabel, cli.CopyCustom)
	case !s.Copies():
		return s, fmt.Errorf("%s has data no copy carries (%s=%s): %s and %s leave it out", name, cli.DataCopyLabel, cli.CopyNone, cli.ExportFlag, cli.ImportFlag)
	}
	return s, nil
}

// gateBeforeStop is the start gate (checkStartBinds) of the code at judged
// for what of set runs at cwd, before a flow stops it to start it again:
// nothing when none of it runs, which it neither stops nor starts
// (review: a read of the data was refused for a start that never came).
func gateBeforeStop(cwd, judged string, set []cli.Stopped) error {
	up, err := upServices(cwd)
	if err != nil || len(intersect(cli.StoppedNames(set), up)) == 0 {
		return nil
	}
	return checkStartBinds(judged)
}

// stopSet stops what of set runs, in one docker compose stop, so Compose
// orders it (dependents first), saying what and why, and returns what it
// stopped and what brings those back (started, then waited for until
// healthy). With record (on a target), each gets a stop line in the
// record (syncState) before anything stops, and the restore puts the
// record back as it was: a devopsy killed after the stop leaves the
// record, which the next complete import, --resolved or sync restores.
func stopSet(cwd string, set []cli.Stopped, record bool) (stopped []string, restore func() error, err error) {
	return stopSetFor(cwd, set, record, "")
}

// stopSetFor is stopSet, recording each as a snapshot's line (snapshot
// <id> <name>) with snapshot: what a take killed outright leaves for the
// next settle to start (settleStops), inside a release's activation too,
// which keeps its own stop lines down.
func stopSetFor(cwd string, set []cli.Stopped, record bool, snapshot string) (stopped []string, restore func() error, err error) {
	restore = func() error { return nil }
	if len(set) == 0 {
		return nil, restore, nil
	}
	up, err := upServices(cwd)
	if err != nil {
		return nil, restore, err
	}
	stopped = intersect(cli.StoppedNames(set), up)
	if len(stopped) == 0 {
		return nil, restore, nil
	}
	prior, hadRecord := readSyncRecord(cwd)
	lines := func(rec *syncRecord) *[]string {
		if snapshot != "" {
			rec.snapID = snapshot
			return &rec.snaps
		}
		return &rec.stops
	}
	if record {
		rec := prior
		rec.stops, rec.snaps = slices.Clone(prior.stops), slices.Clone(prior.snaps)
		l := lines(&rec)
		for _, name := range stopped {
			if !slices.Contains(*l, name) {
				*l = append(*l, name)
			}
		}
		if err := rec.write(cwd); err != nil {
			return nil, restore, err
		}
	}
	// A stop that fails may have stopped them all the same (Ctrl-C
	// reaching compose while the daemon carries it out): restored either
	// way.
	restore = func() error {
		report.Info("starting " + strings.Join(stopped, ", "))
		if err := compose(cwd, errOut, append([]string{"start"}, stopped...)...); err != nil {
			return fmt.Errorf("docker compose start: %w", err)
		}
		if err := waitHealthy(cwd, stopped); err != nil {
			return err
		}
		if record {
			rec, _ := readSyncRecord(cwd)
			before := prior.stops
			if snapshot != "" {
				before = prior.snaps
			}
			l := lines(&rec)
			*l = slices.DeleteFunc(*l, func(s string) bool {
				return slices.Contains(stopped, s) && !slices.Contains(before, s)
			})
			if !hadRecord && !rec.first && len(rec.stops) == 0 && len(rec.snaps) == 0 && len(rec.writers) == 0 {
				_ = os.Remove(filepath.Join(filepath.Dir(cwd), syncState))
				return nil
			}
			return rec.write(cwd)
		}
		return nil
	}
	report.Info(cli.StoppingLine(set, stopped))
	if err := compose(cwd, errOut, append([]string{"stop"}, stopped...)...); err != nil {
		return stopped, restore, fmt.Errorf("docker compose stop: %w", err)
	}
	return stopped, restore, nil
}

// dependentNotices names the running services that depend on name and
// carry no stop label, left running while it is imported.
func dependentNotices(cwd string, services []cli.SyncService, imported []string, set []cli.Stopped) {
	deps := cli.UnlabeledDependents(services, imported, set)
	if len(deps) == 0 {
		return
	}
	up, err := upServices(cwd)
	if err != nil {
		return
	}
	for _, d := range deps {
		if slices.Contains(up, d.Name) {
			report.Warn(cli.DependentNotice(d))
		}
	}
}

// restartAlwaysNotice names the services kept down that Docker starts
// again by itself when its daemon starts (restart: always), on data
// nothing should run on.
func restartAlwaysNotice(services []cli.SyncService, down []string) {
	for _, name := range down {
		if s, ok := cli.SyncFind(services, name); ok && s.Restart == "always" {
			report.Warn(name+" has restart: always: Docker starts it again when its daemon starts (a reboot), on the data as it is", "restart: unless-stopped keeps it down until devopsy starts it")
		}
	}
}

// symlinkEntry is the first of entries of mnt that is a symlink: tar
// carries only the link, and the util image mounts mnt alone, so what
// it points to is out of reach.
func symlinkEntry(mnt string, entries []string) string {
	for _, e := range entries {
		if fi, err := os.Lstat(filepath.Join(mnt, e)); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return e
		}
	}
	return ""
}

// entryKindDiffers says whether mnt's entry is of another kind than what a
// tar or a snapshot brings, file or directory, naming each: a mount point
// of another kind would fail the extraction once the entry was emptied.
func entryKindDiffers(mnt, name string, file bool) (as, is string, differs bool) {
	p := filepath.Join(mnt, name)
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() != file {
		return "", "", false
	}
	// A project user's empty directory the door made as Docker would, not knowing: the
	// door replaces it (readyEntry). That user could not, where anyone else can rmdir.
	if file && !reachesDocker() {
		if entries, err := os.ReadDir(p); err == nil && len(entries) == 0 {
			return "", "", false
		}
	}
	as, is = "a directory", "a file"
	if file {
		as, is = is, as
	}
	return as, is, true
}

// ownedEntries are the owners of entries, those that have one.
func ownedEntries(owners map[string]string, entries []string) map[string]string {
	owned := map[string]string{}
	for _, e := range entries {
		if o := owners[e]; o != "" {
			owned[e] = o
		}
	}
	return owned
}

// dataMnt is the project's mnt, its link resolved (on servers it is
// shared/mnt): what the util image mounts.
func dataMnt(projectDir string) (string, error) {
	mnt := filepath.Join(projectDir, "mnt")
	if err := os.MkdirAll(mnt, 0o755); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(mnt)
}

// dockerRunIO is dockerRun with stdin and stdout of its own (stdout nil
// is errOut): docker run args as the container c, removed when ctx ends,
// since killing the docker client alone leaves its container running.
func dockerRunIO(ctx context.Context, c container, stdin io.Reader, stdout io.Writer, args ...string) error {
	name := c.name
	full := append(append([]string{"run", "--rm"}, c.runArgs()...), args...)
	trace(append([]string{"docker"}, full...))
	cmd := exec.CommandContext(ctx, "docker", full...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, errOut
	if stdout == nil {
		cmd.Stdout = errOut
	}
	// The client first: one stuck writing to a dead session's full pipe
	// keeps dockerd from finishing the attach, and rm -f waits on it
	// (seen: an export's container "removing" for minutes, the
	// services it stopped down meanwhile).
	cmd.Cancel = func() error {
		err := cmd.Process.Kill()
		rm, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = exec.CommandContext(rm, "docker", "rm", "-f", name).Run()
		return err
	}
	cmd.WaitDelay = 5 * time.Second
	return cmd.Run()
}

// runExport implements devopsy --export <service>: its data on stdout,
// everything said on stderr.
func runExport(cwd string, args []string, color bool) int {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return usage(nil, cli.WordsError(cli.ExportFlag, args, "<service>"))
	}
	name := args[0]
	if term.IsTerminal(int(os.Stdout.Fd())) {
		return fail(cli.ExportFlag + " writes " + name + "'s data to stdout: redirect it (> " + name + ".data) or pipe it (| devopsy " + cli.ImportFlag + " " + name + ")")
	}
	projectDir, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		return failErr(err)
	}
	s, err := dataService(services, name)
	if err != nil {
		return fail(err.Error())
	}
	// On a target, what a snapshot's take killed outright left stopped
	// starts again first (ExportScript holds the release lock).
	if cli.InRelease(projectDir) {
		if err := settleStops(cwd, filepath.Dir(cwd)); err != nil {
			return fail(err.Error())
		}
	}
	if data, err := os.ReadFile(filepath.Join(filepath.Dir(cwd), remote.SyncIncompleteFile)); err == nil {
		if m := remote.ParseMark(string(data)); m.IsImport() {
			report.Warn("the import of " + m.From + " into this environment did not complete: exporting the data as it is")
		} else if m.IsRestore() {
			report.Warn("the restore of snapshot " + m.From + " into this environment did not complete: exporting the data as it is")
		} else {
			report.Warn("this environment's data is from a sync that did not complete: exporting it anyway")
		}
	}
	ctx, stop := interruptible()
	defer stop()
	// From devopsy @<target> --export: its stdin is a pipe devopsy keeps
	// open, with a heartbeat, so a session gone, even silently, stops
	// the export and restores what it stopped.
	if os.Getenv(remote.SyncWatchEnv) != "" {
		ctx = watchSession(ctx)
	}

	var entries []string
	var vols []cli.Volume
	var mnt string
	switch s.Copy {
	case cli.CopyCustom:
		if !isExecutable(dataHookFile(projectDir, "export")) {
			return fail(fmt.Sprintf("%s is labeled %s=%s: the project needs an executable .devopsy/capabilities/%s/export", name, cli.DataCopyLabel, cli.CopyCustom, cli.DataCapability))
		}
	default:
		if mnt, err = dataMnt(projectDir); err != nil {
			return fail("the project's mnt: " + err.Error())
		}
		for _, d := range s.Dirs {
			if _, err := os.Lstat(filepath.Join(mnt, d)); err != nil {
				report.Info("mnt/" + d + " does not exist: skipped")
				continue
			}
			entries = append(entries, d)
		}
		for _, v := range s.Volumes {
			ok, err := volumeExists(ctx, v.Name)
			if err != nil {
				return fail(err.Error())
			}
			if !ok {
				report.Info("the volume " + v.Key + " does not exist: skipped")
				continue
			}
			vols = append(vols, v)
		}
		if len(entries) == 0 && len(vols) == 0 {
			return fail("nothing to export: " + name + " mounts nothing that exists under .devopsy/mnt, nor a named volume")
		}
		if e := symlinkEntry(mnt, entries); e != "" {
			return fail("mnt/" + e + " is a symlink: a tar would carry only the link: make it a directory, mounting what it points to there, to export it")
		}
		if err := ensureUtilImage(ctx); err != nil {
			return fail(err.Error())
		}
	}
	// What ran on the data goes with it (images.ExportData), for an
	// import to check as a sync checks a parent's.
	var record string
	if s.Copy == cli.CopyVolumes {
		record = exportRecord(cwd, projectDir, name)
	}

	set := cli.DataStops(services, cli.ExportOne, name)
	// On a target what it stops it starts again on the same data: refused
	// before anything stops when that start would be (checkStartBinds).
	if cli.InRelease(projectDir) {
		if err := gateBeforeStop(cwd, cwd, set); err != nil {
			return failErr(err)
		}
	}
	// On a target recorded, as a push's stops are: an export killed
	// outright leaves them for the next settle to start, --status naming
	// them meanwhile (review round 6: prod stayed down, unrecorded).
	// A clone an earlier export or push left (its devopsy killed
	// outright): ExportScript holds the sync lock, so none is in use.
	onTarget := cli.InRelease(projectDir)
	// On a target where the data clones by reflinks, what it stops is
	// down for the clone only, the tar made from it (as a sync's copy):
	// checked before anything stops.
	d := dataSet{mnt: mnt, entries: entries, volumes: vols}
	id := fmt.Sprintf("export.%d", os.Getpid())
	canClone := false
	if onTarget && s.Copy == cli.CopyVolumes {
		if err := removeLeftoverClones(composeName(cwd), filepath.Dir(cwd)); err != nil {
			return fail(err.Error())
		}
		canClone = slices.Contains(cli.StoppedNames(set), name) && cloneCheck(ctx, composeName(cwd), filepath.Dir(cwd), id, d)
	}
	checked := filepath.Join(filepath.Dir(cwd), remote.SyncClonePrefix+id)
	if ctx.Err() != nil {
		// Cancelled before anything stops (during the check, say).
		_ = os.Remove(checked)
		return fail("export " + name + ": interrupted: nothing exported")
	}
	timer := report.Default().Timer()
	stopped, restore, err := stopSet(cwd, set, onTarget)
	if err != nil {
		if canClone {
			_ = os.Remove(checked)
		}
		code := fail(err.Error())
		if err := restore(); err != nil {
			fail(err.Error())
		}
		return code
	}
	code := 0
	var restoreErr error
	restored := false
	if canClone && slices.Contains(stopped, name) {
		if clone, ok := syncClone(ctx, composeName(cwd), filepath.Dir(cwd), id, d); ok {
			defer func() {
				if err := removeClone(context.Background(), cloneContainer(composeName(cwd), id).with("-unclone"), filepath.Dir(cwd), filepath.Base(clone)); err != nil {
					report.Warn("removing the export's clone: " + err.Error())
				}
			}()
			c := d.in(clone)
			mnt, vols = c.mnt, c.volumes
			restored, restoreErr = true, restore()
		}
	} else if canClone {
		_ = os.Remove(checked)
	}
	if s.Copy == cli.CopyCustom {
		report.Info("exporting " + name)
		err = runDataHook(ctx, cwd, projectDir, dataHookEnv(services, cli.StoppedNames(set)), nil, os.Stdout, nil, "export", name)
	} else {
		var what []string
		for _, e := range entries {
			what = append(what, "mnt/"+e)
		}
		for _, v := range vols {
			what = append(what, "the volume "+v.Key)
		}
		report.Info("exporting " + name + ": a tar of " + strings.Join(what, ", "))
		if record != "" {
			err = exportHeader(os.Stdout, record)
		}
		if err == nil {
			// Each entry and volume mounted at /x by its name, so the tar
			// has volumes at its top level by their key, beside the
			// entries (cli.SyncServices refuses a key named like one).
			// Only files, directories and links, as a sync (--no-D) and a
			// snapshot's tars: an import refuses anything else (tarTypes),
			// so a FIFO in the data made an export no import took
			// (review). Hard links as files of their own and holes kept,
			// as a snapshot's tars (an import refuses a hard link to a
			// link, and a database's holes came back as zeros: review).
			var run []string
			for _, e := range entries {
				m, merr := bindMount(filepath.Join(mnt, e), "/x/"+e)
				if merr != nil {
					return fail(merr.Error())
				}
				run = append(run, "--mount", m+",readonly")
			}
			for _, v := range vols {
				run = append(run, "-v", v.Name+":/x/"+v.Key+":ro")
			}
			run = append(append(run, remote.UtilImage, "sh", "-c", exportTarScript, "sh"), append(entries, cli.VolumeKeys(vols)...)...)
			err = dockerRunIO(ctx, newContainer("export", composeName(cwd), strconv.Itoa(os.Getpid()), remote.TaskExport), nil, os.Stdout, run...)
		}
	}
	if err != nil {
		err = interrupted(ctx, err)
		code = fail("export " + name + ": " + err.Error() + ": what was written is incomplete")
	}
	if !restored {
		restoreErr = restore()
	}
	if restoreErr != nil {
		code = fail(restoreErr.Error())
	}
	if code == 0 {
		timer.Stop("exported " + name)
	}
	return code
}

// exportRecord is what an mnt export of name records of the images that
// ran on its data: its release's on a target, its container's without a
// target.
func exportRecord(cwd, projectDir, name string) string {
	if !cli.InRelease(projectDir) {
		set := &images.Set{Docker: images.CLI{}, Name: composeName(cwd), Out: errOut,
			ListAll: func(string) ([]images.Service, error) { return localServices(cwd) }}
		return set.ExportData("", "", name)
	}
	set, err := serverImages(cwd, composeName(cwd), errOut)
	if err != nil {
		report.Warn("not recording the images that ran on " + name + "'s data: " + err.Error())
		return ""
	}
	return set.ExportData(filepath.Dir(cwd), remote.ReleaseFile(filepath.Join(cwd, cli.ProjectDirName), ""), name)
}

// localServices are the local project's services as compose resolves
// them, every profile's as a copy writes them, for ExportData to tell a
// pulled data service from a built one.
func localServices(cwd string) ([]images.Service, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	cmd := exec.Command(self, "--", "--profile", "*", "config", "--format", "json")
	cmd.Dir, cmd.Stdout, cmd.Stderr = cwd, &out, errOut
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("compose config: %w", err)
	}
	return images.ParseComposeConfig(out.Bytes(), false)
}

// imagesShared takes the server's image lock shared (imagesLock),
// as a sync's img sync-check and sync-done do, for an import's check and
// take-over of the export's history of its data, and a restore's pulls
// and bookmarks: a removal elsewhere, which takes it exclusively, then
// never runs between them. Waits up to 10 minutes, saying so (boundedWait).
func imagesShared(ctx context.Context) (unlock func(), err error) {
	root, err := imagesDir()
	if err != nil {
		return nil, err
	}
	return imagesLock{root: root, how: syscall.LOCK_SH}.take(ctx, report.Default())
}

// imagesLock is a take of the server's image lock in root (remote.ImagesLock), shared or
// exclusive (how, syscall.LOCK_SH or LOCK_EX), as the scripts' image_lock takes it: waited for
// up to bound (waitBound when zero) and said (boundedWait), or never waited for (now:
// errImagesBusy when held); its holder written as who doing what when who is set
// (imagesLockAt), which a waiter's message reads. Exclusive, it holds only while Docker answers
// (docker, "docker" when empty, its version): a removal goes by Docker's answers, and with none
// every image would look gone.
type imagesLock struct {
	root       string
	how        int
	bound      time.Duration
	now        bool
	who, doing string
	docker     string
}

// errImagesBusy is a take that never waits (imagesLock.now) finding the lock held.
var errImagesBusy = errors.New("the server's images are in use")

// take takes l, saying its wait through log.
func (l imagesLock) take(ctx context.Context, log *report.Logger) (unlock func(), err error) {
	try := func() (bool, error) {
		u, ok, err := imagesLockAt(l.root, l.how, l.who, l.doing)
		unlock = u
		return ok, err
	}
	// A shared take waits only for a removal, the one exclusive holder.
	held := "a removal"
	if l.how == syscall.LOCK_EX {
		held = "a release, a claim or a removal"
	}
	if l.now {
		ok, err := try()
		switch {
		case err != nil:
			return nil, err
		case !ok:
			return nil, errImagesBusy
		}
	} else if err := (boundedWait{what: "the server's images", held: held, bound: l.bound}).wait(ctx, log, try); err != nil {
		return nil, err
	}
	if l.how == syscall.LOCK_EX && exec.CommandContext(ctx, cmp.Or(l.docker, "docker"), "version").Run() != nil {
		unlock()
		return nil, errors.New("Docker is not answering")
	}
	return unlock, nil
}

// imagesLockAt takes the server's image lock in root (remote.ImagesLock) shared or
// exclusively (how) when it is free at once: ok false when busy. While it holds the
// lock, a holder named who writes remote.ImagesHolders/<pid> as the scripts' image_lock does
// (remote.HolderLine), which a waiter's message reads: for messages only, so a write that
// fails fails nothing.
func imagesLockAt(root string, how int, who, doing string) (unlock func(), ok bool, err error) {
	// This user's alone, one made open before closed: flock takes any descriptor, a read-only
	// one too, and another user's exclusive holder would hold every removal on the server. A
	// chmod that fails goes on, as the scripts' image_lock does, the lock being open already.
	f, err := os.OpenFile(filepath.Join(root, remote.ImagesLock), os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("the server's image lock: %w", err)
	}
	_ = f.Chmod(0o600)
	if ok, err := tryFlock(f, how); !ok {
		f.Close()
		if err != nil {
			return nil, false, fmt.Errorf("the server's image lock: %w", err)
		}
		return nil, false, nil
	}
	holder := ""
	if who != "" {
		holder = filepath.Join(root, remote.ImagesHolders, strconv.Itoa(os.Getpid()))
		if os.MkdirAll(filepath.Dir(holder), 0o700) == nil {
			_ = os.Chmod(filepath.Dir(holder), 0o700)
			_ = os.WriteFile(holder, []byte(remote.HolderLine(time.Now(), who, doing)), 0o600)
		}
	}
	return func() {
		if holder != "" {
			os.Remove(holder)
		}
		pathlock.Release(f)
	}, true, nil
}

// exportHeader writes an export's record as the tar's first header, a
// pax global one (images.ExportKey), which tar itself skips: GNU tar's
// members follow, and the whole stays one archive any tar reads.
func exportHeader(w io.Writer, record string) error {
	tw := tar.NewWriter(w)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{images.ExportKey: record}}); err != nil {
		return err
	}
	return tw.Flush()
}

// tarRecord is the export's record in the tar at spool: its first
// header's, when that is a pax global one; "" otherwise.
func tarRecord(spool string) string {
	f, err := os.Open(spool)
	if err != nil {
		return ""
	}
	defer f.Close()
	h, err := tar.NewReader(f).Next()
	if err != nil || h.Typeflag != tar.TypeXGlobalHeader {
		return ""
	}
	return h.PAXRecords[images.ExportKey]
}

// importSpool is where --import keeps stdin until it is complete: in a
// release, the environment directory's StreamSpool (what a sync uses);
// without a target a temporary file under .devopsy/, which releases
// never upload.
func importSpool(projectDir, name string) (*os.File, error) {
	if cli.InRelease(projectDir) {
		base := filepath.Dir(filepath.Dir(projectDir))
		removeSpools(base, name)
		return os.CreateTemp(base, remote.StreamSpoolPrefix+name+".*")
	}
	return os.CreateTemp(projectDir, remote.StreamSpoolPrefix+name+".*")
}

// removeSpools removes the service's spools in the environment at base:
// one an import or a sync killed outright left (a whole dump), which
// nothing else ever removes. Under the release lock, where none is in
// use.
func removeSpools(base, name string) {
	spools, _ := filepath.Glob(filepath.Join(base, remote.StreamSpoolPrefix+name+".*"))
	for _, f := range spools {
		_ = os.Remove(f)
	}
}

// errNoTarEnd is a tar without its end-of-archive blocks: cut short,
// maybe right after a member.
var errNoTarEnd = errors.New("no end-of-archive blocks: cut short?")

// tarEntry is a top-level entry of mnt an import's tar carries: its
// name, the names the archive gives it (storage, ./storage), which its
// extraction selects its members by (GNU tar matches ./storage/x only
// by ./storage), and whether it is a file.
type tarEntry struct {
	name  string
	forms []string
	file  bool
	// volume is the named volume the entry is, by the service's labels
	// (its key is name): extracted into it, never into mnt.
	volume *cli.Volume
	// links are its symbolic links' names, clean (storage/public), and
	// tar the tar's links, for a walk through them (linkAtBind).
	links []string
	tar   *tarLinks
	// size is its files' bytes, sparse ones whole (a restore's space
	// warning).
	size int64
}

// tarEntries lists the top-level entries of mnt the tar in spool carries,
// sorted: a truncated archive fails here, before anything is emptied, and
// so does one carrying mnt itself (./), whose owner and mode are no
// entry's. Read here, not by tar -t, which takes a tar cut at a member
// boundary for complete, its last member's zeros (a sparse file, a
// database's pages) passing for the end-of-archive blocks. A member's
// name must be a plain path (storage/x, ./storage/x: no ././, //, or
// /./), so that each entry's extraction selects its members by name
// (tarEntry.forms), and an entry is a file or a directory, never both.
func tarEntries(spool string) ([]tarEntry, error) {
	f, err := os.Open(spool)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return tarEntriesIn(f)
}

// tarEntriesIn is tarEntries of the tar f streams (a snapshot's,
// decompressed on the way). A symbolic link may lead anywhere: it is the
// data, an app's absolute links included (review: a snapshot's made
// every restore refuse, and an export's its import); what a bind source
// makes of them is linkAtBind's.
func tarEntriesIn(f io.Reader) ([]tarEntry, error) { return readTar(context.Background(), f, nil) }

// readTar is tarEntriesIn, and with out set, writes every member it accepts to out again, as
// it checked it (tarWriter): what GNU tar extracts is then what was checked, the caller keeping
// the copy only when the whole passed. It ends when ctx does (an interrupt).
func readTar(ctx context.Context, f io.Reader, out *tarWriter) ([]tarEntry, error) {
	// archive/tar ends at its end-of-archive blocks and at a plain end
	// of file alike; only the first leaves a read that returned data
	// last.
	r := &endReader{r: f}
	tr := tar.NewReader(r)
	seen := map[string]*tarEntry{}
	dirs := map[string]bool{}
	var links tarLinks
	first := true
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, err := tr.Next()
		if err == io.EOF {
			if r.atEOF {
				return nil, errNoTarEnd
			}
			break
		}
		if err != nil {
			return nil, err
		}
		// A pax global header (git archive writes one) is no member, but
		// GNU tar applies its records to every member after it: a path or
		// a linkpath there renames members and retargets links these
		// checks never saw (storage/b -> a extracted as storage/evil ->
		// /etc/shadow, checked in devopsy-util:2). Only the first, and
		// only with what tar applies to nothing: the export's record
		// (images.ExportKey) and git's comment.
		if h.Typeflag == tar.TypeXGlobalHeader {
			if !first {
				return nil, fmt.Errorf("%w: a pax global header after the first member (tar applies it to every member after it)", errMember)
			}
			for k := range h.PAXRecords {
				if k != images.ExportKey && k != "comment" {
					return nil, fmt.Errorf("%w: a pax global header with %s (tar applies it to every member)", errMember, k)
				}
			}
			if out != nil {
				if err := out.global(h); err != nil {
					return nil, err
				}
			}
			first = false
			continue
		}
		first = false
		p := strings.TrimPrefix(h.Name, "./")
		if p == "" || p == "." || p == "./" {
			return nil, fmt.Errorf("%w: %s is mnt itself: a tar of its entries carries them alone (tar -C mnt -cf - <entry>...)", errOutside, h.Name)
		}
		top, err := tarMember(h, p)
		if err != nil {
			return nil, err
		}
		if strings.TrimSuffix(p, "/") != path.Clean(p) {
			return nil, fmt.Errorf("%w: %s is no plain path (tar -C mnt -cf - <entry>... writes them)", errMember, h.Name)
		}
		links.add(h, path.Clean(p))
		e := seen[top]
		if e == nil {
			e = &tarEntry{name: top}
			seen[top] = e
		}
		if form := strings.TrimSuffix(h.Name, "/")[:len(h.Name)-len(p)+len(top)]; !slices.Contains(e.forms, form) {
			e.forms = append(e.forms, form)
		}
		if h.Typeflag == tar.TypeSymlink {
			e.links = append(e.links, path.Clean(p))
		}
		if h.Typeflag == tar.TypeReg || h.Typeflag == tar.TypeRegA || h.Typeflag == tar.TypeGNUSparse {
			e.size += h.Size
		}
		if strings.TrimSuffix(p, "/") == top && h.Typeflag != tar.TypeDir {
			e.file = true
		} else {
			dirs[top] = true
		}
		if e.file && dirs[top] {
			return nil, fmt.Errorf("%w: mnt/%s is a file and a directory in the tar", errMember, top)
		}
		if out != nil {
			if err := out.member(h, tr); err != nil {
				return nil, err
			}
		}
	}
	if err := links.check(); err != nil {
		return nil, err
	}
	if out != nil {
		if err := out.close(); err != nil {
			return nil, err
		}
	}
	var entries []tarEntry
	for _, e := range seen {
		e.tar = &links
		entries = append(entries, *e)
	}
	slices.SortFunc(entries, func(a, b tarEntry) int { return strings.Compare(a.name, b.name) })
	return entries, nil
}

// tarLinks are the members of an import's tar as links see them, for a
// check of the whole tar once it is read (check) and a walk through its
// links (walkMnt): a target judged alone, lexically, is right only while
// no component of the way is a link. storage/x -> . plus storage/w ->
// x/x/../../etc/shadow is storage/etc/shadow to path.Clean, and
// /etc/shadow on the host (review of 2026-10-23, round 4).
type tarLinks struct {
	// names counts the members of each name (clean, without ./).
	names map[string]int
	// symlinks are the symbolic links, name to target; hard the hard
	// links, name to target.
	symlinks, hard map[string]string
	// header is a member's name as the tar writes it, for messages.
	header map[string]string
}

// add records the member h, its name clean.
func (l *tarLinks) add(h *tar.Header, clean string) {
	if l.names == nil {
		l.names, l.symlinks, l.hard, l.header = map[string]int{}, map[string]string{}, map[string]string{}, map[string]string{}
	}
	l.names[clean]++
	switch h.Typeflag {
	case tar.TypeSymlink:
		l.symlinks[clean] = h.Linkname
	case tar.TypeLink:
		l.hard[clean] = path.Clean(strings.TrimPrefix(h.Linkname, "./"))
	default:
		return
	}
	l.header[clean] = h.Name
}

// maxLinks is how many links a walk follows (walkMnt): Linux's own
// limit for one path, so a longer chain is one the kernel would not
// follow either.
const maxLinks = 40

// check refuses the members a link would put elsewhere than their names
// say (errOutside):
//
//   - a member below a symbolic link of the tar (storage/x/f with
//     storage/x a link), and a link with another member of its name: a
//     tar writes neither (tar never descends into a link), and then
//     every member's name is where it lands, so nothing is written
//     through a link;
//   - a hard link whose target is below a link, or is a symbolic link
//     itself: GNU tar links the symbolic link, whose relative target
//     then leads elsewhere from the hard link's directory.
//
// A symbolic link's target is not judged: it is the data, never
// followed by the extraction, which mounts its entry alone, so nothing
// of the host is in the way of a link; what the app makes of its links
// is its own, as a sync copies them (decided after review: an export's
// absolute links, storage/latest -> /app/storage/f, made its import
// refuse). A bind source through one is linkAtBind's.
func (l *tarLinks) check() error {
	under := func(name string) string {
		for i := range len(name) {
			if name[i] != '/' {
				continue
			}
			if _, ok := l.symlinks[name[:i]]; ok {
				return name[:i]
			}
		}
		return ""
	}
	for _, name := range slices.Sorted(maps.Keys(l.names)) {
		if link := under(name); link != "" {
			return fmt.Errorf("%w: %s is below the link %s", errOutside, name, l.header[link])
		}
		if _, ok := l.symlinks[name]; ok && l.names[name] > 1 {
			return fmt.Errorf("%w: %s is a link and another member of the same name", errOutside, l.header[name])
		}
	}
	for _, name := range slices.Sorted(maps.Keys(l.hard)) {
		target := l.hard[name]
		if link := under(target); link != "" {
			return fmt.Errorf("%w: %s is a hard link below the link %s", errOutside, l.header[name], l.header[link])
		}
		if _, ok := l.symlinks[target]; ok {
			return fmt.Errorf("%w: %s is a hard link to the link %s", errOutside, l.header[name], l.header[target])
		}
	}
	return nil
}

// walkMnt follows target from entry as the host resolves it in mnt,
// through the tar's symbolic links, its last component's too, and
// returns where it leads: the way may pass through mnt, a .. above the
// entry, but only back into entry (storage/public -> ../storage/v1),
// never into another entry or above mnt, nor follow more than maxLinks
// links, hops counting them (linkAtBind).
func (l *tarLinks) walkMnt(entry, target string, hops *int) ([]string, error) {
	return l.walkIn([]string{entry}, target, hops, entry)
}

func (l *tarLinks) walkIn(dir []string, target string, hops *int, entry string) ([]string, error) {
	if path.IsAbs(target) {
		return nil, errors.New("is absolute")
	}
	at := slices.Clone(dir)
	for _, c := range strings.Split(target, "/") {
		switch c {
		case "", ".":
			continue
		case "..":
			if entry != "" && len(at) <= 1 {
				if len(at) == 0 {
					return nil, fmt.Errorf("leads out of mnt/%s, above mnt", entry)
				}
				at = at[:0]
				continue
			}
			if len(at) <= 1 {
				return nil, fmt.Errorf("leads out of mnt/%s", at[0])
			}
			at = at[:len(at)-1]
			continue
		}
		if entry != "" && len(at) == 0 && c != entry {
			return nil, fmt.Errorf("leads out of mnt/%s, into mnt/%s", entry, c)
		}
		at = append(at, c)
		link, ok := l.symlinks[strings.Join(at, "/")]
		if !ok {
			continue
		}
		if *hops++; *hops > maxLinks {
			return nil, fmt.Errorf("follows more than %d links", maxLinks)
		}
		var err error
		if at, err = l.walkIn(at[:len(at)-1], link, hops, entry); err != nil {
			return nil, err
		}
	}
	if entry != "" && len(at) == 0 {
		return nil, fmt.Errorf("leads out of mnt/%s, to mnt itself", entry)
	}
	return at, nil
}

// errOutside is a tar whose members reach out of the entries of mnt
// they are in: GNU tar extracts some through to another entry or out of
// mnt, refuses others only after the entries were emptied, and a link
// in place of an entry removes the directory a container bind-mounts.
var errOutside = errors.New("a member reaching out of its entry")

// errMember is a tar member devopsy never extracts, wherever it is: a
// device node, which GNU tar as root makes on the host (bind mounts are
// not nodev) for the owners' step to give to the entry's owner, a block
// device of the server's disk the raw disk for that UID; a FIFO, which
// a tar of data never needs either. Only files, directories and links
// pass (tarTypes).
var errMember = errors.New("a member devopsy does not extract")

// tarTypes are the member types an mnt import extracts.
var tarTypes = []byte{tar.TypeReg, tar.TypeRegA, tar.TypeGNUSparse, tar.TypeCont, tar.TypeDir, tar.TypeSymlink, tar.TypeLink}

// tarMember checks a member (p, its name without ./) stays in its
// top-level entry of mnt, and returns that entry. A path or a hard link
// out of its entry (into another entry too), and a top-level entry that
// is no directory or file, are errOutside; a member of another type than
// tarTypes (a device node, a FIFO) is errMember. A symbolic link's
// target is not judged (tarLinks.check).
func tarMember(h *tar.Header, p string) (top string, err error) {
	outside := func() (string, error) { return "", fmt.Errorf("%w: %s", errOutside, h.Name) }
	if !slices.Contains(tarTypes, h.Typeflag) {
		kind := map[byte]string{tar.TypeBlock: "a block device", tar.TypeChar: "a character device", tar.TypeFifo: "a FIFO"}[h.Typeflag]
		if kind == "" {
			kind = fmt.Sprintf("of type %q", h.Typeflag)
		}
		return "", fmt.Errorf("%w: %s is %s, which a tar of data never needs", errMember, h.Name, kind)
	}
	// GNU tar reads a name to its NUL, as C does, where archive/tar reads it whole.
	if strings.ContainsRune(h.Name, 0) || strings.ContainsRune(h.Linkname, 0) {
		return "", fmt.Errorf("%w: %q holds a NUL, where tar reads a name's end", errMember, h.Name)
	}
	if path.IsAbs(p) || slices.Contains(strings.Split(p, "/"), "..") {
		return outside()
	}
	clean := path.Clean(p)
	top, _, nested := strings.Cut(clean, "/")
	if !nested && h.Typeflag != tar.TypeDir && h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeGNUSparse {
		return outside()
	}
	if h.Typeflag != tar.TypeLink {
		return top, nil
	}
	if path.IsAbs(h.Linkname) || slices.Contains(strings.Split(h.Linkname, "/"), "..") {
		return outside()
	}
	target := path.Clean(strings.TrimPrefix(h.Linkname, "./"))
	if t, _, _ := strings.Cut(target, "/"); t != top {
		return "", fmt.Errorf("%w: %s links into %s", errOutside, h.Name, t)
	}
	return top, nil
}

// endReader reads r and says whether its last read found the end of
// file with nothing read.
type endReader struct {
	r     io.Reader
	atEOF bool
}

func (e *endReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	e.atEOF = n == 0 && err == io.EOF
	return n, err
}

// emptyAndExtract empties the entry of mnt $2 (a sync's --delete: what
// the source does not have goes) and extracts the members named by the
// rest ($2 as the archive names it: storage, ./storage) of the tar $1, a
// file mounted read-only (decompressed when it is a .zst: a snapshot's),
// as root in the util image so owners and modes come as they were. A
// directory is emptied, never removed, and a file overwritten in place:
// a running container bind-mounts their inodes. It runs in a container
// that mounts that entry alone and the tar (extractEntries). The tar is
// read there, never sent on the container's stdin: Docker's stream ran
// at 8 MB/s on a small DigitalOcean Droplet, a restore's downtime for 1
// GiB 131 s against some 9 for the same tar read in the container
// (measured 2026-10-26). Then what it extracted is mapped to this
// environment's own uids, $3 and $4 (uids.MapScript, "-" for none): GNU
// tar maps owners only when it creates a tar, and the tar carries its
// maker's.
var emptyAndExtract = "set -eu\nset -o pipefail\n" + uids.MapScript + `src=$1 e=$2 ue=$3 up=$4; shift 4
if [ -d "/mnt/$e" ] && [ ! -L "/mnt/$e" ]; then
  find "/mnt/$e" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
fi
case $src in
  *.zst)
    # What tar leaves unread past its end blocks (a tar of large records)
    # is drained: zstd killed by SIGPIPE would fail the pipe.
    zstd -dcq -- "$src" | { s=0; tar -C /mnt -xf - --numeric-owner --overwrite --no-wildcards -- "$@" || s=$?; cat >/dev/null; exit "$s"; } ;;
  *) tar -C /mnt -xf "$src" --numeric-owner --overwrite --no-wildcards -- "$@" ;;
esac
map_owners "/mnt/$e" "$ue" "$up"
`

// extractEntries empties and extracts each entry of mnt the tar in spool
// carries (emptyAndExtract), in a util container of its own, c named
// c.name-extract-<n>, that mounts that entry alone, without a network, and
// reads the whole spool for that entry's members. Why one per entry: the
// service whose entry it is may run meanwhile (its stop label says, and
// never is the default), and its owner can swap a directory the
// extraction just made for a link to ../<another entry>, which GNU tar
// follows as root; here it leads only into the entry itself or the
// throwaway container, never another entry or the host (review of
// 2026-10-23, round 3: one container mounting all of mnt let the app
// plant files in another entry). A missing entry is made first, an
// empty directory or file as the tar has it, for the container to mount;
// a named volume (project's, by its key) is made when missing as compose
// would, and mounted by name.
func extractEntries(ctx context.Context, cwd, mnt, spool string, entries []tarEntry, c container, project string, services []cli.SyncService, m uids.Map) error {
	for i, e := range entries {
		if err := extractEntry(ctx, cwd, mnt, spool, e, c.with(fmt.Sprintf("-extract-%d", i)), project, services, m); err != nil {
			return err
		}
	}
	return nil
}

// extractEntry empties and extracts the entry or volume e from the tar
// file tarFile (plain, or a snapshot's .tar.zst), as extractEntries does
// each, in the util container c, which mounts the file read-only, its
// owners then mapped by m, the environment's own uids (ownMap). An entry
// on macOS without a target is not mapped: Docker fakes a bind mount's
// owners there, and its file sharing may refuse the chown, where a
// volume is Docker's own.
func extractEntry(ctx context.Context, cwd, mnt, tarFile string, e tarEntry, c container, project string, services []cli.SyncService, m uids.Map) error {
	var mount string
	var err error
	if e.volume != nil {
		// A volume: made when missing, as compose would, and mounted
		// by name.
		if err := ensureVolumes(ctx, cwd, project, []cli.Volume{*e.volume}, services); err != nil {
			return err
		}
		mount = "type=volume,source=" + e.volume.Name + ",target=/mnt/" + e.name
	} else {
		if err := readyEntry(mnt, e); err != nil {
			return err
		}
		if mount, err = bindMount(filepath.Join(mnt, e.name), "/mnt/"+e.name); err != nil {
			return err
		}
	}
	// The tar under its own name: a .zst is decompressed (emptyAndExtract).
	in := "/in/" + filepath.Base(tarFile)
	src, err := bindMount(tarFile, in)
	if err != nil {
		return err
	}
	mapped := m.Args()
	if e.volume == nil && runtime.GOOS == "darwin" {
		mapped = []string{"-", "-"}
	}
	run := append(append([]string{"--network", "none", "--mount", mount, "--mount", src + ",readonly", remote.UtilImage, "sh", "-c", emptyAndExtract, "sh", in, e.name}, mapped...), e.forms...)
	if err := dockerRunFresh(ctx, c, run...); err != nil {
		what := "mnt/" + e.name
		if e.volume != nil {
			what = "the volume " + e.name
		}
		return fmt.Errorf("extracting %s: %w", what, err)
	}
	return nil
}

// readyEntry makes the entry e of mnt when missing, as the tar has it: a
// directory (makeEntry) or an empty file.
func readyEntry(mnt string, e tarEntry) error {
	if !e.file {
		return makeEntry(mnt, e.name)
	}
	f, err := os.OpenFile(filepath.Join(mnt, e.name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	// A project user's mnt is the deploy user's: the door makes its entries, and a
	// directory there may be its own, made before it knew this one is a file.
	if errors.Is(err, fs.ErrPermission) && !reachesDocker() {
		return doorEntry(mnt, e.name, true)
	}
	if errors.Is(err, os.ErrExist) {
		if fi, serr := os.Lstat(filepath.Join(mnt, e.name)); serr == nil && fi.IsDir() && !reachesDocker() {
			return doorEntry(mnt, e.name, true)
		}
		return nil
	}
	if err != nil {
		return err
	}
	return f.Close()
}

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
func runImport(cwd string, args []string, color bool) int {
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
				Remedies: []report.Remedy{report.Fix("start what it kept down (the import's error names it):", "devopsy start <service>...")}})
		}
		return runResolved(cwd, name)
	}
	if term.IsTerminal(int(os.Stdin.Fd())) {
		return failErr(stdinFailure(name))
	}
	projectDir, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		return failErr(err)
	}
	s, err := dataService(services, name)
	if err != nil {
		return fail(err.Error())
	}
	if s.Copy == cli.CopyCustom && !isExecutable(dataHookFile(projectDir, "import")) {
		return fail(fmt.Sprintf("%s is labeled %s=%s: the project needs an executable .devopsy/capabilities/%s/import", name, cli.DataCopyLabel, cli.CopyCustom, cli.DataCapability))
	}
	// What an mnt import extracts goes to its owner.
	owners, err := cli.MntOwners(services)
	if err != nil {
		return fail(err.Error() + ": nothing imported")
	}
	// On a target the import keeps a mark and a record next to the
	// release (none without a target: a release in place has nothing
	// to guard).
	onTarget := cli.InRelease(projectDir)
	base := filepath.Dir(cwd)
	var prior syncRecord
	if onTarget {
		var err error
		if prior, err = importOnTarget(cwd, base, name, services); err != nil {
			return fail(err.Error())
		}
		// What it starts again after its stop (a custom stream's up, a volumes import's up for a
		// service whose held image changed) meets the server's door, which may refuse it: judged
		// before stdin is read, nothing of the tar needed.
		if runCheckStart(cwd, nil) != 0 {
			// The check said its error: this is the outcome.
			report.Info("nothing imported")
			return 1
		}
	}
	ctx, stop := interruptible()
	defer stop()

	// stdin first, whole, into the spool: nothing changes before it is
	// all here. From devopsy @<target> --import (its end line set), the
	// data ends with the end line, a pause longer than dataQuiet is the
	// session gone, silently (the release lock is held meanwhile), and
	// stdin stays open after the end line, for the byte the first write
	// waits for.
	f, err := importSpool(projectDir, name)
	if err != nil {
		return fail("the spool for " + name + ": " + err.Error())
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
		return fail(err.Error())
	}
	if fi, err := os.Stat(spool); err == nil {
		receiving.Stop("received " + humanBytes(fi.Size()))
	}

	var it importTar
	var idmap uids.Map
	if s.Copy == cli.CopyVolumes {
		if it, err = checkImportTar(ctx, s, services, projectDir, spool); err != nil {
			return fail(err.Error())
		}
		// The environment's own uids, which what the tar carries takes (extractEntry).
		if idmap, err = ownMap(cwd); err != nil {
			return fail("this environment's own uids, which its data takes: " + err.Error() + ": nothing imported")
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
		imgs, record, err = importLandingCheck(ctx, cwd, base, rel, name, spool)
		if errors.Is(err, images.ErrRefused) {
			return 1
		} else if err != nil {
			return failErr(fmt.Errorf("%w: nothing imported", interrupted(ctx, err)))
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
			return failErr(err)
		}
	}
	stopped, restore, err := stopSet(cwd, set, onTarget)
	// What was stopped comes back (and a stream's up undone), as a local
	// import's end does; what does not is said, with who starts it.
	down := func() error { return nil }
	bringBack := func() int {
		code := 0
		if err := down(); err != nil {
			code = fail(err.Error())
		}
		if err := restore(); err != nil {
			who := "devopsy start " + strings.Join(stopped, " ")
			if onTarget {
				who = "the next release or import starts them"
			}
			code = fail(err.Error() + ": " + strings.Join(stopped, ", ") + " stay down: " + who)
		}
		return code
	}
	// Up to the first write, a failure brings them back.
	before := func(msg string) int {
		code := fail(msg + ": nothing imported")
		bringBack()
		return code
	}
	if err != nil {
		return before(err.Error())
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
			return before(err.Error())
		}
		wasUp = was == "running"
	}
	// The first write, from here: on a target only once the session
	// answers the marker with a byte, so a session gone since the data
	// came imports nothing; then nothing from the session interrupts.
	if end != "" {
		// A marker for the operator's devopsy, never a message.
		_, _ = io.WriteString(errOut, remote.ImportMarker+"\n")
		if !awaitByte(ctx, in, rest, quiet) {
			return before("the session ended before the import started")
		}
	}
	if ctx.Err() != nil {
		return before("interrupted")
	}
	if onTarget {
		signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP, syscall.SIGINT)
		errOut.keep(base)
		report.Info("from here the import of " + name + " goes on whatever happens to the session (its output also goes to " + filepath.Join(base, syncLog) + ")")
		if err := markIncomplete(base, name, remote.IncompleteImport, "it failed or was cut after its first write: its data may be partial", false); err != nil {
			return before(err.Error())
		}
	}
	run := importRun{cwd: cwd, base: base, projectDir: projectDir, name: name, spool: spool, rel: rel, record: record,
		services: services, custom: s.Copy == cli.CopyCustom, onTarget: onTarget, wasUp: wasUp,
		tar: it, owners: owners, set: set, stopped: stopped, imgs: imgs, prior: prior, uidMap: idmap}
	timer := report.Default().Timer()
	if err := run.write(ctx); err != nil {
		return run.failed(interrupted(ctx, err))
	}
	var code int
	if !onTarget {
		code = bringBack()
	} else {
		code = run.complete(down)
	}
	if code == 0 {
		timer.Stop("imported " + name)
	}
	return code
}

// importOnTarget is what a target's import does under the release lock
// before it reads stdin: the fds its children must not keep, composeLock,
// the refusals of an earlier copy's mark, and an end to what a killed import
// of this service left running. It returns the record as that leaves it.
func importOnTarget(cwd, base, name string, services []cli.SyncService) (syncRecord, error) {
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
	if m := readMark(base); m != nil {
		if m.IsRestore() {
			return syncRecord{}, errors.New("the restore of snapshot " + m.From + " did not complete, and only a restore completes it: nothing imported")
		}
		if !m.IsImport() {
			return syncRecord{}, errors.New("this environment's data is from a sync that did not complete, and only a sync completes it: nothing imported")
		}
		if m.From != name {
			return syncRecord{}, errors.New("the import of " + m.From + " did not complete, and only " + m.From + " can be imported until one does: nothing imported")
		}
		// Holding the lock, no import runs: what a killed one left
		// may still load.
		if err := endLeftoverImport(cwd, base, services, name); err != nil {
			return syncRecord{}, errors.New(err.Error() + ": nothing imported")
		}
	}
	prior, _ := readSyncRecord(cwd)
	return prior, nil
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
		return nil, errors.New("interrupted while reading stdin: nothing imported")
	}
	if c.err != nil {
		return nil, errors.New(c.err.Error() + ": nothing imported")
	}
	if c.n == 0 {
		return nil, errors.New("nothing on stdin: nothing imported")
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
// service, before anything stops, making sure of the image that will extract
// it on the way. Each error is the whole message.
func checkImportTar(ctx context.Context, s cli.SyncService, services []cli.SyncService, projectDir, spool string) (importTar, error) {
	var it importTar
	var err error
	var failed copyFailure
	if it.entries, err = canonSpool(ctx, spool); errors.Is(err, errOutside) || errors.Is(err, errMember) {
		return it, errors.New("the tar has " + err.Error() + ": nothing imported")
	} else if errors.As(err, &failed) || errors.Is(err, context.Canceled) {
		return it, errors.New(err.Error() + ": nothing imported")
	} else if err != nil {
		return it, errors.New("stdin is not a complete tar (" + err.Error() + "): nothing imported")
	}
	// The image extracts the tar.
	if err := ensureUtilImage(ctx); err != nil {
		return it, err
	}
	if it.names, err = importEntries(it.entries, s, services); err != nil {
		return it, err
	}
	if it.mnt, err = dataMnt(projectDir); err != nil {
		return it, errors.New("the project's mnt: " + err.Error())
	}
	if e := symlinkEntry(it.mnt, it.names); e != "" {
		return it, errors.New("mnt/" + e + " is a symlink: the import would not reach what it points to: make it a directory, mounting that there, to import into it: nothing imported")
	}
	for _, e := range it.entries {
		if e.volume != nil {
			continue
		}
		if as, is, differs := entryKindDiffers(it.mnt, e.name, e.file); differs {
			return it, fmt.Errorf("the tar carries mnt/%s as %s, and it is %s here: nothing imported", e.name, as, is)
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
				return nil, errors.New("the tar has " + err.Error() + ": nothing imported")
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
	tar                                             importTar
	owners                                          map[string]string
	set                                             []cli.Stopped
	stopped                                         []string
	imgs                                            *images.Set
	prior                                           syncRecord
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
func (r importRun) complete(down func() error) int {
	code := 0
	if !slices.Contains(r.prior.stops, r.name) {
		if err := down(); err != nil {
			code = fail(err.Error())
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
				report.Error(stopErr.Error())
			}
			return failErr(fmt.Errorf("the import of %s completed, but %w: what it stopped stays down, and the mark until an import of %s completes", r.name, err, r.name),
				offer(report.Fix, "once that is fixed (the registry, Docker), accept the data and start them:", sessionHint(r.cwd).On(cli.ImportFlag+" "+r.name+" --resolved"),
					"once that is fixed (the registry, Docker), accept the data and start them with "+cli.ImportFlag+"'s --resolved on this environment"))
		}
	}
	if err := restoreServices(r.cwd, r.services, restoreOpts{recreate: r.imgs != nil, written: []string{r.name}}); err != nil {
		return failErr(&report.Failure{Msg: err.Error() + ": the import completed, and what it stopped did not all come back: the mark stays until it does", Remedies: []report.Remedy{offer(report.Fix, "start them:", sessionHint(r.cwd).On(cli.ImportFlag+" "+r.name+" --resolved"), "start them with "+cli.ImportFlag+"'s --resolved on this environment")}})
	}
	if r.imgs != nil {
		// What runs on the data now, for whatever reads its history next
		// (an export, a parent's sync, a snapshot), as after a run step.
		_ = r.imgs.RanCut(r.base, r.rel)
	}
	clearImportMark(r.base, r.name)
	return code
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
// mark is since (images.Set.ResolvedLanding). A stream's goes through the
// service's own image, which keeps its history.
func resolvedLanding(cwd, base, name string, services []cli.SyncService, since time.Time) error {
	s, ok := cli.SyncFind(services, name)
	if !ok || s.Copy != cli.CopyVolumes {
		return nil
	}
	set, err := copyImages(cwd)
	if err != nil {
		return err
	}
	return land(set, base, remote.ReleaseFile(filepath.Join(cwd, cli.ProjectDirName), ""), set.ResolvedLanding(name, since))
}

// failed is a failure from the first write: whatever may still
// write ends (endImport), and what was stopped stays down, the imported
// service and what depends on it stopped too; on a target recorded and
// marked, with the ways out.
func (r importRun) failed(cause error) int {
	report.Error("import " + r.name + ": " + cause.Error())
	more, err := endImport(r.cwd, r.name, r.services, r.onTarget, r.wasUp)
	if err != nil {
		report.Error(err.Error())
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
		what = strings.Join(down, ", ") + " stay down"
	}
	if !r.onTarget {
		fixes := []report.Remedy{report.Fix("import it again, a complete file on its stdin:", "devopsy "+cli.ImportFlag+" "+r.name)}
		if len(down) > 0 {
			fixes = append(fixes, report.Fix("start them on the data as it is:", "devopsy start "+strings.Join(down, " ")))
		}
		return failErr(&report.Failure{Msg: "the import of " + r.name + " did not complete: its data may be partial, and " + what, Remedies: fixes})
	}
	report.Say(report.ErrorLevel, "the import of "+r.name+" did not complete: its data may be partial, and "+what+": nothing runs on it until an import of "+r.name+" completes", nil, seeHint(sessionHint(r.cwd), "the ways out", "--status"))
	return 1
}

// clearImportMark removes the environment's mark at base while it is
// still the import of name's: never a sync's that replaced it.
func clearImportMark(base, name string) {
	if m := readMark(base); m.IsImport() && m.From == name {
		_ = os.Remove(filepath.Join(base, remote.SyncIncompleteFile))
	}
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
// the record. Without a target there is neither: refused.
func runResolved(cwd, name string) int {
	projectDir, err := cli.FindProjectDir(cwd)
	if err != nil {
		return fail(err.Error())
	}
	base := filepath.Dir(cwd)
	m := readMark(base)
	switch {
	case m == nil:
		return fail("no import of " + name + " to resolve: the environment has no mark")
	case m.IsRestore():
		return failErr(&report.Failure{Msg: "the restore of snapshot " + m.From + " did not complete: --resolved is for imports: nothing resolved", Remedies: restoreRemedies(cwd, m.From)})
	case !m.IsImport():
		return failErr(&report.Failure{Msg: "this environment's data is from a sync that did not complete, and only a sync completes it: nothing resolved", Remedies: []report.Remedy{offer(report.Fix, "sync it:", sessionHint(cwd).Releasing("--sync"), "sync it with --sync on this environment")}})
	case m.From != name:
		return fail("the import that did not complete is " + m.From + "'s, not " + name + "'s: nothing resolved")
	}
	_, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		return failErr(err)
	}
	signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP)
	if err := endLeftoverImport(cwd, base, services, name); err != nil {
		return fail(err.Error())
	}
	removeSpools(base, name)
	// The command the operator ran, else this one on its environment.
	hint := sessionHint(cwd)
	rerun := cmp.Or(hint.Command, hint.On(cli.ImportFlag+" "+name+" --resolved"))
	again := offer(report.Fix, "fix what does not start, then run it again:", rerun, "fix what does not start, then run it again")
	// What an mnt import may have extracted goes to its owners first, as
	// a complete import does: a tar made anywhere carries its maker's
	// owners, and the services would start on them.
	if err := resolvedOwners(cwd, projectDir, services, name); err != nil {
		return failErr(fmt.Errorf("%w: the mark stays", err), again)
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
	if err := resolvedLanding(cwd, base, name, services, since); err != nil {
		return failErr(fmt.Errorf("%s's imported data did not land, as %w: the mark stays, and what the import kept down stays down", name, err),
			offer(report.Fix, "once that is fixed (the registry, Docker), run it again:", rerun, "once that is fixed (the registry, Docker), run it again"))
	}
	// Made again where devopsy's compose file gives a service another
	// image than its container's (another activation's container, a hold
	// gone): started, the old container would run its image on the
	// imported data.
	if err := restoreServices(cwd, services, restoreOpts{recreate: true, written: []string{name}}); err != nil {
		return failErr(fmt.Errorf("%w: the mark stays", err), again)
	}
	// What runs on the data now, as after an import that completed.
	if s, ok := cli.SyncFind(services, name); ok && s.Copy == cli.CopyVolumes {
		if set, err := copyImages(cwd); err == nil {
			_ = set.RanCut(base, remote.ReleaseFile(projectDir, ""))
		}
	}
	clearImportMark(base, name)
	report.Info("resolved: " + name + "'s data is accepted as it is, and what the import kept down runs again")
	return 0
}

// resolvedOwners gives the owned entries of name, when it is an mnt
// service, to their owners (ownMnt), in containers named as an import's
// owners' are (importContainer), for --resolved.
func resolvedOwners(cwd, projectDir string, services []cli.SyncService, name string) error {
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
	return ownMnt(context.Background(), mnt, owned, importContainer(cwd).with("-owners"))
}

// chunk is a read of a stream: data, or its error.
type chunk struct {
	b   []byte
	err error
}

// newChunks reads r in the background, for spoolUntil and awaitByte:
// one reader for the data and the byte after it.
func newChunks(r io.Reader) <-chan chunk {
	ch := make(chan chunk, 1)
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := r.Read(buf)
			ch <- chunk{append([]byte(nil), buf[:n]...), err}
			if err != nil {
				return
			}
		}
	}()
	return ch
}

// spoolUntil writes what in carries to w: to its end, or with end set to
// the end line, found in the stream, which it takes off; rest is what
// came after it. With quiet, a pause that long is the session gone. An
// end of the stream before the end line is a session cut.
func spoolUntil(in <-chan chunk, w io.Writer, end string, quiet time.Duration) (n int64, rest []byte, err error) {
	var timer *time.Timer
	var fired <-chan time.Time
	if quiet > 0 {
		timer = time.NewTimer(quiet)
		defer timer.Stop()
		fired = timer.C
	}
	var window []byte
	write := func(b []byte) error {
		m, err := w.Write(b)
		n += int64(m)
		return err
	}
	for {
		select {
		case c := <-in:
			window = append(window, c.b...)
			if end != "" {
				if i := bytes.Index(window, []byte(end)); i >= 0 {
					return n, window[i+len(end):], write(window[:i])
				}
				// What cannot be the start of the end line goes.
				if keep := len(end) - 1; len(window) > keep {
					if err := write(window[:len(window)-keep]); err != nil {
						return n, nil, err
					}
					window = window[len(window)-keep:]
				}
			}
			if c.err == io.EOF {
				if end != "" {
					return n, nil, errors.New("the data stopped before its end (the session was cut)")
				}
				return n, nil, write(window)
			}
			if c.err != nil {
				return n, nil, fmt.Errorf("reading stdin: %w", c.err)
			}
			if end == "" {
				if err := write(window); err != nil {
					return n, nil, err
				}
				window = window[:0]
			}
			if timer != nil {
				timer.Reset(quiet)
			}
		case <-fired:
			return n, nil, fmt.Errorf("nothing came for %s, the session is gone", quiet)
		}
	}
}

// awaitByte waits for a byte from the session after ImportMarker (rest
// is what came after the end line already), up to quiet: none, the
// session's end or an interrupt is no go.
func awaitByte(ctx context.Context, in <-chan chunk, rest []byte, quiet time.Duration) bool {
	if len(rest) > 0 {
		return true
	}
	timer := time.NewTimer(quiet)
	defer timer.Stop()
	select {
	case c := <-in:
		return len(c.b) > 0
	case <-timer.C:
	case <-ctx.Done():
	}
	return false
}

// composeName is the compose project at cwd: COMPOSE_PROJECT_NAME, which
// devopsy sets on a server, else what devopsy computes there.
func composeName(cwd string) string {
	if n := os.Getenv("COMPOSE_PROJECT_NAME"); n != "" {
		return n
	}
	return cmp.Or(projectVar(cwd, "COMPOSE_PROJECT_NAME"), "local")
}

// sessionHint is how a hint said on a server names the environment at cwd and the
// command the operator ran: the session's (remote.SessionFrom) when it is on that
// environment, else the release's DEVOPSY_TARGET for both forms of the address, else none
// (remote.Session.In). It only ever names a command in a hint: nothing decides or acts by it.
func sessionHint(cwd string) remote.Session {
	dir, _ := cli.FindProjectDir(cwd)
	return remote.SessionFrom(os.Getenv).In(remote.ReleaseNames(dir))
}

// seeHint is remote.SeeHint by h's address, else in words.
func seeHint(h remote.Session, what, flag string) report.Remedy {
	if h.Address == "" {
		return report.Hint("see " + what + " with " + flag + " on this environment")
	}
	return remote.SeeHint(h.Address, what, flag)
}

// offer is kind (report.Fix or report.Hint) offering cmd under text, or words alone when
// there is no command (no address known): never a placeholder, which copied fails.
func offer(kind func(string, ...string) report.Remedy, text, cmd, words string) report.Remedy {
	if cmd == "" {
		return kind(words)
	}
	return kind(text, cmd)
}

// projectVar is key in the environment devopsy computes for the project
// at cwd, "" when unset.
func projectVar(cwd, key string) string {
	if plan, err := cli.Build(cwd, []string{"--", "ps"}, os.Environ()); err == nil {
		for _, kv := range plan.Env {
			if v, ok := strings.CutPrefix(kv, key+"="); ok {
				return v
			}
		}
	}
	return ""
}

// importArgs parses --import's arguments: <service> [--accept-image
// <service>] [--yes] [--resolved], u what is wrong with them.
func importArgs(args []string) (name string, yes, resolved bool, accept []string, u *cli.UsageError) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--yes" || a == "-y":
			yes = true
		case a == "--resolved":
			resolved = true
		case a == "--accept-image" && valueMissing(args, i):
			return "", false, false, nil, &cli.UsageError{Flag: cli.ImportFlag + " --accept-image", Needs: serviceList}
		case a == "--accept-image":
			i++
			accept = acceptImage(accept, args[i])
		case name == "" && !strings.HasPrefix(a, "-"):
			name = a
		default:
			return "", false, false, nil, &cli.UsageError{Flag: cli.ImportFlag, Word: a}
		}
	}
	switch {
	case name == "":
		return "", false, false, nil, &cli.UsageError{Flag: cli.ImportFlag, Needs: "<service>"}
	case resolved && len(accept) > 0:
		return "", false, false, nil, &cli.UsageError{Flag: cli.ImportFlag + " --resolved", Word: "--accept-image"}
	}
	return name, yes, resolved, accept, nil
}

// runRemoteExport implements devopsy @<target> --export <service>: one
// session running devopsy --export in the current release, its stdout
// through as it is (never colored).
func runRemoteExport(t *remote.Target, projectName string, args []string, color bool) int {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return usage(t, cli.WordsError(cli.ExportFlag, args, "<service>"))
	}
	if term.IsTerminal(int(os.Stdout.Fd())) {
		return fail(cli.ExportFlag + " writes " + args[0] + "'s data to stdout: redirect it (> " + args[0] + ".data) or pipe it (| devopsy " + cli.ImportFlag + " " + args[0] + ")")
	}
	// stdin is a pipe kept open with a heartbeat: the server stops the
	// export when the session goes, even silently.
	r, w, err := os.Pipe()
	if err != nil {
		return fail(err.Error())
	}
	defer r.Close()
	defer w.Close()
	defer heartbeat(w)()
	code, err := remote.SSHWith(t, nil, "export "+remote.SyncWatchEnv+"=1\n"+remote.HeartbeatLine()+remote.ExportScript(t, projectName, args[0]), r, os.Stdout, false, nil)
	if err != nil {
		return fail(err.Error())
	}
	if code == sshLost {
		report.Say(report.ErrorLevel, lostSays(t, "", "the export is incomplete, and "+staysDown), nil, remote.SeeHint(targetRef(t), "its state", "--status"))
	}
	return code
}

// runRemoteImport implements devopsy @<target> --import <service> [--yes]:
// asks for the environment's name on the terminal (stdin is the data),
// then one session running devopsy --import in the current release, with
// stdin through and the end line after it. The server's first write waits
// for a byte (remote.ImportMarker), which devopsy sends unless
// interrupted: a Ctrl-C before it imports nothing, and after it the
// import goes on on the server, said; a second ends the session.
func runRemoteImport(t *remote.Target, projectName string, args []string, color bool) int {
	name, yes, resolved, accept, u := importArgs(args)
	if u != nil {
		return usage(t, *u)
	}
	if resolved {
		return runRemoteResolved(t, projectName, name, yes)
	}
	if term.IsTerminal(int(os.Stdin.Fd())) {
		return failErr(stdinFailure(name))
	}
	if !yes {
		if err := confirmImport(t, name); err != nil {
			return failErr(err)
		}
	}
	// stdin through, then the end line only once it ended cleanly: the
	// server tells a complete stream from a cut session by it.
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return fail(err.Error())
	}
	end := "\n-- devopsy import end " + hex.EncodeToString(nonce) + " --\n"
	// The session opens with the data's first byte: the server takes a
	// pause of remote.DataQuietBeats for a session gone, and a writer
	// may be slow to start (an export waiting for its environment's
	// sync lock, or dumping first). After that, data flows.
	in := bufio.NewReader(os.Stdin)
	_, _ = in.Peek(1)
	r, w, err := os.Pipe()
	if err != nil {
		return fail(err.Error())
	}
	// stdin stays open after the end line, for the byte; closed, the
	// server imports nothing.
	var mu sync.Mutex
	closed, started := false, false
	closeIn := func() {
		if !closed {
			closed = true
			w.Close()
		}
	}
	go func() {
		_, err := io.Copy(w, in)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			closeIn()
		} else if !closed {
			_, _ = io.WriteString(w, end)
		}
	}()
	errW, colored := remote.Terminal(os.Stderr, t)
	lm := &remote.LineMarker{Prefix: remote.ImportMarker, Found: func(string) {
		mu.Lock()
		defer mu.Unlock()
		if !closed {
			_, _ = w.Write([]byte{0})
			started = true
		}
	}}
	mw := lm.Writer(errW)
	ctx, kill := context.WithCancel(context.Background())
	defer kill()
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		// Gated: the data goes once the script holds the release lock,
		// so a session cut while it waits leaves an empty stdin there,
		// and nothing stops.
		code, err := remote.SSHStreams(remote.WithGate(remote.WithoutInterrupt(ctx)), t, nil, remote.HeartbeatLine()+remote.ImportScript(t, projectName, name, end, strings.Join(accept, " ")), r, nil, mw, false, nil)
		done <- result{code, err}
	}()
	var res result
	interrupted := false
wait:
	for {
		select {
		case res = <-done:
			break wait
		case <-sigs:
			mu.Lock()
			first := !interrupted
			interrupted = true
			if first && started {
				goesOnSays(t, "import of "+name, "", remote.SeeHint(targetRef(t), "how it ends", "--status")).say(report.Default(), report.WarnLevel)
			} else if first {
				report.Error("interrupted: nothing imported into @" + targetRef(t) + ", and what was stopped there comes back")
				closeIn()
				// What the pipe holds already never goes either: a script
				// still waiting for the lock then reads an empty stdin.
				r.Close()
			} else {
				kill()
			}
			mu.Unlock()
		}
	}
	mw.Flush()
	if colored != nil {
		colored.Flush()
	}
	r.Close()
	mu.Lock()
	closeIn()
	wasStarted := started
	mu.Unlock()
	if res.err != nil {
		return fail(res.err.Error())
	}
	switch {
	case wasStarted && ctx.Err() != nil:
		report.Say(report.WarnLevel, "the session is ended: the import of "+name+" on @"+targetRef(t)+" goes on by itself", nil, remote.SeeHint(targetRef(t), "how it ends", "--status"))
		return 130
	case wasStarted && res.code == sshLost:
		report.Say(report.ErrorLevel, lostSays(t, "during the import", "the import was under way there"), nil, remote.SeeHint(targetRef(t), "how it ends", "--status"))
		return sshLost
	case interrupted && !wasStarted:
		return 130
	case res.code == sshLost:
		// Before the byte the server waits for (ImportMarker), it never
		// writes: no byte within its quiet time, it restores what it
		// stopped (killed, the next lock-taker does).
		report.Say(report.ErrorLevel, lostSays(t, "before the import started", "nothing imported there, and "+staysDown), nil, remote.SeeHint(targetRef(t), "its state", "--status"))
		return sshLost
	}
	return res.code
}

// runRemoteResolved implements devopsy @<target> --import <service>
// --resolved: a read-only session finds the mark and what the import
// kept down (refusing there: no mark, another service's, a sync's, a
// restore's, or the import still running), asks for the environment's full name, then
// a session under the release lock checks again and starts them.
func runRemoteResolved(t *remote.Target, projectName, name string, yes bool) int {
	var out bytes.Buffer
	code, err := remote.SSH(t, remote.ResolvedCheckScript(t), bytes.NewReader(nil), &out, false)
	if err != nil {
		return fail(err.Error())
	}
	if code != 0 {
		return code
	}
	var mark *remote.Incomplete
	var down []string
	importing, settle := false, false
	for _, line := range strings.Split(out.String(), "\n") {
		key, value, _ := strings.Cut(strings.TrimRight(line, "\r"), "\t")
		if k, v, ok := strings.Cut(key, " "); ok && k == "stop" {
			down = append(down, v)
			continue
		}
		switch key {
		case "importing":
			importing = true
		case "settle":
			settle = true
		case "mark":
			mark = remote.ParseMark(value)
		}
	}
	switch {
	case importing:
		return failErr(&report.Failure{Msg: "an import into @" + targetRef(t) + " still runs: nothing resolved", Remedies: []report.Remedy{remote.SeeHint(targetRef(t), "it", "--status")}})
	case mark == nil:
		return fail("no import of " + name + " to resolve on @" + targetRef(t) + ": its data has no mark")
	case mark.IsRestore():
		fixes := remote.RestoreFixes(remote.HintAddress(t), mark.From, t.Parent != "")
		return failErr(&report.Failure{Msg: "the restore of snapshot " + mark.From + " into @" + targetRef(t) + " did not complete: --resolved is for imports: nothing resolved", Remedies: fixes})
	case !mark.IsImport() || settle:
		return failErr(&report.Failure{Msg: "@" + targetRef(t) + "'s data is from a sync that did not complete, and only a sync completes it: nothing resolved", Remedies: []report.Remedy{report.Fix("sync it:", "devopsy @"+remote.HintAddress(t)+" --sync"), remote.ResetFix(remote.HintAddress(t))}})
	case mark.From != name:
		return failErr(&report.Failure{Msg: "the import that did not complete on @" + targetRef(t) + " is " + mark.From + "'s, not " + name + "'s: nothing resolved", Remedies: []report.Remedy{report.Fix("resolve that one:", "devopsy @"+targetRef(t)+" "+cli.ImportFlag+" "+mark.From+" --resolved")}})
	}
	if !yes {
		// What the record holds is what starts: the imported service only
		// when it ran before the import.
		left := "nothing was left stopped"
		others := slices.DeleteFunc(slices.Clone(down), func(s string) bool { return s == name })
		switch {
		case slices.Contains(down, name) && len(others) > 0:
			left = name + " was left stopped with " + report.JoinAnd(others)
		case slices.Contains(down, name):
			left = name + " was left stopped"
		case len(others) == 1:
			left = others[0] + " was left stopped"
		case len(others) > 1:
			left = report.JoinAnd(others) + " were left stopped"
		}
		what := fmt.Sprintf("the import of %s into %s did not complete; %s: this starts them on the data the import left", name, t.Path, left)
		if err := typeToGoOn(what, nil, envWord(t), "nothing resolved", false, yesFix(commandWith(nil), false)); err != nil {
			return failErr(err)
		}
	}
	code, err = remote.SSH(t, remote.ResolvedScript(t, projectName, name), bytes.NewReader(nil), nil, false)
	if err != nil {
		return fail(err.Error())
	}
	if code == sshLost {
		report.Say(report.ErrorLevel, lostSays(t, "", "the import of "+name+" may not be resolved there"), nil,
			report.Hint("this shows whether its mark is still there:", "devopsy @"+targetRef(t)+" --status"), report.Fix("", "devopsy @"+targetRef(t)+" --import "+name+" --resolved"))
	}
	return code
}

// confirmImport asks for the environment's name before its data is
// replaced, like --sync, on the terminal itself: stdin carries the data.
// Without a terminal it fails: --yes is the way there.
func confirmImport(t *remote.Target, name string) error {
	where := t.Host + ":" + t.Path
	return typeToGoOn(fmt.Sprintf("this replaces %s's data on @%s (%s) with what stdin carries", name, targetRef(t), where), nil,
		envWord(t), "nothing imported", true, yesFix(commandWith(nil), true))
}

// stdinFailure is an import of name run at a terminal: it reads the data from stdin, from an
// export or a file, in words: no file's name is known to offer a command with.
func stdinFailure(name string) error {
	return &report.Failure{Msg: cli.ImportFlag + " reads " + name + "'s data from stdin", Remedies: []report.Remedy{
		report.Fix("pipe another environment's " + cli.ExportFlag + " " + name + " into it, or give it a file " + report.Example("< "+name+".tar")),
	}}
}

// dataOf names a service's data as a tar of it carries it: its entries of mnt, then its
// volumes, "none" without either.
func dataOf(s cli.SyncService) string {
	var parts []string
	for _, d := range s.Dirs {
		parts = append(parts, "mnt/"+d)
	}
	for _, v := range cli.VolumeKeys(s.Volumes) {
		parts = append(parts, "the volume "+v)
	}
	return cmp.Or(strings.Join(parts, ", "), "none")
}
