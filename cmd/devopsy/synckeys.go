package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// runSyncKey is the hidden --sync-key (remote.SyncKeyFlag) add <id> <base> <to> <reset|->
// <blob> | remove <id>: a sync's key on the child's server, the holder's, whatever its user,
// so no script branches on it. The deploy user writes its own authorized_keys; a project
// user, who never edits its keys, asks the door, which writes its sync keys
// (remote.DoorSyncKeysFile).
func runSyncKey(args []string) int {
	if behindDoor() {
		if _, err := doorAnswered(true, maxPath, doorAskWait, append([]string{"sync-key"}, args...)...); err != nil {
			if !doorRefusedIt(err) {
				return failErr(fmt.Errorf("the door: %w", err))
			}
			return 1
		}
		return 0
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return failErr(err)
	}
	if err := editSyncKeys(filepath.Join(home, ".ssh", "authorized_keys"), selfPath(), args, time.Now(), nil, nil); err != nil {
		return failErr(err)
	}
	return 0
}

// selfPath is this devopsy's absolute path, links resolved: what a sync key's forced
// command runs, since sshd runs it with a PATH of its own.
func selfPath() string {
	self, err := os.Executable()
	if err != nil {
		return ""
	}
	if p, err := filepath.EvalSymlinks(self); err == nil {
		return p
	}
	return self
}

// editSyncKeys does --sync-key's args to file, an authorized_keys, under the lock the
// --ssh-keys scripts take beside it (keysLock), so neither loses the other's edit: add
// writes the sync's line (remote.SyncKeyLine, devopsy the forced command's), one per sync,
// sweeping the sync keys whose expiry passed; remove drops a sync's, if any. Every other
// line stays as it is. still, if any, refuses an add under that lock: the door's, for a
// request its user's keys changed under (doorSide.keysAt).
func editSyncKeys(file, devopsy string, args []string, now time.Time, still func() error, added func(id, base, line string) error) error {
	switch {
	case len(args) == 6 && args[0] == "add" && (args[4] == "reset" || args[4] == "-"):
		line, err := remote.SyncKeyLine(devopsy, args[1], args[2], args[3], args[4] == "reset", args[5], now.Add(remote.SyncKeyLife))
		if err != nil {
			return err
		}
		return lockedKeys(context.Background(), file, func(lines []string) ([]string, error) {
			if still != nil {
				if err := still(); err != nil {
					return nil, err
				}
			}
			var kept []string
			for _, l := range lines {
				id, base, exp, sync := syncKeyOf(l)
				if sync && id == args[1] {
					return nil, fmt.Errorf("sync %s has a key already", id)
				}
				// Expired, or an earlier sync's into this environment: its
				// holder is gone, since this one holds the lock.
				if sync && (!exp.After(now) || base == args[2]) {
					continue
				}
				kept = append(kept, l)
			}
			// Past every check, last before the file is replaced: a line said of it then is of a
			// key the add would put in.
			if added != nil {
				if err := added(args[1], args[2], line); err != nil {
					return nil, err
				}
			}
			return append(kept, line), nil
		})
	case len(args) == 2 && args[0] == "remove" && remote.SyncIDPattern.MatchString(args[1]):
		return lockedKeys(context.Background(), file, func(lines []string) ([]string, error) {
			var kept []string
			for _, l := range lines {
				if id, _, _, sync := syncKeyOf(l); !sync || id != args[1] {
					kept = append(kept, l)
				}
			}
			return kept, nil
		})
	}
	// The word at fault: past add's or remove's words, else among them (an id that is none).
	u := cli.UsageError{Flag: remote.SyncKeyFlag, Needs: "add or remove"}
	switch {
	case len(args) > 0 && args[0] == "add":
		u = cli.WordsError(remote.SyncKeyFlag, args, "add", "<id>", "<base>", "<to>", "reset|-", "<blob>")
	case len(args) > 0 && args[0] == "remove":
		u = cli.WordsError(remote.SyncKeyFlag, args, "remove", "<id>")
	case len(args) > 0:
		u.Word = args[0]
	}
	u.Usage = remote.SyncKeyFlag + " add <id> <base> <to> <reset|-> <blob> | remove <id>"
	return u.Err()
}

// syncKeyOf says whether line is a sync's key, and which sync's, into which environment,
// until when.
func syncKeyOf(line string) (id, base string, expiry time.Time, ok bool) {
	k, err := remote.ParseAuthorizedKey(line)
	if err != nil || k == nil {
		return "", "", time.Time{}, false
	}
	if id, ok = remote.SyncKeyID(*k); !ok {
		return "", "", time.Time{}, false
	}
	expiry, _ = remote.SyncKeyExpiry(*k)
	return id, remote.SyncKeyBase(*k), expiry, true
}

// lockedKeys rewrites file's lines through edit under the lock beside it (the --ssh-keys
// scripts' keysLock: <dir>/.<name>.lock), into a file of mode 0600 renamed over it: an edit
// cut halfway leaves the old file. A file that ends up empty is removed. ctx's end ends its wait
// for the lock (errInterrupted).
func lockedKeys(ctx context.Context, file string, edit func([]string) ([]string, error)) error {
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	lock, err := takeKeysLock(ctx, file)
	if err != nil {
		return err
	}
	defer lock.Close()
	data, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var lines []string
	if s := strings.TrimRight(string(data), "\n"); s != "" {
		lines = strings.Split(s, "\n")
	}
	lines, err = edit(lines)
	if err != nil {
		return err
	}
	if len(lines) == 0 {
		if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// keysLockFile is the lock beside a keys file, the --ssh-keys scripts' keysLock's.
func keysLockFile(file string) string {
	return filepath.Join(filepath.Dir(file), "."+filepath.Base(file)+".lock")
}

// takeKeysLock takes the lock beside file (keysLockFile) exclusive: a minute, as the --ssh-keys
// scripts wait for the same lock, its wait naming the file as keysName does, the door's output
// held while it is held (takeHeldLock: the deploy user's end of the user takes it).
func takeKeysLock(ctx context.Context, file string) (*heldLock, error) {
	return takeHeldLock(ctx, keysLockFile(file), syscall.LOCK_EX, boundedWait{what: remote.KeysHeld(keysName(file)), lock: activity.LockKeys, bound: time.Minute}, report.Default())
}

// keysName is file, a keys file, as a wait for its lock names it (remote.KeysHeld): a project
// user's keys or sync keys (remote.DoorKeysFile, remote.DoorSyncKeysFile) by that user
// (remote.UserKeysName), never by their path in the door's directory, since the door says a
// wait's words to the project user (waitLine); any other (the deploy user's own authorized_keys)
// by its path.
func keysName(file string) string {
	user := filepath.Base(file)
	switch file {
	case remote.DoorSyncKeysFile(user):
		return remote.UserSyncKeysName(user)
	case remote.DoorKeysFile(user):
		return remote.UserKeysName(user)
	}
	return file
}

// dropKeysLock removes the lock beside file, holding it, none when it is gone: a destroy's
// last stretch, once its user is gone. A Go waiter meanwhile takes it again where the path is
// then, a file it makes anew, and the --ssh-keys scripts' keysLock keeps the removed one;
// either finds the destroy's mark, or no such user, and changes nothing.
func dropKeysLock(file string) error {
	if _, err := os.Stat(keysLockFile(file)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	lock, err := takeKeysLock(context.Background(), file)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := os.Remove(keysLockFile(file)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// syncKeyDirPrefix and the sync's id name the push's directory for its key, in the
// parent's directory.
const syncKeyDirPrefix = ".devopsy-sync-key."

// takeSyncKey is the push's side of the sync's key: the private half from stdin, read to
// its last line a byte at a time (what follows is the session's beats, the watcher's), and
// the child's host keys (remote.SyncHostKeysEnv) as known hosts under the sync's alias,
// both into a directory of the push's own in base, mode 0700, which the sessions to the
// child use (remote.SyncKeyFileEnv, remote.SyncKnownHostsEnv). No agent: SSH_AUTH_SOCK goes,
// should the login have one. done removes the directory; one a push killed outright left
// goes first, since under the sync lock no other push runs.
func takeSyncKey(base string) (done func(), err error) {
	id := os.Getenv(remote.SyncIDEnv)
	if !remote.SyncIDPattern.MatchString(id) {
		return nil, fmt.Errorf("not a sync's id: %q", id)
	}
	left, _ := filepath.Glob(filepath.Join(base, syncKeyDirPrefix+"*"))
	for _, d := range left {
		_ = os.RemoveAll(d)
	}
	var key []byte
	b := make([]byte, 1)
	for !strings.HasSuffix(string(key), "-----END OPENSSH PRIVATE KEY-----\n") {
		if len(key) > 16<<10 {
			return nil, errors.New("no key on stdin")
		}
		if n, err := os.Stdin.Read(b); n == 0 || err != nil {
			return nil, errors.New("no key on stdin")
		}
		key = append(key, b[0])
	}
	var hosts strings.Builder
	for _, k := range strings.Split(os.Getenv(remote.SyncHostKeysEnv), ",") {
		hosts.WriteString(k + "\n")
	}
	known := remote.SyncKnownHosts(id, hosts.String())
	if known == "" {
		return nil, errors.New("no host key of the child's server")
	}
	dir := filepath.Join(base, syncKeyDirPrefix+id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	done = func() { _ = os.RemoveAll(dir) }
	keyFile, knownFile := filepath.Join(dir, "key"), filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(keyFile, key, 0o600); err != nil {
		done()
		return nil, err
	}
	if err := os.WriteFile(knownFile, []byte(known), 0o600); err != nil {
		done()
		return nil, err
	}
	os.Unsetenv("SSH_AUTH_SOCK")
	os.Setenv(remote.SyncKeyFileEnv, keyFile)
	os.Setenv(remote.SyncKnownHostsEnv, knownFile)
	return done, nil
}
