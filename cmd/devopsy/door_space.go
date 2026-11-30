package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"golang.org/x/sys/unix"
)

// The project users' space: their trees, their entries of mnt and their clones, made and
// closed by the door.

// closedDir makes a directory only the deploy user and this project user can reach, in a
// directory of the space every project user goes through (doorThrough).
func (s *doorSide) closedDir(path, perms string) error {
	if err := doorDir(filepath.Dir(path), doorThrough); err != nil {
		return err
	}
	if err := doorDir(path, 0o700); err != nil {
		return err
	}
	return s.acl(path, perms, "-", false)
}

// doorThrough is the mode of a directory of the space every project user goes through to its
// own (mnt, clones, work): a way through, no listing, as others' names are theirs.
const doorThrough = 0o701

// doorDir makes dir, a directory of the door's space, with mode exactly, whatever the door's
// umask (077) would take of it, and each parent missing the same way as a way through
// (doorThrough); one there already is brought to mode at each call (an older door's, made with
// its group's bits), unless it has an ACL, which its maker (closedDir, acl) sets whole at each
// call, since a chmod there sets the mask and cuts the project user's own access. The door
// runs under a group of its own
// (remote.DoorRunGroup), which owns everything it makes and is given nothing: the group is
// anyone's that a sudo lets hold it, and a mode's group bits would open a project's files to
// them.
func doorDir(dir string, mode fs.FileMode) error {
	if parent := filepath.Dir(dir); parent != dir {
		if _, err := os.Stat(parent); errors.Is(err, fs.ErrNotExist) {
			if err := doorDir(parent, doorThrough); err != nil {
				return err
			}
		}
	}
	if err := os.Mkdir(dir, mode); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		if fi, err := os.Lstat(dir); err != nil || fi.Mode().Perm() == mode || hasACL(dir) {
			return err
		}
	}
	return os.Chmod(dir, mode)
}

// hasACL says whether path has an access ACL of its own beyond its mode.
func hasACL(path string) bool {
	n, err := unix.Lgetxattr(path, "system.posix_acl_access", nil)
	return err == nil && n > 0
}

// closeCopy takes the door's group's bits and others' write from everything in dir, a sealed
// copy an older door extracted under another umask, links aside: the copy's files are the
// deploy user's, with no ACL. Each is changed through a descriptor opened with no link followed
// (fchmod), never by its path again after a look: a part swapped for a link between the two
// would have the chmod land elsewhere.
func closeCopy(dir string) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		fd, err := unix.Open(p, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil
		}
		defer unix.Close(fd)
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil {
			return nil
		}
		if mode := uint32(st.Mode); mode&unix.S_IFMT == unix.S_IFREG || mode&unix.S_IFMT == unix.S_IFDIR {
			if mode&0o072 != 0 {
				_ = unix.Fchmod(fd, mode&0o7777&^0o072)
			}
		}
		return nil
	})
}

// acl gives this project user perms on path, the door's group nothing (doorDir) and others
// others ("-" for none), and so to what is made under it if inherit, setting the whole ACL but
// for other users' entries (none here).
func (s *doorSide) acl(path, perms, others string, inherit bool) error {
	return s.aclAs(path, path, perms, others, inherit)
}

// aclAs is acl, its failure naming path as shown (an entry by its name in mnt, never the
// temporary name it is made under).
func (s *doorSide) aclAs(path, shown, perms, others string, inherit bool) error {
	spec := "u:" + s.policy.User + ":" + perms + ",g::-,o::" + others
	args := []string{"-m", spec, path}
	if inherit {
		args = []string{"-m", spec, "-d", "-m", spec, path}
	}
	if out, err := exec.Command("setfacl", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("could not give %s %s on %s (setfacl: %v): %s", s.policy.User, perms, shown, err, strings.ReplaceAll(strings.TrimSpace(string(out)), path, shown))
	}
	return nil
}

// mnt makes an environment's mnt in the deploy user's space and says where. The
// compose name comes from where the environment is in this user's tree, never from
// the caller: <tree>/<environment> or <tree>/<instance>/<environment>. Closed to
// other users: an entry's files keep whatever modes their containers give them.
func (s *doorSide) mnt(base string) int {
	real, err := s.Real(base)
	if err != nil {
		return s.refused(err)
	}
	name, err := s.policy.NameOf(real)
	if err != nil {
		return s.refused(err)
	}
	dir := s.policy.Mnt(name)
	if err := s.closedDir(dir, "rX"); err != nil {
		return s.refused(err)
	}
	fmt.Println(dir)
	return 0
}

// entry makes one entry of a mnt of this project's.
func (s *doorSide) entry(mnt, e string, file bool) int {
	real, err := s.Real(mnt)
	if err != nil {
		return s.refused(err)
	}
	if !s.policy.OwnName(filepath.Base(real)) || real != s.policy.Mnt(filepath.Base(real)) || !door.Word.MatchString(e) {
		return s.refused(fmt.Errorf("refused: not an entry of this project's: %s/%s", mnt, e))
	}
	if err := s.makeEntry(filepath.Join(real, e), file); err != nil {
		return s.refused(err)
	}
	return 0
}

// clone makes a clone's directory in the door's space: the project user reads it,
// and cannot change any part of a path to it. For a path in its tree the answer is
// where to link it; a path already inside is made, and the answer is empty.
func (s *doorSide) clone(path string) int {
	real, err := s.Real(path)
	if err != nil {
		return s.refused(err)
	}
	root := s.policy.Clones()
	if err := s.closedDir(root, "rX"); err != nil {
		return s.refused(err)
	}
	if err := s.acl(root, "rX", "-", true); err != nil {
		return s.refused(err)
	}
	if rest, ok := strings.CutPrefix(real, root+"/"); ok {
		if !door.CloneDir(rest) {
			return s.refused(errors.New("refused: not a clone's name: " + path))
		}
		if err := s.cloneDir(real); err != nil {
			return s.refused(err)
		}
		return 0
	}
	if !s.policy.InTree(real) {
		return s.refused(errors.New("refused: not this project's: " + path))
	}
	sum := sha256.Sum256([]byte(real))
	dir := filepath.Join(root, hex.EncodeToString(sum[:])[:24])
	if err := s.cloneDir(dir); err != nil {
		return s.refused(err)
	}
	fmt.Println(dir)
	return 0
}

// cloneDir makes dir, a clone's directory or a take's in it, for this project user to read,
// its ACL set as the door's always is (acl), never left to the default ACL above it, which a
// mode's group bits would make the mask of.
func (s *doorSide) cloneDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return s.acl(dir, "rX", "-", false)
}

// mark says a clone of this project's is complete.
func (s *doorSide) mark(dir, id string) int {
	real, err := s.Real(dir)
	if err != nil {
		return s.refused(err)
	}
	if rest, ok := strings.CutPrefix(real, s.policy.Clones()+"/"); !ok || !door.CloneDir(rest) || !door.Word.MatchString(id) {
		return s.refused(errors.New("refused: not a clone of this project's: " + dir))
	}
	// Under a directory a root container filled, whose owner may be anyone's: a file of
	// the deploy user's, for a project user to read.
	marker := filepath.Join(real, remote.SnapshotComplete)
	if err := os.Remove(marker); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return s.refused(err)
	}
	f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return s.refused(err)
	}
	defer f.Close()
	if _, err := f.WriteString(id + "\n"); err != nil {
		return s.refused(err)
	}
	if err := s.acl(marker, "r", "-", false); err != nil {
		return s.refused(err)
	}
	return 0
}

// makeEntry makes an entry the project user writes inside, and cannot replace, made whole
// before it appears at its name: under a name no entry takes (entryTemp) in the same mnt, given
// the user's ACL there, then moved into place, a directory by a rename that replaces nothing
// (renameNoReplace) and a file by a link, so a door ended at any point leaves no entry without
// its ACL, only a name of its own the next make removes (sweepEntryTemps). One already there
// is left as it is: its owner may have set its mode since (a database's chmod of its data
// directory), which the door's setfacl would then fail on.
func (s *doorSide) makeEntry(path string, file bool) error {
	dir, shown := filepath.Dir(path), "mnt/"+filepath.Base(path)
	sweepEntryTemps(dir)
	if file {
		// `entries` made it a directory, as Docker would, not knowing: an empty one goes.
		if fi, err := os.Lstat(path); err == nil && fi.IsDir() {
			if err := os.Remove(path); err != nil {
				return fmt.Errorf("%s is a directory, and not empty", shown)
			}
		}
	}
	if _, err := os.Lstat(path); err == nil {
		return nil
	}
	tmp, perms, place := "", "rwX", renameNoReplace
	if file {
		f, err := os.CreateTemp(dir, entryTemp())
		if err != nil {
			return fmt.Errorf("%s: %w", shown, bareErr(err))
		}
		tmp, perms, place = f.Name(), "rw", os.Link
		f.Close()
	} else {
		d, err := os.MkdirTemp(dir, entryTemp())
		if err != nil {
			return fmt.Errorf("%s: %w", shown, bareErr(err))
		}
		tmp = d
	}
	// A file is linked into place, its temporary name always going; a directory is renamed,
	// its temporary name going on any failure.
	placed := false
	defer func() {
		if file || !placed {
			os.Remove(tmp)
		}
	}()
	// Its group nothing (doorDir); others what a container reads in it (its uid owns none of
	// an entry it only reads), through the ACL.
	mode, others := os.FileMode(0o700), "rX"
	if file {
		mode, others = 0o600, "r"
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return fmt.Errorf("%s: %w", shown, bareErr(err))
	}
	if err := s.aclAs(tmp, shown, perms, others, !file); err != nil {
		return err
	}
	if err := place(tmp, path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return fmt.Errorf("%s: %w", shown, bareErr(err))
	}
	placed = true
	return nil
}

// bareErr is err without the path an os.PathError or os.LinkError names: an entry's error names
// the entry, never the temporary name it is made under.
func bareErr(err error) error {
	var pe *os.PathError
	var le *os.LinkError
	switch {
	case errors.As(err, &pe):
		return pe.Err
	case errors.As(err, &le):
		return le.Err
	}
	return err
}

// entryTempPrefix starts the name an entry is made under before it appears at its own
// (makeEntry): no door.Word, so no entry, bind or request ever names it.
const entryTempPrefix = "..entry-"

// entryTemp is os.CreateTemp's and os.MkdirTemp's pattern for this door's entry being made,
// its pid in it, so the next make tells one whose door is gone (sweepEntryTemps).
func entryTemp() string { return entryTempPrefix + strconv.Itoa(os.Getpid()) + "-*" }

// sweepEntryTemps removes from dir, a mnt, each name an entry was being made under by a door
// no longer running, what a door ended mid-make left and never an entry, as far as it can: one
// a project user put a directory of its own in stays.
func sweepEntryTemps(dir string) {
	names, _ := os.ReadDir(dir)
	for _, n := range names {
		rest, ok := strings.CutPrefix(n.Name(), entryTempPrefix)
		if !ok {
			continue
		}
		pid, _, _ := strings.Cut(rest, "-")
		if p, err := strconv.Atoi(pid); err == nil && p > 0 && processAlive(p) {
			continue
		}
		os.RemoveAll(filepath.Join(dir, n.Name()))
	}
}

// entries makes what a file not yet checked binds of its compose name's mnt, ahead of
// `up`: a step writes in an entry first. A path goes by where the project user says it
// ends, which only ever makes a directory inside that project's own mnt.
func (s *doorSide) entries(file map[string]any) int {
	name, _ := file["name"].(string)
	if !s.policy.OwnName(name) {
		return 0
	}
	if err := s.bindEntries(file, name, s.Real); err != nil {
		return s.refused(err)
	}
	return 0
}

// bindEntries makes what a file binds of this compose name's mnt and is not there yet:
// a directory, as Docker would make one, but this user's to write in.
func (s *doorSide) bindEntries(file map[string]any, name string, real func(string) (string, error)) error {
	mnt := s.policy.Mnt(name)
	if _, err := os.Lstat(mnt); err == nil {
		if err := s.closeMnt(mnt); err != nil {
			return err
		}
	}
	services, _ := file["services"].(map[string]any)
	for _, sv := range services {
		svc, _ := sv.(map[string]any)
		volumes, _ := svc["volumes"].([]any)
		for _, v := range volumes {
			m, _ := v.(map[string]any)
			src, _ := m["source"].(string)
			if t, _ := m["type"].(string); t != "bind" || src == "" {
				continue
			}
			end, err := real(src)
			// Only an entry's name a start binds (door.Word): none under the names entries are
			// made under (entryTempPrefix), which no start refuses less.
			if err != nil || filepath.Dir(end) != mnt || !door.Word.MatchString(filepath.Base(end)) {
				continue
			}
			if _, err := os.Lstat(end); err == nil {
				continue
			}
			if err := s.closedDir(mnt, "rX"); err != nil {
				return err
			}
			if err := s.makeEntry(end, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// closeMnt brings mnt, an environment's mnt there already, to what the door makes of one at each
// request that binds it (entries, a start's compose): mnt and its parent as closedDir makes them,
// each entry the deploy user owns with the ACL makeEntry gives one (its group nothing, a
// directory's default ACL too), an entry its owner was given (chowned to a container's uid)
// skipped, never failing the start. An older door's environment is then closed at its next
// release, whatever it was made with.
func (s *doorSide) closeMnt(mnt string) error {
	if err := s.closedDir(mnt, "rX"); err != nil {
		return err
	}
	entries, err := os.ReadDir(mnt)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		p := filepath.Join(mnt, e.Name())
		fi, err := os.Lstat(p)
		if err != nil {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || fi.Mode()&os.ModeSymlink != 0 || int(st.Uid) != os.Getuid() {
			continue
		}
		if fi.IsDir() {
			_ = s.acl(p, "rwX", "rX", true)
		} else if fi.Mode().IsRegular() {
			_ = s.acl(p, "rw", "r", false)
		}
	}
	return nil
}
