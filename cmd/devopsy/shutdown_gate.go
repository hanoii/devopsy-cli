package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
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

// closeGate closes the gate at path, synced, so it outlasts the reboot.
func closeGate(path string) error { return setup.WriteFile(path, nil, 0o644) }

// openGate opens the gate at path; an open one stays open.
func openGate(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// holdNotEnded says, on log, that the gate did not open (err): what it holds off waits, then
// fails, until a setup starts the boot unit again.
func holdNotEnded(log *report.Logger, err error) {
	log.Say(report.WarnLevel, "the shutdown's hold on new changes did not end: "+log.Words(err),
		[]string{"releases and other changes on this server wait for its end, then fail"},
		report.Offer(report.Fix, "start again what the shutdown stopped, which ends the shutdown's hold on new changes:", remote.ServerCommand(sessionServer(), "--server-setup")))
}

// gateClosed says whether the gate at path is closed: anything there but nothing at all.
func gateClosed(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// runShutdownGate implements the hidden ShutdownGateFlag, a script's wait for the shutdown's gate
// to open before it takes an environment's release lock again (releaseLock), as the deploy user
// or a project user: announced and bounded as a lock's wait, exit LockGaveUpExit past it, before
// anything changed.
func runShutdownGate(args []string) int {
	if len(args) != 0 {
		return usage(nil, cli.WordsError(remote.ShutdownGateFlag, args))
	}
	gate := deployUserHost().path(setup.ShutdownGate)
	w := boundedWait{what: "this server's start after its shutdown", bound: gateWait, every: time.Second}
	err := w.wait(context.Background(), report.Default(), func() (bool, error) { return !gateClosed(gate), nil })
	if err != nil {
		// What held it is W0017's (no start after the shutdown ended), the admin's to fix: the
		// deploy user's own way out, a project user's to pass on.
		log := report.Default()
		if asProjectUserStep() {
			log.Say(report.ErrorLevel, report.ShutdownLeft.Msg(), []string{log.Words(err), report.ShutdownLeft.ForAdmin()})
		} else {
			log.SayCode(report.ErrorLevel, report.ShutdownLeft, []string{log.Words(err)},
				report.Offer(report.Fix, "start again what the shutdown stopped, which ends the shutdown's hold on new changes:", remote.ServerCommand(sessionServer(), "--server-setup")))
		}
		return remote.LockGaveUpExit
	}
	return 0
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

// holdOwn takes the release lock of each of the deploy user's environments, waiting at most
// s.lockWait for the operations under way there, and returns what lets go of them and the
// compose names of those still busy then: what runs there owns them, and the reboot cuts it.
func (s shutdownStep) holdOwn(ctx context.Context) (release func(), busy []string) {
	if s.bases == nil {
		return func() {}, nil
	}
	bases, err := s.bases()
	if err != nil {
		s.log.Warn("the deploy user's environments were not all read: "+s.log.Words(err), "a release or another change under way in an environment not read is not waited for")
	}
	held := map[string]*os.File{}
	release = func() {
		for _, f := range held {
			pathlock.Release(f)
		}
	}
	names := slices.Sorted(func(yield func(string) bool) {
		for name := range bases {
			if !yield(name) {
				return
			}
		}
	})
	try := func() (bool, error) {
		busy = busy[:0]
		for _, name := range names {
			if held[name] != nil {
				continue
			}
			f, err := os.OpenFile(filepath.Join(bases[name], ".lock"), os.O_CREATE|os.O_WRONLY|syscall.O_CLOEXEC, 0o644)
			if err != nil {
				// An environment going away (--destroy) holds nothing to wait for.
				continue
			}
			if ok, err := tryFlock(f, syscall.LOCK_EX); err != nil || !ok {
				f.Close()
				busy = append(busy, name)
				continue
			}
			held[name] = f
		}
		return len(busy) == 0, nil
	}
	w := boundedWait{what: "the releases and other changes under way", bound: s.lockWait, every: s.every}
	if err := w.wait(ctx, s.log, try); err != nil && len(busy) > 0 {
		s.log.Warn(s.log.Words(err), "left out of the shutdown's record, so the start after the boot leaves them down: "+strings.Join(busy, ", "),
			"the shutdown cuts the change under way in each, and --status of each says how to settle the cut")
	}
	return release, slices.Clone(busy)
}

// without is cs but those of the compose projects names.
func without(cs []shutdown.Container, names []string) []shutdown.Container {
	return slices.DeleteFunc(cs, func(c shutdown.Container) bool { return slices.Contains(names, c.Project()) })
}

// The cut kinds (cutKind), each its words (cutKindWords).
const (
	cutSync    = "sync"
	cutStops   = "stops"
	cutRelease = "release"
)

// cutKind says what an operation cut in the environment at base left there, read as --status
// reads it (sweepState): a sync's, an import's or a restore's mark or files (cutSync), services a
// stop record keeps down (cutStops), a cut activation's mark on the current release
// (cutRelease); "" for nothing. A compose start there would start what the operation stopped, as
// a dependency of what runs.
func cutKind(base string) string {
	st := sweepState(base)
	switch {
	case st.mark != nil || st.partial != "" || st.filesID != "" || st.wiping:
		return cutSync
	case st.left != "" || len(st.leftMake) > 0:
		return cutStops
	case st.cut != nil:
		return cutRelease
	}
	return ""
}

// cutKindWords is what a cut kind says of an environment; any kind it does not know (a project
// user's read answers what that user makes it) is a cut.
func cutKindWords(kind string) string {
	switch kind {
	case cutSync:
		return "a sync, an import or a restore was cut there"
	case cutRelease:
		return "a release, a rollback or a restore was cut there"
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
