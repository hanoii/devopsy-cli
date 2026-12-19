package main

import (
	"maps"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// The operations a project user's devopsy has open, as the admin's --activity lists them beside
// the deploy user's (openRecords): read as that user (--door-read records), each record's
// start taken as a claim's (activity.Claimed), since that user writes what the read answers.

// doorRecordsWait bounds the reads of every project user's open operations, shared by them all:
// --activity waits on no project user's files longer.
const doorRecordsWait = 5 * time.Second

// maxUserRecords is how many open operations a project user's read lists at most, and
// maxRecordsRead what the deploy user reads of its answer.
const (
	maxUserRecords = 20
	maxRecordsRead = maxUserRecords * activity.MaxLine
)

// ownOpenRecords are the operations open under tree, this user's project in the release root,
// and in its destroys' records, each as the reader prints it (activity.OpenLine), maxUserRecords
// at most: --door-read records, run as the project user.
func ownOpenRecords(tree string) []string {
	bases, _ := envBases(filepath.Dir(tree), tree)
	if root := destroyRecordsRoot(); root != "" {
		dirs, _ := filepath.Glob(filepath.Join(root, "*"))
		bases = append(bases, dirs...)
	}
	var lines []string
	for _, base := range bases {
		recs := activity.Records(base)
		for _, path := range slices.Sorted(maps.Keys(recs)) {
			if recs[path].New {
				continue
			}
			if start, state, ok := activity.OpenRecord(path); ok {
				lines = append(lines, activity.OpenLine(state, start))
				if len(lines) == maxUserRecords {
					return lines
				}
			}
		}
	}
	return lines
}

// openClaims are the project users whose claimed starts es shows with no end, each to its
// project's id: those whose open operations --activity reads (claimedRecords).
func openClaims(es []activity.Entry) map[string]string {
	started := map[opKey]activity.Line{}
	for _, e := range es {
		if !e.Parsed || !e.Line.Claim || e.Line.As == "" {
			continue
		}
		switch e.Line.Phase {
		case activity.PhaseStart:
			started[keyOf(e.Line)] = e.Line
		case activity.PhaseEnd:
			delete(started, keyOf(e.Line))
		}
	}
	users := map[string]string{}
	for _, l := range started {
		users[l.As] = l.Project
	}
	return users
}

// claimedRecords are the operations open of the project users whose claimed starts es shows with
// no end (openClaims), each read as that user within one bound for all (doorRecordsWait), none
// for a user whose read fails or does not answer in time.
func claimedRecords(es []activity.Entry) []activity.Entry {
	users := openClaims(es)
	if len(users) == 0 {
		return nil
	}
	d, err := remote.ServerDoor()
	settings, serr := remote.ReleaseSettings()
	if err != nil || serr != nil || d == nil {
		return nil
	}
	trees := doorTrees(settings.Root)
	bound := newSharedBound(doorRecordsWait)
	var open []activity.Entry
	for _, tree := range slices.Sorted(maps.Keys(trees)) {
		who := trees[tree]
		id, ok := users[who]
		if !ok {
			continue
		}
		u, err := user.Lookup(who)
		if err != nil {
			continue
		}
		out, err := doorAnswer(doorRead(who, "records", tree), maxRecordsRead, runAlone(bound.within(doorRecordsWait)))
		if err != nil {
			continue
		}
		open = append(open, userRecords(out, who, d.Users[who].Project, id, u.Uid)...)
	}
	return open
}

// userRecords are the open operations a project user's read answered (out), who the user, of
// project (its name) and id, uid its uid: each start taken as a claim's (activity.Claimed, its
// env the project's, its pid the user's process or none, callerPid), its time kept where it is
// one, marked the user's; maxUserRecords at most, what is no open record dropped.
func userRecords(out []byte, who, project, id, uid string) []activity.Entry {
	me := currentLogin().name
	var es []activity.Entry
	for _, raw := range strings.Split(string(out), "\n") {
		e := activity.Parse(raw)
		if e.Open == "" || len(es) == maxUserRecords {
			continue
		}
		l, err := activity.Claimed(e.Line, project)
		if err != nil {
			continue
		}
		if activity.Fits("t", e.Line.T) {
			l.T = e.Line.T
		}
		l.As, l.Project, l.User, l.Pid = who, id, me, callerPid(l.Pid, uid)
		es = append(es, activity.Parse(activity.OpenLine(e.Open, l)))
	}
	return es
}
