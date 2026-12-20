package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// The door's own processes, as the deploy user, serving a project user: a compose it handed over
// (its exec, the same process), a vet, a child it waits for. A project user can stall one (a
// stderr it filled and holds both ends of), and its end, a key's removal or --project-users
// remove, reaches only the user's own processes: the door records each of its runs, by its pid
// and its start, and the user's end ends those still the same process (endDoorRuns).

// recordThisRun records this process as one of the door's runs for the project user who, under
// the deploy user's door directory (remote.DoorRunsDir), which its user's end ends past an exec
// too, the same process. Its error, the run unrecorded (runUnrecorded), is the gate's
// (doorSide.factFirst): the request's starts are refused for now, its stops and reads go on.
func recordThisRun(who string) (func(), error) {
	if !projectUserName(who) || remote.DoorDir() == "" {
		return func() {}, nil
	}
	return recordRunIn(remote.DoorRunsDir(who))
}

// recordRunIn is recordThisRun in dir.
func recordRunIn(dir string) (func(), error) {
	done, err := recordDoorRun(dir, os.Getpid())
	if err != nil {
		return done, runUnrecorded(err)
	}
	return done, nil
}

// recordDoorRun records the process pid as one of the door's runs in dir (remote.DoorRunsDir),
// a file named by its pid holding its boot and its start (doorRun), the records of runs no
// longer there removed first; the returned func removes this one, on the door's clean end. A
// process /proc does not show (no /proc) is not recorded. A write that fails leaves no file: a
// user's end that ran meanwhile removed dir, made again once.
func recordDoorRun(dir string, pid int) (func(), error) {
	st, ok := procStat(strconv.Itoa(pid))
	if !ok {
		return func() {}, nil
	}
	for name, r := range doorRuns(dir) {
		if !r.live(name) {
			_ = os.Remove(filepath.Join(dir, strconv.Itoa(name)))
		}
	}
	file := filepath.Join(dir, strconv.Itoa(pid))
	record := doorRun{boot: bootIDOf(deployUserHost()), start: st.start}.String()
	var err error
	for range 2 {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			return func() {}, err
		}
		if err = os.WriteFile(file, []byte(record), 0o600); err == nil {
			return func() { _ = os.Remove(file) }, nil
		}
		_ = os.Remove(file)
		if !errors.Is(err, fs.ErrNotExist) {
			break
		}
	}
	return func() {}, err
}

// doorRun is a run's record: the boot it ran in and its start (/proc's, procStat), a pid
// recorded in another boot or long ago being another process's now.
type doorRun struct{ boot, start string }

// String is the record's file.
func (r doorRun) String() string { return r.boot + " " + r.start + "\n" }

// live says whether pid is still the process r recorded, no zombie.
func (r doorRun) live(pid int) bool {
	return r.start != "" && r.boot == bootIDOf(deployUserHost()) && sameProcess(pid, r.start)
}

// doorRuns are the records in dir, by pid: an entry named by a pid that is no regular file (a
// link, a directory) a stale record, never live; a regular file with no boot and start none,
// since a record being written is one until its write ends; an entry named otherwise none.
func doorRuns(dir string) map[int]doorRun {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	runs := map[int]doorRun{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid < 1 || strconv.Itoa(pid) != e.Name() {
			continue
		}
		if r, ok := readDoorRun(filepath.Join(dir, e.Name()), e.Type()); ok {
			runs[pid] = r
		}
	}
	return runs
}

// readDoorRun is the record in file, of type mode: the zero doorRun, a stale one, for a file
// that is no regular file, and false for a regular file that holds no boot and start.
func readDoorRun(file string, mode fs.FileMode) (doorRun, bool) {
	if !mode.IsRegular() {
		return doorRun{}, true
	}
	data, err := os.ReadFile(file)
	if f := strings.Fields(string(data)); err == nil && len(f) == 2 {
		return doorRun{boot: f[0], start: f[1]}, true
	}
	return doorRun{}, false
}

// sameProcess says whether pid is still the process that started at start, no zombie: a pid
// recorded long ago may be another's now.
func sameProcess(pid int, start string) bool {
	st, ok := procStat(strconv.Itoa(pid))
	return ok && !st.zombie && st.start == start
}

// endDoorRuns ends the door's runs recorded in dir that are still the same process, with every
// process under them (a compose's plugin, a vet's group), as the door ends a process (ending,
// groupGrace), then removes the records it read, ended or stale, and dir once nothing else is
// in it: the end of the project user they served. A run recorded while it ended the others
// keeps its record, which its user's next end finds.
func endDoorRuns(dir string) error {
	runs := doorRuns(dir)
	var pids []int
	for pid, r := range runs {
		if r.live(pid) {
			pids = append(pids, pid)
		}
	}
	if len(pids) > 0 {
		ending{grace: groupGrace}.end(withDescendants(pids))
	}
	for pid, r := range runs {
		file := filepath.Join(dir, strconv.Itoa(pid))
		// A pid recorded again meanwhile is another run's record.
		if info, err := os.Lstat(file); err == nil {
			if now, ok := readDoorRun(file, info.Mode().Type()); !ok || now != r {
				continue
			}
			_ = os.Remove(file)
		}
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
		return err
	}
	return nil
}

// withDescendants is pids with every process below them in /proc, by their parents.
func withDescendants(pids []int) []int {
	children := map[int][]int{}
	if entries, err := os.ReadDir("/proc"); err == nil {
		for _, d := range entries {
			pid, err := strconv.Atoi(d.Name())
			if err != nil {
				continue
			}
			if st, ok := procStat(d.Name()); ok {
				children[st.ppid] = append(children[st.ppid], pid)
			}
		}
	}
	seen := map[int]bool{}
	var all []int
	for next := pids; len(next) > 0; {
		var more []int
		for _, pid := range next {
			if seen[pid] {
				continue
			}
			seen[pid] = true
			all = append(all, pid)
			more = append(more, children[pid]...)
		}
		next = more
	}
	return all
}
