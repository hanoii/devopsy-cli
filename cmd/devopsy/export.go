package main

import (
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
	"golang.org/x/term"
)

// --export on the server: one service's data to stdout, its services stopped around the copy.

// runExport implements devopsy --export <service>: its data on stdout,
// everything said on stderr. On a target it is an operation of the activity log's (export),
// started once it catches signals and before its checks, so every return ends it.
func runExport(cwd string, args []string) int {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return usage(nil, cli.WordsError(cli.ExportFlag, args, "<service>"))
	}
	name := args[0]
	projectDir, err := cli.FindProjectDir(cwd)
	if err != nil {
		return failErr(err)
	}
	base := filepath.Dir(cwd)
	onTarget := cli.InRelease(projectDir)
	ctx, stop := interruptible()
	defer stop()
	// On a target, what an operation cut off here left (killed outright) is ended first, as cut,
	// under the sync lock ExportScript holds (the release lock held shared, no script sweeps),
	// signals caught so none cuts an end halfway, before this export's own record is made: no
	// start replaces a record, and settleStops starts what one left stopped after its cut, as a
	// push sweeps.
	if onTarget {
		sweepHeld(base, "", false)
	}
	op := startOp(projectDir, base, activity.KindExport, func(l *activity.Line) { setService(l, name) })
	op.phase = phaseCheck
	if term.IsTerminal(int(os.Stdout.Fd())) {
		return op.fail(report.Refused(errors.New(cli.ExportFlag + " writes " + name + "'s data to stdout: redirect it (> " + name + ".data) or pipe it (| devopsy " + cli.ImportFlag + " " + name + ")")))
	}
	// Its load, before anything changed: a wait in it that gave up (a uid claim's, the door's)
	// is a give-up.
	_, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		return op.fail(lockGaveUp(err))
	}
	s, err := dataService(services, name)
	if err != nil {
		return op.fail(err)
	}
	// On a target, what a snapshot's take or a push killed outright left stopped starts again
	// first (ExportScript holds the release lock shared and the sync lock).
	if onTarget {
		if err := settleStops(cwd, base); err != nil {
			return op.fail(err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(base, remote.SyncIncompleteFile)); err == nil {
		if m := remote.ParseMark(string(data)); m.IsImport() {
			report.Warn("the import of " + m.From + " into this environment did not complete: exporting the data as it is")
		} else if m.IsRestore() {
			report.Warn("the restore of snapshot " + m.From + " into this environment did not complete: exporting the data as it is")
		} else {
			report.Warn("this environment's data is from a sync that did not complete: exporting it anyway")
		}
	}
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
			return op.fail(report.Refused(fmt.Errorf("%s is labeled %s=%s: the project needs an executable .devopsy/capabilities/%s/export", name, cli.DataCopyLabel, cli.CopyCustom, cli.DataCapability)))
		}
	default:
		if mnt, err = dataMnt(projectDir); err != nil {
			return op.fail(fmt.Errorf("the project's mnt: %w", err))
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
				return op.fail(interrupted(ctx, err))
			}
			if !ok {
				report.Info("the volume " + v.Key + " does not exist: skipped")
				continue
			}
			vols = append(vols, v)
		}
		if len(entries) == 0 && len(vols) == 0 {
			return op.fail(report.Refused(errors.New("nothing to export: " + name + " mounts nothing that exists under .devopsy/mnt, nor a named volume")))
		}
		if e := symlinkEntry(mnt, entries); e != "" {
			return op.fail(report.Refused(errors.New("mnt/" + e + " is a symlink: a tar would carry only the link: make it a directory, mounting what it points to there, to export it")))
		}
		if err := ensureUtilImage(ctx); err != nil {
			return op.fail(interrupted(ctx, err))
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
	if onTarget {
		if err := gateBeforeStop(cwd, cwd, set); err != nil {
			return op.fail(err)
		}
	}
	// On a target recorded, as a push's stops are: an export killed
	// outright leaves them for the next settle to start, --status naming
	// them meanwhile (review round 6: prod stayed down, unrecorded).
	// A clone an earlier export or push left (its devopsy killed
	// outright): ExportScript holds the sync lock, so none is in use.
	// On a target where the data clones by reflinks, what it stops is
	// down for the clone only, the tar made from it (as a sync's copy):
	// checked before anything stops.
	d := dataSet{mnt: mnt, entries: entries, volumes: vols}
	id := fmt.Sprintf("export.%d", os.Getpid())
	canClone := false
	if onTarget && s.Copy == cli.CopyVolumes {
		if err := removeLeftoverClones(composeName(cwd), base); err != nil {
			return op.fail(err)
		}
		canClone = slices.Contains(cli.StoppedNames(set), name) && cloneCheck(ctx, composeName(cwd), base, id, d)
	}
	checked := filepath.Join(base, remote.SyncClonePrefix+id)
	if ctx.Err() != nil {
		// Cancelled before anything stops (during the check, say).
		_ = os.Remove(checked)
		return op.fail(fmt.Errorf("export %s: %w: nothing exported", name, errInterrupted))
	}
	// What it stopped comes back: what the record still names after a restore that failed is
	// left down, on its end (live-services-down once exported, else failed in its start).
	var restoreErr error
	restored := false
	ends := func(err error, code int) int {
		if restoreErr != nil {
			code = failErr(restoreErr)
			var down []string
			if onTarget {
				rec, _ := readSyncRecord(cwd)
				down = rec.stops
			}
			if err == nil {
				return op.leftDown(down, code)
			}
			return op.failedDown(phaseStart, down, code)
		}
		return op.exit(err, code)
	}
	timer := report.Default().Timer()
	op.phase = phaseStop
	stopped, restore, err := stopSet(cwd, set, onTarget)
	if err != nil {
		if canClone {
			_ = os.Remove(checked)
		}
		code := failErr(err)
		restoreErr = restore()
		return ends(err, code)
	}
	if canClone && slices.Contains(stopped, name) {
		op.phase = phaseClone
		if clone, ok := syncClone(ctx, composeName(cwd), base, id, d); ok {
			defer func() {
				if err := removeClone(context.Background(), cloneContainer(composeName(cwd), id).with("-unclone"), base, filepath.Base(clone)); err != nil {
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
	op.phase = phaseExport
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
					err = merr
					break
				}
				run = append(run, "--mount", m+",readonly")
			}
			if err == nil {
				for _, v := range vols {
					run = append(run, "-v", v.Name+":/x/"+v.Key+":ro")
				}
				run = append(append(run, remote.UtilImage, "sh", "-c", exportTarScript, "sh"), append(entries, cli.VolumeKeys(vols)...)...)
				err = dockerRunIO(ctx, newContainer("export", composeName(cwd), strconv.Itoa(os.Getpid()), remote.TaskExport), nil, os.Stdout, run...)
			}
		}
	}
	code := 0
	if err != nil {
		err = interrupted(ctx, err)
		err = fmt.Errorf("export %s: %w: what was written is incomplete", name, err)
		code = failErr(err)
	}
	if !restored {
		restoreErr = restore()
	}
	if code == 0 && restoreErr == nil {
		timer.Stop("exported " + name)
	}
	return ends(err, code)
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
