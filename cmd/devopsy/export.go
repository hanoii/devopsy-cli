package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"golang.org/x/term"
)

// --export on the server: one service's data to stdout, its services stopped around the copy.

// runExport implements devopsy --export <service>: its data on stdout,
// everything said on stderr.
func runExport(cwd string, args []string) int {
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
		return failErr(err)
	}
	// On a target, what a snapshot's take or a push killed outright left stopped starts again
	// first (ExportScript holds the release lock shared and the sync lock), the operation that
	// left it ended as cut before, as a push sweeps.
	if cli.InRelease(projectDir) {
		sweepHeld(filepath.Dir(cwd), "")
		if err := settleStops(cwd, filepath.Dir(cwd)); err != nil {
			return failErr(err)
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
			return failErr(fmt.Errorf("the project's mnt: %w", err))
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
				return failErr(err)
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
			return failErr(err)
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
			return failErr(err)
		}
		canClone = slices.Contains(cli.StoppedNames(set), name) && cloneCheck(ctx, composeName(cwd), filepath.Dir(cwd), id, d)
	}
	checked := filepath.Join(filepath.Dir(cwd), remote.SyncClonePrefix+id)
	if ctx.Err() != nil {
		// Cancelled before anything stops (during the check, say).
		_ = os.Remove(checked)
		return failErr(fmt.Errorf("export %s: %w: nothing exported", name, errInterrupted))
	}
	timer := report.Default().Timer()
	stopped, restore, err := stopSet(cwd, set, onTarget)
	if err != nil {
		if canClone {
			_ = os.Remove(checked)
		}
		code := failErr(err)
		if err := restore(); err != nil {
			failErr(err)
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
					report.SayErr(report.WarnLevel, fmt.Errorf("removing the export's clone: %w", err))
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
					return failErr(merr)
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
		code = failErr(fmt.Errorf("export %s: %w: what was written is incomplete", name, err))
	}
	if !restored {
		restoreErr = restore()
	}
	if restoreErr != nil {
		code = failErr(restoreErr)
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
		set := &images.Set{Docker: images.CLI{Door: behindDoor()}, Name: composeName(cwd), Out: errOut,
			ListAll: func(string) ([]images.Service, error) { return localServices(cwd) }}
		return set.ExportData("", "", name)
	}
	set, err := serverImages(cwd, composeName(cwd), errOut)
	if err != nil {
		report.SayErr(report.WarnLevel, fmt.Errorf("not recording the images that ran on %s's data: %w", name, err))
		return ""
	}
	return set.ExportData(filepath.Dir(cwd), remote.ReleaseFile(filepath.Join(cwd, cli.ProjectDirName), ""), name)
}
