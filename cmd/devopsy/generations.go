package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// A generation is the starts of a door project begun before a point, which a vet may need to
// see ended before it lets another project's start through (docs/project-users.md): per project
// a counter and a lock file per number (door.GenerationsOf), every start holding the current
// number's file shared from before its vets until compose ends, a vet's bump raising the
// counter, so the starts after it take the next. devopsy knows nothing of why a vet asks.

// generationsWait bounds a wait for a project's generation mutex: its holders read and write a
// small file under it, or probe a lock file.
const generationsWait = 10 * time.Second

// generations are the door's generations in doorDir (remote.DoorDir), none when it is "", its
// waits said on log (report's default when nil) and bounded by wait (generationsWait when 0),
// read the door's project users, for --gc's (remote.ServerDoor).
type generations struct {
	doorDir string
	log     *report.Logger
	wait    time.Duration
	// bound is the request's shared bound (doorSide.bound), nil for none.
	bound *sharedBound
	read  func() (*remote.Door, error)
}

// dir is where the projects' generations are, for the vets (DEVOPSY_DOOR_GENERATIONS).
func (g generations) dir() string { return door.GenerationsDirOf(g.doorDir) }

// mutex takes project's mutex, exclusive, its wait said and bounded, its words held while it is
// held (takeHeldLock: a vet's bump takes another project's), its directory made: a vet takes it
// too for a probe, never making it.
func (g generations) mutex(project string) (*heldLock, error) {
	if err := os.MkdirAll(door.GenerationsOf(g.doorDir, project), 0o700); err != nil {
		return nil, err
	}
	w := boundedWait{what: "the record of " + project + "'s starts", held: "another request", bound: g.bound.within(cmp.Or(g.wait, generationsWait))}
	return takeHeldLock(context.Background(), door.GenerationMutexOf(g.doorDir, project), syscall.LOCK_EX, w, cmp.Or(g.log, report.Default()))
}

// take holds project's current generation for a start: under the project's mutex, its counter
// read and that number's lock file taken shared, at once, the mutex let go after. No take
// waits: only a sweep takes a lock file exclusive, under the mutex, and only one below the
// counter. The lock is close-on-exec, so no vet inherits it, until its KeepAcrossExec. None
// without a door directory.
func (g generations) take(project string) (*pathlock.Lock, error) {
	if g.doorDir == "" {
		return nil, nil
	}
	m, err := g.mutex(project)
	if err != nil {
		return nil, err
	}
	defer m.Close()
	n, err := readCounter(door.GenerationCounterOf(g.doorDir, project))
	if err != nil {
		return nil, err
	}
	return pathlock.Take(door.GenerationLockOf(g.doorDir, project, n), "", syscall.LOCK_SH, func(_ string, try func() (bool, error)) error {
		if ok, err := try(); err != nil || ok {
			return err
		}
		return fmt.Errorf("%s is held exclusive", door.GenerationLockOf(g.doorDir, project, n))
	})
}

// bump honours a vet's bump lines: each live project's counter made greater than the line's
// number, under that project's mutex, a line for a project no live user's (door.LiveUsersOf,
// read now) skipped, its directory never made.
func (g generations) bump(bumps []vetBump) error {
	if len(bumps) == 0 || g.doorDir == "" {
		return nil
	}
	live, err := liveProjects(door.LiveUsersOf(g.doorDir))
	if err != nil {
		return fmt.Errorf("the live project users' list: %w", err)
	}
	for _, b := range bumps {
		if !live[b.project] {
			continue
		}
		if err := g.raise(b.project, b.n); err != nil {
			return err
		}
	}
	return nil
}

// raise makes project's counter greater than n, under its mutex: n+1 when it is not already.
func (g generations) raise(project string, n uint64) error {
	m, err := g.mutex(project)
	if err != nil {
		return err
	}
	defer m.Close()
	file := door.GenerationCounterOf(g.doorDir, project)
	now, err := readCounter(file)
	if err != nil || now > n {
		return err
	}
	return writeCounter(file, n+1)
}

// sweep removes project's lock files numbered below its counter that a try exclusive finds
// free, under the project's mutex, which a vet's probe takes too: no start takes one below the
// counter. It is --gc's, never on a start's path, and says how many it removed.
func (g generations) sweep(project string) (int, error) {
	m, err := g.mutex(project)
	if err != nil {
		return 0, err
	}
	defer m.Close()
	below, err := g.below(project)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, k := range below {
		path := door.GenerationLockOf(g.doorDir, project, k)
		l, err := pathlock.Open(path)
		if err != nil {
			continue
		}
		if free, err := l.Try(syscall.LOCK_EX); free && err == nil && os.Remove(path) == nil {
			removed++
		}
		l.Close()
	}
	return removed, nil
}

// drained are the lock files below each project's counter, as --gc lists them, by project: read
// only, never tried, the removal deciding by its own tries (sweep).
func (g generations) drained() (map[string]int, error) {
	entries, err := os.ReadDir(g.dir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, e := range entries {
		if !e.IsDir() || !remote.ValidName(e.Name()) {
			continue
		}
		below, err := g.below(e.Name())
		if err != nil {
			return nil, err
		}
		if len(below) > 0 {
			out[e.Name()] = len(below)
		}
	}
	return out, nil
}

// below are the numbers of project's lock files below its counter, as its directory lists them
// now: what drained counts and sweep tries.
func (g generations) below(project string) ([]uint64, error) {
	counter, err := readCounter(door.GenerationCounterOf(g.doorDir, project))
	if err != nil {
		return nil, err
	}
	files, err := os.ReadDir(door.GenerationsOf(g.doorDir, project))
	if err != nil {
		return nil, err
	}
	var out []uint64
	for _, f := range files {
		if k, ok := parseDecimal(f.Name()); ok && k < counter {
			out = append(out, k)
		}
	}
	return out, nil
}

// gone are the projects with generations here and no project user (an entry or a door: users:
// line, existing), as --gc lists them: a bump that read the project live just before a
// destroy's last step makes its directory again after that step removed it.
func (g generations) gone() ([]string, error) {
	entries, err := os.ReadDir(g.dir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	there, err := g.existing()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && remote.ValidName(e.Name()) && !there[e.Name()] {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// forget removes project's generations whole, under its mutex, when no project user is of it
// then (existing, gone decided again): --gc's. It says whether it removed them.
func (g generations) forget(project string) (bool, error) {
	m, err := g.mutex(project)
	if err != nil {
		return false, err
	}
	defer m.Close()
	there, err := g.existing()
	if err != nil {
		return false, err
	}
	if there[project] {
		return false, nil
	}
	return true, os.RemoveAll(door.GenerationsOf(g.doorDir, project))
}

// existing are the projects of the project users there are, an entry or a door: users: line
// each (read), with an id or not: the live users' list leaves out a user with none, whose
// starts take generations all the same.
func (g generations) existing() (map[string]bool, error) {
	d, err := g.read()
	if err != nil {
		return nil, fmt.Errorf("the project users: %w", err)
	}
	there := map[string]bool{}
	if d != nil {
		for _, u := range d.Users {
			there[u.Project] = true
		}
	}
	return there, nil
}

// readCounter is the number in a counter file, 0 when there is none; one of no decimal form
// (parseDecimal) is an error, never read as 0: a counter gone back would hand a start a number
// a vet waits to see free.
func readCounter(file string) (uint64, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n, ok := parseDecimal(strings.TrimSuffix(string(data), "\n"))
	if !ok {
		return 0, fmt.Errorf("%s holds no counter", file)
	}
	return n, nil
}

// writeCounter replaces file with n whole, under its project's mutex: a temporary file, then
// rename, so a vet reads the old number or the new one.
func writeCounter(file string, n uint64) error {
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatUint(n, 10)+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// liveProjects are the projects of the live users' list in file (door.LiveUsersOf).
func liveProjects(file string) (map[string]bool, error) { return liveField(file, 1) }

// liveIDs are the ids of the live users' list in file.
func liveIDs(file string) (map[string]bool, error) { return liveField(file, 2) }

// liveField is field i of each line of the live users' list in file: a "<user> <project> <id>"
// line each.
func liveField(file string, i int) (map[string]bool, error) {
	lines, err := liveLines(file)
	if err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, l := range lines {
		live[l[i]] = true
	}
	return live, nil
}

// liveLines are the live users' list's lines in file, each its three fields: user, project, id.
func liveLines(file string) ([][3]string, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var lines [][3]string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if fields := strings.Fields(sc.Text()); len(fields) == 3 {
			lines = append(lines, [3]string(fields))
		}
	}
	return lines, sc.Err()
}
