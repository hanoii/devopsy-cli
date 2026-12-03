package main

import (
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// groupGrace is how long a process group stopGroup ends has between its SIGTERM and SIGKILL:
// within the two seconds sudo gives the door between its own SIGTERM and SIGKILL (sudo's
// terminate_command, on a session gone), past which the door dies with the group still there.
const groupGrace = time.Second

// hookGrace is how long a data capability's action, with what it left in its group, has from
// its first SIGTERM to its SIGKILL (runDataHook): one grace, whether the SIGTERM came from a
// cut (its context) or from its return.
const hookGrace = 10 * time.Second

// importGrace is how long a devopsy running an import has from its SIGTERM to its SIGKILL
// (importStream's WaitDelay, endWriters' writersWait): its hook's grace, then its own
// cleanup (bringing down what it brought up, removing its spool).
const importGrace = hookGrace + 5*time.Second

// endEvery is how often an ending looks whether what it signalled is gone.
const endEvery = 50 * time.Millisecond

// ending is how devopsy ends processes, or process groups when group: SIGTERM to each first,
// so their traps run (a vet's EXIT trap removing its temporary files), then SIGKILL to what is
// left once grace passed, for one that ignores it, returning as soon as none is left. alive
// says whether one still runs, by default any process of its group, or the process, that is
// no zombie (groupAlive, processAlive): a pid recorded long ago may be another's now, and a
// caller that knows its own (isSyncImport) says so. killed, when set, says each SIGKILL before
// it is sent.
type ending struct {
	group  bool
	grace  time.Duration
	alive  func(id int) bool
	killed func(id int)
}

// end sends SIGTERM to each of ids, then waits for them (rest).
func (e ending) end(ids []int) { e.rest(e.term(ids)) }

// term sends SIGTERM to each of ids, giving those it reached.
func (e ending) term(ids []int) []int {
	var reached []int
	for _, id := range ids {
		if e.signal(id, syscall.SIGTERM) == nil {
			reached = append(reached, id)
		}
	}
	return reached
}

// rest waits, from now, until none of ids, signalled already (term), is alive or grace passed,
// then sends SIGKILL to what is left.
func (e ending) rest(ids []int) {
	alive := e.alive
	if alive == nil {
		alive = processAlive
		if e.group {
			alive = groupAlive
		}
	}
	left := func() []int {
		var l []int
		for _, id := range ids {
			if alive(id) {
				l = append(l, id)
			}
		}
		return l
	}
	deadline := time.Now().Add(e.grace)
	for l := left(); len(l) > 0; l = left() {
		if !time.Now().Before(deadline) {
			for _, id := range l {
				if e.killed != nil {
					e.killed(id)
				}
				_ = e.signal(id, syscall.SIGKILL)
			}
			return
		}
		time.Sleep(endEvery)
	}
}

// signal sends sig to id, its group when e.group.
func (e ending) signal(id int, sig syscall.Signal) error {
	if e.group {
		return syscall.Kill(-id, sig)
	}
	return syscall.Kill(id, sig)
}

// stopGroup ends the process group pgid as the door ends one (groupGrace).
func stopGroup(pgid int) { ending{group: true, grace: groupGrace}.end([]int{pgid}) }

// groupAlive reports whether a process of the group pgid still runs, a zombie not counted:
// one nothing reaps (a container's init that does not, a leader not waited for yet) has ended,
// and a SIGKILL changes nothing for it. It takes the group for ended only when /proc shows
// its processes and each is a zombie; a group kill reaches and /proc does not show (hidepid,
// another pid namespace's /proc, no /proc on macOS) still runs.
func groupAlive(pgid int) bool {
	if syscall.Kill(-pgid, 0) != nil {
		return false
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true
	}
	group, seen := strconv.Itoa(pgid), false
	for _, d := range entries {
		if _, err := strconv.Atoi(d.Name()); err != nil {
			continue
		}
		st, ok := procStat(d.Name())
		if !ok || st.pgrp != group {
			continue
		}
		if !st.zombie {
			return true
		}
		seen = true
	}
	return !seen
}

// processAlive reports whether the process pid still runs, a zombie not counted (groupAlive),
// one /proc does not show counted as running.
func processAlive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	st, ok := procStat(strconv.Itoa(pid))
	return !ok || !st.zombie
}

// stat is what devopsy reads of a process in /proc/<pid>/stat: its parent, its group, whether
// it is a zombie, and its start (in clock ticks since boot), which tells it from a later
// process given the same pid.
type stat struct {
	ppid   int
	pgrp   string
	zombie bool
	start  string
}

// parseStat reads a /proc/<pid>/stat line, "<pid> (<command>) <state> <ppid> <pgrp> ...": the
// command may hold ") " itself, so the fields start after the last one.
func parseStat(line string) (stat, bool) {
	i := strings.LastIndex(line, ") ")
	if i < 0 {
		return stat{}, false
	}
	f := strings.Fields(line[i+2:])
	if len(f) < 20 {
		return stat{}, false
	}
	ppid, err := strconv.Atoi(f[1])
	if err != nil {
		return stat{}, false
	}
	return stat{ppid: ppid, pgrp: f[2], zombie: f[0] == "Z", start: f[19]}, true
}

// procStat reads /proc/<pid>/stat, ok false when it cannot. A process whose main thread exited
// while others run on shows as a zombie there: it is one only with no other thread left in
// /proc/<pid>/task.
func procStat(pid string) (stat, bool) {
	data, err := os.ReadFile("/proc/" + pid + "/stat")
	if err != nil {
		return stat{}, false
	}
	st, ok := parseStat(string(data))
	if !ok {
		return stat{}, false
	}
	if st.zombie {
		if tasks, err := os.ReadDir("/proc/" + pid + "/task"); err == nil && len(tasks) > 1 {
			st.zombie = false
		}
	}
	return st, true
}
