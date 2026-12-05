package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// The environments a server holds, the deploy user's and the project users', read from its
// release root and its claims.

// environments is every environment under the release root,
// <project>/[<instance>/]<environment> (a directory with releases/),
// with its state lines (remote.EnvStatus). Not one a --destroy cut off
// while removing it left (<base>.rm.<pid>, removeBase). A project user's
// tree there (trees, by its path) is read as that user (readTree): the
// deploy user never reads a project's tree, where a link would show it
// its own files. Nor any project directory there it does not own (owned):
// a project user's whose entry is gone (--project-users remove keeps its
// Unix user and tree), or one the door's list names by another spelling.
// A directory it cannot read is an error, with every environment it read.
func environments(root string, trees map[string]string, readTree func(user, tree string) []remote.Environment, owned func(path string) bool) ([]remote.Environment, error) {
	ps, err := ownProjects(root, trees, owned)
	errs := []error{err}
	var envs []remote.Environment
	for _, p := range ps {
		got, err := projectEnvironments(root, p)
		envs = append(envs, got...)
		errs = append(errs, err)
	}
	// A project user's tree, in the release root or elsewhere (by default its own home).
	for _, tree := range slices.Sorted(maps.Keys(trees)) {
		got := readTree(trees[tree], tree)
		for i := range got {
			got[i].User = trees[tree]
		}
		envs = append(envs, got...)
	}
	return envs, errors.Join(errs...)
}

// ownProjects are the project directories in root the deploy user walks: none of a project
// user's tree (trees, by its path) and none it does not own (owned), whose files another user
// may change.
func ownProjects(root string, trees map[string]string, owned func(path string) bool) ([]string, error) {
	dirs, err := envDirs(root, root)
	var out []string
	for _, p := range dirs {
		if _, ok := trees[p]; !ok && owned(p) {
			out = append(out, p)
		}
	}
	return out, err
}

// projectNames are the names of the server's projects, the deploy user's under the release
// root root (ownProjects) and the project users' (doorProjects), each sorted as people count:
// what the operator knows a server by. A directory that does not read is left out.
func projectNames(root string) (own, users []string) {
	ps, _ := ownProjects(root, doorTrees(root), ownedByMe)
	for _, p := range ps {
		own = append(own, filepath.Base(p))
	}
	if d, err := remote.ServerDoor(); err == nil {
		users = doorProjects(d)
	}
	slices.SortFunc(own, byName)
	slices.SortFunc(users, byName)
	return own, users
}

// deployEnvBases are the deploy user's environments' directories in root (ownProjects), with
// an error for a directory it could not read.
func deployEnvBases(root string) ([]string, error) {
	ps, err := ownProjects(root, doorTrees(root), ownedByMe)
	errs := []error{err}
	var out []string
	for _, p := range ps {
		bases, err := envBases(root, p)
		out = append(out, bases...)
		errs = append(errs, err)
	}
	return out, errors.Join(errs...)
}

// ownedByMe says whether path, links resolved, is this user's own.
func ownedByMe(path string) bool {
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

// envDirs are dir's directories, under the release root root, a link to
// one included: a project or an environment moved to another disk and
// linked back is one, as the scripts reach it. A link resolving to
// nothing is an error when a uid claim names an environment under it
// (danglingClaimed): an environment's disk not mounted, what is there
// would read as gone. Any other is a stray link, skipped: the root's top
// level is by default the deploy user's home. A dir not there, or no
// directory, holds none (a release root before its first release, a
// project removed since its root was read); one it cannot read, or an
// entry it cannot stat, is an error, with what it read.
func envDirs(root, dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	var out []string
	errs := []error{err}
	for _, e := range entries {
		if !projectDir(e.Name()) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		fi, err := os.Stat(path)
		switch {
		case err == nil && fi.IsDir():
			out = append(out, path)
		case errors.Is(err, os.ErrNotExist):
			if li, lerr := os.Lstat(path); lerr == nil && li.Mode()&os.ModeSymlink != 0 {
				errs = append(errs, danglingClaimed(root, path))
			}
		case err != nil:
			errs = append(errs, err)
		}
	}
	return out, errors.Join(errs...)
}

// danglingClaimed is the error of path, a link to no directory under the release root root,
// when a uid claim there names an environment under it (its project, and instance if any,
// path's names), an environment's disk not mounted, else nil. Claims that do not read leave
// it unknown, an error too.
func danglingClaimed(root, path string) error {
	unread := errors.New(path + " links to no directory, a disk not mounted perhaps")
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return unread
	}
	claims, err := uids.StoreAt(root).List()
	if err != nil {
		return fmt.Errorf("%w, and the uid claims do not read: %w", unread, err)
	}
	rel = filepath.ToSlash(rel)
	for _, c := range claims {
		if c.Bad != "" {
			continue
		}
		at := c.Owner.Project
		if c.Owner.Instance != "" {
			at += "/" + c.Owner.Instance
		}
		if c.Owner.Env != "" {
			at += "/" + c.Owner.Env
		}
		if at == rel || strings.HasPrefix(at, rel+"/") {
			return unread
		}
	}
	return nil
}

// projectEnvironments are the environments of the project at p under root, with an error for
// a directory of it it could not read.
func projectEnvironments(root, p string) ([]remote.Environment, error) {
	bases, err := envBases(root, p)
	var envs []remote.Environment
	for _, dir := range bases {
		rel, _ := filepath.Rel(root, dir)
		cmd := exec.Command("sh", "-c", remote.EnvStatus)
		cmd.Env = append(os.Environ(), "base="+dir)
		out, _ := cmd.Output()
		envs = append(envs, remote.Environment{Path: filepath.ToSlash(rel), Status: string(out)})
	}
	return envs, err
}

// envBases are the directories of the project at p's environments, [<instance>/]<environment>
// (a directory with releases/), under the release root root, with an error for a directory it
// could not read.
func envBases(root, p string) ([]string, error) {
	return envsUnder(root, p, func(dir string) bool {
		fi, err := os.Stat(filepath.Join(dir, "releases"))
		return err == nil && fi.IsDir()
	})
}

// envsUnder are the directories under the project at p in root, [<instance>/]<environment> as
// devopsy lays them out, that isEnv takes for an environment's (a release root's, a snapshot
// root's), an instance's looked into only when it is not one itself, with an error for a
// directory it could not read.
func envsUnder(root, p string, isEnv func(dir string) bool) ([]string, error) {
	var out []string
	dirs, err := envDirs(root, p)
	errs := []error{err}
	for _, e := range dirs {
		if isEnv(e) {
			out = append(out, e)
			continue
		}
		inner, err := envDirs(root, e)
		errs = append(errs, err)
		for _, i := range inner {
			if isEnv(i) {
				out = append(out, i)
			}
		}
	}
	return out, errors.Join(errs...)
}

// doorTrees are the project users' trees under root, each to its user.
func doorTrees(root string) map[string]string {
	d, err := remote.ServerDoor()
	if err != nil || d == nil {
		return nil
	}
	trees := map[string]string{}
	for who, u := range d.Users {
		tree := u.Tree
		if tree == "" {
			pu, err := user.Lookup(who)
			if err != nil {
				continue
			}
			tree = filepath.Join(pu.HomeDir, u.Project)
		}
		trees[filepath.Clean(tree)] = who
	}
	return trees
}

// doorTreeWait is how long --server-info waits for a project user's read of its tree, and a
// destroy's listing for each of its reads as the user.
const doorTreeWait = 30 * time.Second

// treeEnvironments are a project user's environments as that user reads them (--door-read
// environments), none when it cannot, or does not answer within (doorAnswer): only those
// whose path is the tree's project and names devopsy gives (envPathIn), since that user
// writes what the read answers, and an admin's --server-info offers commands with them.
func treeEnvironments(who, tree string, within time.Duration) []remote.Environment {
	out, err := doorAnswer(doorRead(who, "environments", tree), maxEnvironments, runAlone(within))
	if err != nil {
		return nil
	}
	var envs []remote.Environment
	if json.Unmarshal(out, &envs) != nil {
		return nil
	}
	return slices.DeleteFunc(envs, func(e remote.Environment) bool { return !envPathIn(filepath.Base(tree), e.Path) })
}

// envPathIn says whether path is an environment's of project: <project>/[<instance>/]<env>,
// each name one devopsy gives.
func envPathIn(project, path string) bool {
	parts := strings.Split(path, "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] != project {
		return false
	}
	if len(parts) == 3 && !remote.ValidName(parts[1]) {
		return false
	}
	return remote.ValidEnvName(parts[len(parts)-1])
}
