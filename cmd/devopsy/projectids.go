package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// A project user's id is its Unix user's, random, in a file of its own in the door's directory
// (door.ProjectIDFileOf), for a vet to tie a record outside the server to the project: a user
// made anew is a new project, whose predecessor's records must prove nothing. The live users'
// list (door.LiveUsersOf) is every project user with an id, as the vets read it.

// liveUsersWait bounds a wait for the live users' lock: a rewrite holds it for a read of a few
// small files.
const liveUsersWait = 10 * time.Second

// doorUsers are the door's directory (remote.DoorDir) and how its users read
// (remote.ServerDoor), for the ids and the live users' list, its waits said on log and bounded
// by wait (liveUsersWait when 0).
type doorUsers struct {
	dir  string
	read func() (*remote.Door, error)
	log  *report.Logger
	wait time.Duration
	// bound is the request's shared bound (doorSide.bound), nil for none.
	bound *sharedBound
}

// serverDoorUsers are the server's own.
func serverDoorUsers() doorUsers {
	return doorUsers{dir: remote.DoorDir(), read: remote.ServerDoor, log: report.Default()}
}

// readProjectID is the id in file, ok false when there is none. A file there holding no id of
// its form (door.ValidProjectID) is an error, never taken for none: an id replaced or dropped
// without a word would void what it proves.
func readProjectID(file string) (id string, ok bool, err error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	// One that does not read is the door's settings not reading (remote.DoorUnread): every
	// request of the server's project users is refused for it (doorServes).
	if err != nil {
		return "", false, &remote.DoorUnread{Err: err}
	}
	id = strings.TrimSuffix(string(data), "\n")
	if !door.ValidProjectID(id) {
		return "", false, &remote.DoorUnread{Err: fmt.Errorf("%s holds no project id (%d lowercase hex digits)", file, door.ProjectIDLen)}
	}
	return id, true, nil
}

// writeProjectID writes a new id into file, whole: a temporary file of its own first, then
// linked to file, so a reader finds the whole id or none, where a plain exclusive create would
// show it an empty file meanwhile. renew renames it over any id there (a user of that name
// before left it); else a link that finds an id there, one another request made meanwhile,
// takes that one.
func writeProjectID(file string, renew bool) (string, error) {
	var b [door.ProjectIDLen / 2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b[:])
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), "."+filepath.Base(file)+".*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(id + "\n")
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if renew {
		return id, os.Rename(tmp.Name(), file)
	}
	if err := os.Link(tmp.Name(), file); errors.Is(err, fs.ErrExist) {
		there, ok, err := readProjectID(file)
		if err == nil && !ok {
			err = errors.New(file + " went as it was made")
		}
		return there, err
	} else if err != nil {
		return "", err
	}
	return id, nil
}

// idOf is project's user's id, made when it has none, or always with renew (for a Unix user
// --project-users add makes now), the live users' list rewritten right after one is made, and
// whether this call made it (add says so of a user it had).
func (u doorUsers) idOf(project string, renew bool) (id string, made bool, err error) {
	file := door.ProjectIDFileOf(u.dir, project)
	if !renew {
		if id, ok, err := readProjectID(file); err != nil || ok {
			return id, false, err
		}
	}
	id, err = writeProjectID(file, renew)
	if err != nil {
		return "", false, err
	}
	return id, true, u.rewrite()
}

// idAtStart is a door request's start for project's user, past its stillAsked: a user under
// door: users: with no entry file and no id gets its id now, its first need. It is the user's
// id, "" while it has none (an entry made before ids, given one by add). The live users' list
// is rewritten after it (rewrite), once the request's writer has the id.
func (u doorUsers) idAtStart(project string) (string, error) {
	file := door.ProjectIDFileOf(u.dir, project)
	id, ok, err := readProjectID(file)
	if err != nil || ok || fileExists(door.EntryFileOf(u.dir, project)) {
		return id, err
	}
	return writeProjectID(file, false)
}

// drop removes project's user's id, and then each of also (its entry), then rewrites the live
// users' list without them, then removes the read locks of no live user's by that list
// (activity.CollectReadLocks: its own, whatever an earlier drop cut past its id left), then
// the project's generations whole, which no bump makes again for a project no longer live: a
// destroy's last step, whose start locks' free has waited out its starts.
func (u doorUsers) drop(project string, also ...string) error {
	// The user's counts, written once its id is gone, as its own and as a user gone, its owner
	// read before (the list without it no longer names it): its turns' directory and its sign go
	// in that flush once it owes nothing (a door in a turn keeps them, for a later flush).
	if id, ok, err := readProjectID(door.ProjectIDFileOf(u.dir, project)); err == nil && ok {
		if d, err := remote.ServerDoor(); err == nil {
			if owners, err := doorOwners(d, u.dir); err == nil {
				if o, ok := owners[id]; ok {
					o.Gone = true
					owners[id] = o
				}
				defer flushDoorTurnsOf(u.dir, owners, time.Time{}, id)
			}
		}
	}
	for _, f := range append([]string{door.ProjectIDFileOf(u.dir, project)}, also...) {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := u.rewrite(); err != nil {
		return err
	}
	if d, err := remote.ServerDoor(); err == nil {
		if owners, err := doorOwners(d, u.dir); err == nil {
			activity.CollectReadLocks(filepath.Join(u.dir, "activity"), ownersOf(owners), "")
		}
	}
	return os.RemoveAll(door.GenerationsOf(u.dir, project))
}

// rewrite writes the live users' list anew under its lock, its wait said and bounded: a
// "<user> <project> <id>" line for each project user there is (an entry, a plain --project-users
// remove's included, or a door: users: line) with an id, from the users and ids read under the
// lock, replaced by rename, never written in place: a vet reading part of it would miss the
// users past that part. A list that already holds those lines is left as it is: every request's
// start rewrites it, and a write on a full disk would refuse every request, a stop included. It
// makes no id, and an id that does not read fails it, never drops its user.
func (u doorUsers) rewrite() error {
	file := door.LiveUsersOf(u.dir)
	if err := u.writeUnderLock(file); err != nil {
		return fmt.Errorf("the live project users' list, %s: %w", file, err)
	}
	return nil
}

func (u doorUsers) writeUnderLock(file string) error {
	if err := os.MkdirAll(u.dir, 0o700); err != nil {
		return err
	}
	// Every tenant's every request takes it: its wait's words held while it is held.
	lock, err := takeHeldLock(context.Background(), file+".lock", syscall.LOCK_EX, boundedWait{what: "another rewrite of the live project users' list", lock: activity.LockProjectUsers, bound: u.bound.within(cmp.Or(u.wait, liveUsersWait))}, u.log)
	if err != nil {
		return err
	}
	defer lock.Close()
	d, err := u.read()
	if err != nil {
		return err
	}
	var lines strings.Builder
	if d != nil {
		for _, who := range slices.Sorted(maps.Keys(d.Users)) {
			project := d.Users[who].Project
			id, ok, err := readProjectID(door.ProjectIDFileOf(u.dir, project))
			if err != nil {
				return err
			}
			if ok {
				fmt.Fprintf(&lines, "%s %s %s\n", who, project, id)
			}
		}
	}
	if b, err := os.ReadFile(file); err == nil && string(b) == lines.String() {
		return nil
	}
	// The lock held, the temporary file is no other's.
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, []byte(lines.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}
