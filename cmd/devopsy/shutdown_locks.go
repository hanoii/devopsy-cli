package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/shutdown"
)

// The start's locks: before it starts anything, the start after a shutdown asks for the release
// lock of every environment it will act on, the deploy user's its own (takeLockIn), a project
// user's held as that user through the door (--door-hold), and holds them all until it ends,
// so no release, sync or other change of those environments runs beside it. Rules:
// internals/server-setup.md (Shutdown).

// startEnv is an environment a start locks: its directory, and its project user, "" for the
// deploy user's.
type startEnv struct{ base, user string }

// envHold is a start's hold of one environment's release lock, asked for at once and awaited by
// the project's start (wait): what a cut operation left there (a cutKind), whether the lock was
// held by another when first asked for (waited), the error that left it untaken (err, the
// project then kept down), or why no hold was possible at all (unheld, the project then started
// container by container, errHoldUnheld when it has no cause of its own to say), and whether
// that is because no environment of the project's user was found for it (noEnv).
type envHold struct {
	done    chan struct{}
	release func()
	cut     string
	waited  bool
	err     error
	unheld  error
	noEnv   bool
}

// wait waits for h's lock, or ctx's end.
func (h *envHold) wait(ctx context.Context) error {
	select {
	case <-h.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// startEnvs are the environments a start locks by compose name: the deploy user's environments
// (deployEnvBases), and those of users, each project user's as that user lists its tree
// (treeEnvironments). An environment that does not read is said: a deploy user's project then
// starts with no lock, as a project of no environment does, and a project user's container by
// container.
func startEnvs(users []string) map[string]startEnv {
	log := report.Default()
	out := map[string]startEnv{}
	r, err := remote.ReleaseSettings()
	if err != nil {
		log.Warn("the deploy user's environments were not all read: "+log.Words(err), "a project whose environment was not read starts without its release lock")
		return out
	}
	bases, err := deployEnvBases(r.Root)
	for _, base := range bases {
		if rel, err := filepath.Rel(r.Root, base); err == nil {
			out[composeNameOf(filepath.ToSlash(rel))] = startEnv{base: base}
		}
	}
	if err != nil {
		log.Warn("the deploy user's environments were not all read: "+log.Words(err), "a project whose environment was not read starts without its release lock")
	}
	for tree, who := range doorTrees(r.Root) {
		if !slices.Contains(users, who) {
			continue
		}
		for _, e := range treeEnvironments(who, tree, doorTreeWait) {
			out[composeNameOf(e.Path)] = startEnv{base: filepath.Join(filepath.Dir(tree), e.Path), user: who}
		}
	}
	return out
}

// holdEnvs asks at once for the release lock of the environment of every project of groups
// that envs holds, each awaited until until, and returns the holds by project name, for each
// project's start to wait for its own: a lock busy at the start is most often a release begun
// right after the boot, which the start then runs after. ctx's end (a signal) ends the waits.
func (s shutdownStep) holdEnvs(ctx context.Context, groups []shutdown.Group, envs map[string]startEnv, until time.Time) map[string]*envHold {
	holds := map[string]*envHold{}
	for _, g := range groups {
		for _, p := range g.Projects {
			env, ok := envs[p.Name]
			if !ok || env.user != p.User {
				if p.User != "" {
					// A project user's with no environment of that user's: nothing to lock, and
					// nothing to read of what a cut left, so started as Docker's policy would.
					h := &envHold{done: make(chan struct{}), unheld: errHoldUnheld, noEnv: true}
					close(h.done)
					holds[p.Name] = h
				}
				continue
			}
			h := &envHold{done: make(chan struct{})}
			holds[p.Name] = h
			w := boundedWait{what: p.Name + "'s release lock", held: "a release or another change", bound: max(time.Until(until).Truncate(time.Second), time.Second)}
			go func() {
				defer close(h.done)
				if env.user == "" {
					l, waited, err := takeLockIn(ctx, filepath.Join(env.base, ".lock"), syscall.LOCK_EX, w, s.log)
					if err != nil {
						h.err = err
						return
					}
					h.release, h.cut, h.waited = func() { l.Close() }, cutKind(env.base), waited
					return
				}
				hold := s.holdAs
				if hold == nil {
					hold = doorHoldAs
				}
				hold(ctx, env, w, s.log, h)
			}()
		}
	}
	return holds
}

// releaseHolds lets go of every lock holds took, once their waits ended.
func releaseHolds(holds map[string]*envHold) {
	for _, h := range holds {
		go func() {
			<-h.done
			if h.release != nil {
				h.release()
			}
		}()
	}
}

// The cut kinds a hold says (cutKind), each its words (cutKindWords).
const (
	cutSync    = "sync"
	cutStops   = "stops"
	cutRelease = "release"
)

// cutKind says what an operation cut in the environment at base left there, as --status reads
// it (remote.CutLines): a sync's, an import's or a restore's mark or files (cutSync), services a
// stop record keeps down (cutStops), a cut activation's mark (cutRelease); "" for nothing. A
// compose start there would start what the operation stopped, as a dependency of what runs.
func cutKind(base string) string {
	there := func(name string, full bool) bool {
		fi, err := os.Stat(filepath.Join(base, name))
		return err == nil && (!full || fi.Size() > 0)
	}
	switch {
	case there(remote.SyncIncompleteFile, false) || there(remote.SyncWipingFile, false) || there(remote.SyncStartedFile, false) || there(remote.SyncTakenFile, false):
		return cutSync
	case there(remote.SyncStateFile, true):
		return cutStops
	case there(remote.ActivatingFile, false):
		return cutRelease
	}
	return ""
}

// cutKindWords is what a cut kind says of an environment; any kind it does not know (a project
// user's hold answers what that user makes it) is a cut.
func cutKindWords(kind string) string {
	switch kind {
	case cutSync:
		return "a sync, an import or a restore was cut there"
	case cutRelease:
		return "a release, a rollback or a restore was cut there"
	}
	return "an operation was cut there"
}

// doorHoldFlag is the hold of a project user's environment's release lock, run as that user
// (runDoorHold), and doorHoldBusy its exit when the lock stayed held past its wait.
const (
	doorHoldFlag = "--door-hold"
	doorHoldBusy = 75
)

// doorHold is the hold of the release lock of the environment at base as who, waiting at most
// wait (--door-hold), in a session of its own as a read is (doorRead).
func doorHold(who, base string, wait time.Duration) *exec.Cmd {
	c := exec.Command("sudo", sudoArgs(who, doorHoldFlag, base, wait.String())...)
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return c
}

// doorHoldAs holds env's release lock as its project user through the door (--door-hold), its
// wait said and bounded by w, filling in h. The hold's answer is that user's to make (its
// process is the user's to trace), so it is read as one line of known words, capped, and an
// answer it does not know reads as a cut; a hold that does not start or answers nothing it knows
// is unheld, the project then started container by container. The hold ends when its stdin
// closes (release), the start's end included, however it ends.
func doorHoldAs(ctx context.Context, env startEnv, w boundedWait, log *report.Logger, h *envHold) {
	c := doorHold(env.user, env.base, w.bound)
	stdin, err := c.StdinPipe()
	if err != nil {
		h.unheld = err
		return
	}
	stdout, err := c.StdoutPipe()
	if err != nil {
		h.unheld = err
		return
	}
	if err := c.Start(); err != nil {
		h.unheld = fmt.Errorf("the hold as %s did not start: %w", env.user, err)
		return
	}
	ended := make(chan error, 1)
	var mu sync.Mutex
	busy, held, cut := false, false, ""
	go func() {
		sc := bufio.NewScanner(io.LimitReader(stdout, 1024))
		for sc.Scan() {
			word, kind, _ := strings.Cut(sc.Text(), " ")
			mu.Lock()
			switch word {
			case "busy":
				busy = true
			case "held":
				held, cut = true, kind
			}
			mu.Unlock()
		}
		_, _ = io.Copy(io.Discard, stdout)
		ended <- c.Wait()
	}()
	end := func() {
		stdin.Close()
		select {
		case <-ended:
		case <-time.After(shutdownGrace):
			_ = c.Process.Kill()
		}
	}
	var exit error
	w.quiet = 2 * time.Second
	w.bound += 10 * time.Second
	err = w.wait(ctx, log, func() (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if held {
			return true, nil
		}
		select {
		case exit = <-ended:
			ended <- exit
			return false, errHoldEnded
		default:
			return false, nil
		}
	})
	mu.Lock()
	h.waited, h.cut = busy, cut
	mu.Unlock()
	if err == nil {
		h.release = end
		return
	}
	end()
	switch {
	case errors.Is(err, errInterrupted):
		h.err = err
	case exitCode(exit) == doorHoldBusy || (h.waited && errors.As(err, new(waitEnded))):
		h.err = waitEnded(w.what + " still held by " + w.held + " after " + boundWords(w.bound-10*time.Second))
	default:
		h.unheld = errHoldUnheld
	}
}

// errHoldUnheld is a lock the start could not hold, with no cause of its own to say.
var errHoldUnheld = errors.New("not held")

// errHoldEnded is a hold that ended before it said it held its lock.
var errHoldEnded = errors.New("the hold ended")

// runDoorHold implements --door-hold <base> <wait>, run as a project user by the deploy user's
// start after a shutdown (doorHoldAs): it takes the release lock of that user's environment at
// base, waiting at most wait, saying "busy" on stdout once it waits, then "held" and what a cut
// operation left there (cutKind), and holds it until its stdin closes, at most the start's own
// bound; past its wait it exits doorHoldBusy. It reads and writes nothing but the lock, by that
// user's rights.
func runDoorHold(args []string) int {
	if len(args) != 2 {
		return 2
	}
	if _, _, err := doorEnvironment(); err != nil {
		return 1
	}
	wait, err := time.ParseDuration(args[1])
	if err != nil || wait <= 0 {
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), shutdownStartBound)
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()
	said := false
	quiet := report.New(io.Discard, false, 0)
	l, err := pathlock.Take(filepath.Join(args[0], ".lock"), "", syscall.LOCK_EX, func(_ string, try func() (bool, error)) error {
		return boundedWait{what: "the lock", bound: wait}.wait(ctx, quiet, func() (bool, error) {
			ok, err := try()
			if !ok && err == nil && !said {
				said = true
				fmt.Println("busy")
			}
			return ok, err
		})
	})
	if errors.As(err, new(waitEnded)) {
		return doorHoldBusy
	}
	if err != nil {
		return 1
	}
	defer l.Close()
	fmt.Println(strings.TrimSpace("held " + cutKind(args[0])))
	<-ctx.Done()
	return 0
}
