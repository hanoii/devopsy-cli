package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"

	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// serverHold is what a change of the whole server holds (holdServer): the setup's apply lock,
// with holdHow.Setup, and the environments' release locks.
type serverHold struct {
	setup *os.File
	envs  []*os.File
}

// release lets go of every lock h holds.
func (h *serverHold) release() {
	h.releaseEnvs()
	if h.setup != nil {
		pathlock.Release(h.setup)
		h.setup = nil
	}
}

// releaseEnvs lets go of the environments' locks alone, the setup's kept: the shutdown's stop
// waits for those, and an apply must still never run into it.
func (h *serverHold) releaseEnvs() {
	for _, l := range h.envs {
		pathlock.Release(l)
	}
	h.envs = nil
}

// tryLock opens path with flags and takes its flock exclusively, never waiting: the file held,
// else nil, with busy when another holds it.
func tryLock(path string, flags int) (f *os.File, busy bool, err error) {
	f, err = os.OpenFile(path, flags|syscall.O_CLOEXEC, 0o644)
	if err != nil {
		return nil, false, err
	}
	ok, err := tryFlock(f, syscall.LOCK_EX)
	if err != nil || !ok {
		f.Close()
		return nil, err == nil, err
	}
	return f, false, nil
}

// holdHow is how holdServer takes its locks.
type holdHow struct {
	// Setup takes the apply lock beside the server's record too (setup.LockPath): a caller
	// inside an apply holds it already, and a second flock on a new open of the file would
	// refuse itself.
	Setup bool
	// Look lets nothing be created, a file not there having no holder, and lets go at once: a
	// look changes nothing. It takes each lock exclusively as the act does, since a sync's
	// push and an export hold an environment's shared, and the act refuses them.
	Look bool
}

// holdServer takes, at once and never waiting, the release lock of every deploy-user
// environment in root and, with how.Setup, the apply lock: what a change of the whole server
// (Docker's restart, a reboot) must never cut. Its string says what holds one, "" when it took
// them all, the caller's words following it; a busy or failed hold lets go of what it took, and
// a look lets go of them at once, its caller only asking whether it could. Releases wait for
// their lock (lockWait), so the instant a look holds delays none.
func holdServer(root string, how holdHow) (*serverHold, string, error) {
	hold := &serverHold{}
	// What was taken before a busy or failed lock is let go: the caller gets nothing to hold.
	refuse := func(busy string, err error) (*serverHold, string, error) {
		hold.release()
		return nil, busy, err
	}
	flags := os.O_CREATE | os.O_WRONLY
	if how.Look {
		flags = os.O_RDONLY
	}
	take := func(path string, into **os.File) (bool, error) {
		l, busy, err := tryLock(path, flags)
		if how.Look && errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}
		if err != nil || busy {
			return false, err
		}
		*into = l
		return true, nil
	}
	if how.Setup {
		// For a look, no record's home or no lock there is no apply running: an apply makes them.
		if lock := setup.LockPath(setup.RecordPath(remote.UserConfigFile())); lock != "" {
			// A hold that keeps its locks makes the record's home, as an apply does
			// (applyLock): one made after the hold would let an apply start under it.
			if !how.Look {
				if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
					return refuse("", err)
				}
			}
			ok, err := take(lock, &hold.setup)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return refuse("", err)
			}
			if err == nil && !ok {
				return refuse("a setup of this server runs", nil)
			}
		}
	}
	bases, err := deployEnvBases(root)
	if err != nil {
		return refuse("", err)
	}
	for _, base := range bases {
		var l *os.File
		ok, err := take(filepath.Join(base, ".lock"), &l)
		if l != nil {
			hold.envs = append(hold.envs, l)
		}
		if err != nil {
			return refuse("", err)
		}
		if !ok {
			return refuse("a release or another change runs in "+base, nil)
		}
	}
	if how.Look {
		hold.release()
	}
	return hold, "", nil
}

// projectLines are what a question before a change of the whole server (what, "the reboot")
// says of its projects, the deploy user's (own) and the project users' (users): names the
// operator knows the server by, and, where it has project users, that what cuts their
// releases, since holdServer holds the deploy user's alone.
func projectLines(own, users []string, what string) []string {
	lines := []string{"no project is released there"}
	if len(own) > 0 {
		lines[0] = "its projects: " + fewNames(own)
	}
	if len(users) > 0 {
		lines = append(lines, "project users' projects: "+fewNames(users),
			"project users' releases are not waited for: one under way is cut by "+what)
	}
	return lines
}

// fewNames names names in a sentence, the first ten and how many more: a question never
// scrolls.
func fewNames(names []string) string {
	const shown = 10
	if len(names) > shown {
		names = append(slices.Clone(names[:shown]), strconv.Itoa(len(names)-shown)+" more")
	}
	return report.JoinAnd(names)
}
