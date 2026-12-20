package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The door's own processes, as the deploy user, serving a project user: a compose it handed over
// (its exec, the same process), a vet, a child it waits for. A project user can stall one (a
// stderr it filled and holds both ends of), and its end, a key's removal or --project-users
// remove, reaches only the user's own processes: the door records each of its runs, by its pid
// and its start, and the user's end ends those still the same process (endDoorRuns).

// recordDoorRun records the process pid as one of the door's runs in dir (remote.DoorRunsDir),
// a file named by its pid holding its start (/proc's, procStat), the records of runs no longer
// there removed first; the returned func removes this one, on the door's clean end. A process
// /proc does not show (no /proc) is not recorded.
func recordDoorRun(dir string, pid int) (func(), error) {
	st, ok := procStat(strconv.Itoa(pid))
	if !ok {
		return func() {}, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return func() {}, err
	}
	for pid, start := range doorRuns(dir) {
		if !sameProcess(pid, start) {
			_ = os.Remove(filepath.Join(dir, strconv.Itoa(pid)))
		}
	}
	file := filepath.Join(dir, strconv.Itoa(pid))
	if err := os.WriteFile(file, []byte(st.start+"\n"), 0o600); err != nil {
		return func() {}, err
	}
	return func() { _ = os.Remove(file) }, nil
}

// doorRuns are the runs recorded in dir, by pid, each its start; a file of another form (no
// pid, not a regular file, no start) is none.
func doorRuns(dir string) map[int]string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	runs := map[int]string{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid < 1 || !e.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if start := strings.TrimSpace(string(data)); err == nil && start != "" {
			runs[pid] = start
		}
	}
	return runs
}

// sameProcess says whether pid is still the process that started at start, no zombie: a pid
// recorded long ago may be another's now.
func sameProcess(pid int, start string) bool {
	st, ok := procStat(strconv.Itoa(pid))
	return ok && !st.zombie && st.start == start
}

// endDoorRuns ends the door's runs recorded in dir that are still the same process, with every
// process under them (a compose's plugin, a vet's group), as the door ends a process (ending,
// groupGrace), then removes dir: the end of the project user they served.
func endDoorRuns(dir string) error {
	var pids []int
	for pid, start := range doorRuns(dir) {
		if sameProcess(pid, start) {
			pids = append(pids, pid)
		}
	}
	if len(pids) > 0 {
		ending{grace: groupGrace}.end(withDescendants(pids))
	}
	if err := os.RemoveAll(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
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
