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

// hookGrace is how long a data capability's action, or what it left in its group, has between
// its SIGTERM and SIGKILL (runDataHook).
const hookGrace = 10 * time.Second

// endEvery is how often an ending looks whether what it signalled is gone.
const endEvery = 50 * time.Millisecond

// ending is how devopsy ends processes, or process groups when group: SIGTERM to each first,
// so their traps run (a vet's EXIT trap removing its temporary files), then SIGKILL to what is
// left once grace passed, for one that ignores it, returning as soon as none is left. alive
// says whether one still runs, by default any process of its group that is no zombie
// (groupAlive): a pid recorded long ago may be another's now, and a caller that knows its own
// (isSyncImport) says so. killed, when set, says each SIGKILL before it is sent.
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
		alive = groupAlive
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
// and a SIGKILL changes nothing for it. Where there is no /proc (macOS), a zombie counts.
func groupAlive(pgid int) bool {
	if syscall.Kill(-pgid, 0) != nil {
		return false
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true
	}
	group := strconv.Itoa(pgid)
	for _, d := range entries {
		if _, err := strconv.Atoi(d.Name()); err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + d.Name() + "/stat")
		if err != nil {
			continue
		}
		// pid (comm) state ppid pgrp ...: comm may hold ") ", the last one ends it.
		s := string(stat)
		i := strings.LastIndex(s, ") ")
		if i < 0 {
			continue
		}
		if f := strings.Fields(s[i+2:]); len(f) >= 3 && f[0] != "Z" && f[2] == group {
			return true
		}
	}
	return false
}
