package main

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/shutdown"
)

// The shutdown's gate (setup.ShutdownGate): the stop closes it before it stops anything, and the
// start after it opens it as it ends, so no release, sync or other change of an environment
// begins between the two: every script taking an environment's release lock waits while it is
// closed (remote's releaseLock, runShutdownGate). Rules: internals/server-setup.md (Shutdown).

// shutdownLockWait bounds the stop's wait for the operations under way in the deploy user's
// environments, within its own bound.
const shutdownLockWait = time.Minute

// gateWait bounds a script's wait for the gate to open: the start's bound, and a minute for
// Docker's own start before it.
const gateWait = shutdownStartBound + time.Minute

// closeGate closes the gate at path, synced, so it outlasts the reboot, and unmarked: the record
// beside it is not yet the shutdown's own.
func closeGate(path string) error { return setup.WriteFile(path, nil, 0o644) }

// gateMark is what a closed gate holds once the stop that closed it wrote its record
// (markGate): the record then holds only what ran under it, every operation ended.
const gateMark = "recorded\n"

// markGate marks the gate at path closed over its stop's own record.
func markGate(path string) error { return setup.WriteFile(path, []byte(gateMark), 0o644) }

// gateMarked says whether the gate at path is closed and marked (markGate): a record found then
// is its stop's own, and a cut it holds is from before the shutdown. A gate closed by anything
// else (--reboot, a stop that refused once it closed it) is closed over a record that may be
// older, an operation run since on what it holds.
func gateMarked(path string) bool {
	data, err := os.ReadFile(path)
	return err == nil && string(data) == gateMark
}

// errNoStart is a gate not closed where no start follows the shutdown to open it again.
var errNoStart = errors.New(setup.BootUnit + " is not enabled, so nothing would start the containers again")

// closeForStop closes the gate at path for the shutdown's stop where a start follows to open it
// again (bootLink there), errNoStart where none does: a gate nothing opens holds every change off
// for good. A gate found marked (gateMarked) stays as it is, marked says so: closed since a stop
// wrote the record there, no operation ran since. Any other is closed unmarked, the stop's own,
// so a --reboot that closed it no longer opens it (openRebootGate).
func closeForStop(path, bootLink string) (marked bool, err error) {
	if _, err := os.Stat(bootLink); err != nil {
		return false, errNoStart
	}
	if gateMarked(path) {
		return true, nil
	}
	return false, closeGate(path)
}

// rebootMark is what a gate --reboot closed holds, which it alone opens again (openRebootGate).
const rebootMark = "reboot\n"

// closeForReboot closes the gate at path for --reboot, as closeForStop, where it is open: closed
// says it closed it, the one gate it may open again. One found closed is a stop's or a start's
// under way, which takes it on.
func closeForReboot(path, bootLink string) (closed bool, err error) {
	if _, err := os.Stat(bootLink); err != nil {
		return false, errNoStart
	}
	if gateClosed(path) {
		return false, nil
	}
	return true, setup.WriteFile(path, []byte(rebootMark), 0o644)
}

// openRebootGate opens the gate at path where it still holds rebootMark: a stop since closed it
// as its own.
func openRebootGate(path string) error {
	if data, err := os.ReadFile(path); err != nil || string(data) != rebootMark {
		return nil
	}
	return openGate(path)
}

// userGate is the hold on new changes of the project user user beside the gate at path: closed
// by the start before it opens the gate, opened once it started that user's projects, so none of
// that user's changes begins under them. Only the deploy user writes it.
func userGate(path, user string) string { return path + "." + user }

// gateHolds says whether the gate at path, or user's own hold beside it, is closed: what a script
// as user waits for (releaseLock, runShutdownGate).
func gateHolds(path, user string) bool {
	return gateClosed(path) || user != "" && gateClosed(userGate(path, user))
}

// userGates are the project users whose hold beside the gate at path is closed.
func userGates(path string) []string {
	matches, _ := filepath.Glob(path + ".*")
	var users []string
	for _, m := range matches {
		users = append(users, strings.TrimPrefix(m, path+"."))
	}
	return users
}

// shutdownSetupFix is the fix that starts again what a shutdown stopped, which ends its hold.
func shutdownSetupFix() report.Remedy {
	return report.Offer(report.Fix, "start again what the shutdown stopped, which ends the shutdown's hold on new changes:", remote.ServerCommand(sessionServer(), "--server-setup"))
}

// startAgainFix is shutdownSetupFix where no hold is on.
func startAgainFix() report.Remedy {
	return report.Offer(report.Fix, "start again what the shutdown stopped:", remote.ServerCommand(sessionServer(), "--server-setup"))
}

// openGate opens the gate at path; an open one stays open.
func openGate(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// holdNotEnded says, on log, that the gate, or user's own hold beside it, did not open (err):
// what it holds off waits, then fails, until a setup starts the boot unit again.
func holdNotEnded(log *report.Logger, user string, err error) {
	msg, held := "the shutdown's hold on new changes did not end: ", "releases and other changes on this server wait for its end, then fail"
	if user != "" {
		msg, held = "the shutdown's hold on new changes did not end for "+user+": ", user+"'s releases and other changes wait for its end, then fail"
	}
	log.Say(report.WarnLevel, msg+log.Words(err), []string{held}, shutdownSetupFix())
}

// gateClosed says whether the gate at path is closed: anything there but nothing at all.
func gateClosed(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// runShutdownGate implements the hidden ShutdownGateFlag <user>, a script's wait for the shutdown's
// gate, and its user's own hold beside it (userGate), to open before it takes an environment's release lock again (releaseLock), as the deploy user
// or a project user: announced and bounded as a lock's wait, exit LockGaveUpExit past it, before
// anything changed.
func runShutdownGate(args []string) int {
	if len(args) != 1 {
		return usage(nil, cli.WordsError(remote.ShutdownGateFlag, args, "<user>"))
	}
	gate := deployUserHost().path(setup.ShutdownGate)
	// The script's user, as its own test of the hold read it: one name for both, or a script
	// that found a hold this wait does not would take its lock and let it go without end.
	me := args[0]
	w := boundedWait{what: "this server's start after its shutdown", bound: gateWait, every: time.Second}
	err := w.wait(context.Background(), report.Default(), func() (bool, error) { return !gateHolds(gate, me), nil })
	if err != nil {
		sayGateLeft(report.Default(), asProjectUserStep(), err)
		return remote.LockGaveUpExit
	}
	return 0
}

// sayGateLeft says, through log, that the gate's wait gave up, err: what held it is W0017's (no
// start after the shutdown ended), the admin's to fix, the deploy user's own way out, a project
// user's (projectUser) to pass on, said as a code either way (Logger.SayCode), so its line
// (OnCode) is written or asked as every code's.
func sayGateLeft(log *report.Logger, projectUser bool, err error) {
	if projectUser {
		log.SayCode(report.ErrorLevel, report.ShutdownLeft, []string{log.Words(err), report.ShutdownLeft.ForAdmin()})
		return
	}
	log.SayCode(report.ErrorLevel, report.ShutdownLeft, []string{log.Words(err)}, shutdownSetupFix())
}

// ownBases are the deploy user's environments' directories by compose name, with an error for
// what did not read.
func ownBases() (map[string]string, error) {
	r, err := remote.ReleaseSettings()
	if err != nil {
		return nil, err
	}
	bases, err := deployEnvBases(r.Root)
	out := map[string]string{}
	for _, base := range bases {
		if rel, err := filepath.Rel(r.Root, base); err == nil {
			out[composeNameOf(filepath.ToSlash(rel))] = base
		}
	}
	return out, err
}

// holdOwn takes the release lock of each of the deploy user's environments (bases, by compose
// name), waiting at most s.lockWait for the operations under way there, and returns what lets
// go of them and the compose names of those still busy then: the stop leaves those running,
// and out of its record, the operation's own marks keeping down what it stopped.
func (s shutdownStep) holdOwn(ctx context.Context, bases map[string]string) (release func(), busy []string) {
	held := map[string]*os.File{}
	release = func() {
		for _, f := range held {
			pathlock.Release(f)
		}
	}
	names := slices.Sorted(maps.Keys(bases))
	try := func() (bool, error) {
		busy = busy[:0]
		for _, name := range names {
			if held[name] != nil {
				continue
			}
			f, taken, err := tryLock(filepath.Join(bases[name], ".lock"), os.O_CREATE|os.O_WRONLY)
			switch {
			case taken:
				busy = append(busy, name)
			case err == nil:
				held[name] = f
			}
			// An environment going away (--destroy) holds nothing to wait for.
		}
		return len(busy) == 0, nil
	}
	w := boundedWait{what: "the releases and other changes under way", bound: s.lockWait, every: s.every}
	if err := w.wait(ctx, s.log, try); err != nil && len(busy) > 0 {
		s.log.Warn(s.log.Words(err), "left running, out of the shutdown's record: "+strings.Join(busy, ", "),
			"the system kills their containers at the end of the shutdown, which cuts the change under way in each, and Docker starts the containers again after the boot by their restart policy")
	}
	return release, slices.Clone(busy)
}

// without is cs but those of the environments of compose names names: their compose project's,
// and those devopsy runs for an operation there (remote.EnvLabel).
func without(cs []shutdown.Container, names []string) []shutdown.Container {
	return slices.DeleteFunc(cs, func(c shutdown.Container) bool {
		return slices.Contains(names, c.Project()) || slices.Contains(names, c.Labels[remote.EnvLabel])
	})
}

// The cut kinds (cutKind), each its words (cutKindWords), and cutBusy, an operation under way
// (envCut).
const (
	cutSync    = "sync"
	cutStops   = "stops"
	cutRelease = "release"
	cutBusy    = "busy"
)

// cutKind says what an operation cut in the environment at base left there, read as --status
// reads it (sweepState): a sync's, an import's or a restore's mark or files (cutSync), services a
// stop record keeps down (cutStops), a cut activation's mark on the current release
// or a sync's holder's (cutRelease); "" for nothing. A compose start there would start what the operation stopped, as
// a dependency of what runs.
func cutKind(base string) (string, error) {
	st, err := readSweepState(base)
	switch {
	case err != nil:
		return "", err
	case st.mark != nil || st.partial != "" || st.filesID != "":
		return cutSync, nil
	case st.left != "" || len(st.leftMake) > 0:
		return cutStops, nil
	case st.cut != nil:
		return cutRelease, nil
	}
	return "", nil
}

// envCut is cutKind of the environment at base, read holding its release lock, never waiting:
// cutBusy where an operation holds it, since what one under way wrote reads as a cut. With no
// lock there, no operation ever ran.
func envCut(base string) (string, error) {
	l, busy, err := tryLock(filepath.Join(base, ".lock"), os.O_RDONLY)
	switch {
	case busy:
		return cutBusy, nil
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return "", err
	default:
		defer pathlock.Release(l)
	}
	return cutKind(base)
}

// cutKindWords is what a cut kind says of an environment; any kind it does not know (a project
// user's read answers what that user makes it) is a cut.
func cutKindWords(kind string) string {
	switch kind {
	case cutSync:
		return "a sync, an import or a restore was cut there"
	case cutRelease:
		return "a release, a rollback, a restore or a sync was cut there before its run step ended"
	}
	return "an operation was cut there"
}

// doorCuts reads, as each project user, what a cut left in its environments, each user's tree
// listed once, the first time one of its projects asks: a slow answer delays that user's
// projects alone.
type doorCuts struct {
	mu    sync.Mutex
	trees map[string]*sync.Once
	envs  map[string]map[string]string
}

// cut is what a cut left in user's environment of compose name name (cutKind, read as user
// through the door, its answer capped), an error when none of user's is name.
func (d *doorCuts) cut(ctx context.Context, user, name string) (string, error) {
	d.mu.Lock()
	if d.trees == nil {
		d.trees, d.envs = map[string]*sync.Once{}, map[string]map[string]string{}
	}
	once := d.trees[user]
	if once == nil {
		once = &sync.Once{}
		d.trees[user] = once
	}
	d.mu.Unlock()
	once.Do(func() {
		bases := map[string]string{}
		if r, err := remote.ReleaseSettings(); err == nil {
			for tree, who := range doorTrees(r.Root) {
				if who != user {
					continue
				}
				for _, e := range treeEnvironments(who, tree, doorTreeWait) {
					bases[composeNameOf(e.Path)] = filepath.Join(filepath.Dir(tree), e.Path)
				}
			}
		}
		d.mu.Lock()
		d.envs[user] = bases
		d.mu.Unlock()
	})
	d.mu.Lock()
	base, ok := d.envs[user][name]
	d.mu.Unlock()
	if !ok {
		return "", errors.New("no environment of " + user + "'s was found for " + name)
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	out, err := doorAnswer(doorRead(user, "cut", base), 64, runAlone(doorTreeWait))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
