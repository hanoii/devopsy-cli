package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// The copy of a sync's data: rsync within one server or between two, entries of mnt and named
// volumes.

// rsyncEntry copies the entry d of the mnt srcMnt into dstMnt's, as
// root in the util image (remote.RsyncCopy, opts after it), in the
// container c: a file entry in place (a container bind-mounts
// the file's inode, and a replaced file would leave it reading the old
// one until recreated). Files vanished during the copy (rsync's 24) are
// a notice; a failure says the entry is half copied.
func rsyncEntry(ctx context.Context, c container, srcMnt, dstMnt, d string, file bool, opts ...string) error {
	report.Info("rsync mnt/" + d)
	run := append(append([]string{"-v", srcMnt + ":/src:ro", "-v", dstMnt + ":/dst", remote.UtilImage}, remote.RsyncCopy...), opts...)
	src, dst := "/src/"+d+"/", "/dst/"+d+"/"
	if file {
		src, dst = "/src/"+d, "/dst/"
		run = append(run, "--inplace")
	}
	return rsyncRun(ctx, c, append(run, src, dst), "mnt/"+d)
}

// rsyncVolume copies the named volume key from its mount src
// (<name>:/src/<key>:ro) into dst's (<name or dir>:/dst/<key>), as
// rsyncEntry copies an entry.
func rsyncVolume(ctx context.Context, c container, src, dst, key string, opts ...string) error {
	report.Info("rsync volume " + key)
	run := append(append([]string{"-v", src, "-v", dst, remote.UtilImage}, remote.RsyncCopy...), opts...)
	return rsyncRun(ctx, c, append(run, "/src/"+key+"/", "/dst/"+key+"/"), "the volume "+key)
}

// rsyncRun runs args as the util container c, what being what it
// copies, for its notices.
func rsyncRun(ctx context.Context, c container, args []string, what string) error {
	if err := dockerRun(ctx, c, args...); err != nil {
		if ctx.Err() == nil && exitCode(err) == remote.RsyncVanished {
			report.Info("rsync " + what + ": " + remote.RsyncVanishedNotice)
			return nil
		}
		report.Info(what + " " + remote.HalfCopiedNotice)
		if ctx.Err() != nil {
			return interrupted(ctx, err)
		}
		return fmt.Errorf("rsync %s: %w", what, err)
	}
	return nil
}

// shareable is what of src the child's labels share (shares, its list's)
// that a copy into the child may clone: an entry that is a directory on
// both sides, never a link (Docker would mount what it points to, which
// the clone empties as root), made in the child when missing
// (makeEntry); and a volume. The rest is rsynced; whether the data
// clones there is shareInto's to find, before it empties anything.
func shareable(src dataSet, childMnt string, shares map[string]bool) map[string]bool {
	ok := map[string]bool{}
	for _, e := range src.entries {
		if !shares[e] || slices.Contains(src.files, e) {
			continue
		}
		if fi, err := os.Lstat(filepath.Join(src.mnt, e)); err != nil || !fi.IsDir() {
			continue
		}
		if err := makeEntry(childMnt, e); err != nil {
			report.SayErr(report.InfoLevel, fmt.Errorf("mnt/%s: %w: rsynced, not shared (%s)", e, err, cli.DataCopyReflinkLabel))
			continue
		}
		ok[e] = true
	}
	for _, v := range src.volumes {
		if shares[v.Key] {
			ok[v.Key] = true
		}
	}
	return ok
}

// shareSpecial and shareNoReflink are shareScript's exits, read by shareInto.
const (
	shareSpecial   = 3
	shareNoReflink = 4
)

// shareScript is shareInto's, for $1 the parent's data and $2 the
// child's. Before anything changes: exit shareSpecial when $1 holds anything but
// files, directories and links, and shareNoReflink when one of its files does not
// clone into $2 by reflinks (the filesystem has none, or they differ).
// Then $2 emptied, never removed, and $1 cloned into it, twice when the
// first fails (a file the live parent removed meanwhile fails cp, which
// goes on with the rest: the second pass finds the tree as it is now),
// and any special file made meanwhile removed. Last, the parent's owners
// mapped to the child's own uids, $3 and $4 (uids.MapScript): a clone
// keeps the owners it is cloned with.
var shareScript = "set -e\n" + uids.MapScript + `[ -z "$(find "$1" \( ! -type f ! -type d ! -type l \) -print -quit)" ] || exit ` + strconv.Itoa(shareSpecial) + `
f=$(find "$1" -type f -print -quit)
if [ -n "$f" ]; then
  cp --reflink=always "$f" "$2/.devopsy-reflink.$$" 2>/dev/null || { rm -f "$2/.devopsy-reflink.$$"; exit ` + strconv.Itoa(shareNoReflink) + `; }
  rm -f "$2/.devopsy-reflink.$$"
fi
find "$2" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
cp -a --reflink=always "$1/." "$2/" || cp -a --reflink=always "$1/." "$2/"
find "$2" \( ! -type f ! -type d ! -type l \) -delete
map_owners "$2" "$3" "$4"
`

// shareMount is the --mount of x at target: a bind of x when it is a
// path (an entry, a clone's volume), else the volume x.
func shareMount(x, target string) (string, error) {
	if filepath.IsAbs(x) {
		return bindMount(x, target)
	}
	return "type=volume,source=" + x + ",target=" + target, nil
}

// shareInto clones src (the parent's entry, or its volume's name or
// clone) into dst (the child's entry, or its volume's name) by reflinks,
// as root in the util image (shareScript), so the child shares the
// parent's blocks until either side writes: ok when it did. cloneless
// when src does not clone into dst: nothing changed, the caller rsyncs
// it and the rest. Any other failure: false, said, and the caller
// rsyncs it, which replaces whatever the clone left.
func shareInto(ctx context.Context, c container, src, dst, what string, m uids.Map) (ok, cloneless bool) {
	from, err := shareMount(src, "/s")
	if err == nil {
		var into string
		if into, err = shareMount(dst, "/d"); err == nil {
			err = dockerRun(ctx, c, append([]string{"--network", "none", "--mount", from + ",readonly", "--mount", into, remote.UtilImage, "sh", "-c", shareScript, "sh", "/s", "/d"}, m.Args()...)...)
		}
	}
	switch {
	case err == nil:
		report.Info(what + " shared with the parent by reflinks (" + cli.DataCopyReflinkLabel + ")")
		return true, false
	case ctx.Err() != nil:
	case exitCode(err) == shareNoReflink:
		return false, true
	case exitCode(err) == shareSpecial:
		report.Info(what + " holds device nodes, FIFOs or sockets, which no copy carries: rsynced, not shared (" + cli.DataCopyReflinkLabel + ")")
	default:
		report.Info(what + ": the clone into the child failed: rsynced (" + cli.DataCopyReflinkLabel + ")")
	}
	return false, false
}

// rsyncdConf serves the entries of mnt and the named volumes being
// copied, each as a module of its name (the volumes mounted at
// /vol/<key>), read-only, as root, so every owner's files are read;
// nothing else under mnt can be asked for (a custom database's datadir,
// the directory of a service without data). The daemon lives for one
// copy and publishes no port.
func rsyncdConf(entries, files, volumes []string) string {
	conf := "uid = 0\ngid = 0\nuse chroot = yes\nread only = yes\n"
	for _, e := range entries {
		if slices.Contains(files, e) {
			// A module is a directory: mnt, filtered down to the file.
			conf += "[" + e + "]\npath = /mnt\ninclude = /" + e + "\nexclude = *\n"
			continue
		}
		conf += "[" + e + "]\npath = " + path.Join("/mnt", e) + "\n"
	}
	for _, v := range volumes {
		conf += "[" + v + "]\npath = " + path.Join("/vol", v) + "\n"
	}
	return conf
}

// syncData is what the push copies as files: dirs (entries of the
// parent's mnt) and vols (its named volumes) that are there on this
// server, each missing one skipped, said.
func syncData(ctx context.Context, projectDir string, dirs []string, vols []cli.Volume) (dataSet, error) {
	mnt, err := filepath.EvalSymlinks(filepath.Join(projectDir, "mnt"))
	if err != nil {
		return dataSet{}, fmt.Errorf("the parent's mnt: %w", err)
	}
	d := dataSet{mnt: mnt}
	// Entries are directories, or files a service bind-mounts alone
	// (./mnt/app.ini): copied into mnt, not as a directory.
	for _, e := range dirs {
		info, err := os.Stat(filepath.Join(mnt, e))
		if err != nil {
			report.Info("mnt/" + e + " does not exist on this server: skipped")
			continue
		}
		d.entries = append(d.entries, e)
		if !info.IsDir() {
			d.files = append(d.files, e)
		}
	}
	for _, v := range vols {
		ok, err := volumeExists(ctx, v.Name)
		if err != nil {
			return dataSet{}, err
		}
		if !ok {
			report.Info("the volume " + v.Key + " does not exist on this server: skipped")
			continue
		}
		d.volumes = append(d.volumes, v)
	}
	return d, nil
}

// in is d as cloneData cloned it into dir: its entries in dir/mnt, each
// volume's files in dir/volumes/<key>, which a copy mounts by path where
// it mounted the volume by name.
func (d dataSet) in(dir string) dataSet {
	c := dataSet{mnt: filepath.Join(dir, "mnt"), entries: d.entries, files: d.files}
	for _, v := range d.volumes {
		c.volumes = append(c.volumes, cli.Volume{Key: v.Key, Name: filepath.Join(dir, "volumes", v.Key)})
	}
	return c
}

// syncRsync copies src (syncData: the parent's data, or its clone, in)
// into the child: its entries into the child's mnt and its volumes into
// the child's volumes of the same keys, replacing what is there
// (--delete), as root in devopsy's util image, owners kept
// (--numeric-ids) unless the child's labels own the entry (owners, from
// its list): then every file it writes is that owner's (--chown). A
// volume keeps the owners it is copied with: its files are its image's
// users'. The child's volumes are there already (its prepare, or a
// reset's wipe, made them): one missing fails before anything is
// written. parent is the parent's compose name, whose daemon an earlier
// push may have left (remote.TaskSource).
// Same server: one container with both mounts. Across servers: an rsync
// daemon on this server with no network, and per entry or volume an SSH
// session with the sync's key whose stdin and stdout are the daemon's, the
// child's rsync at the other end (receiveOne).
func syncRsync(ctx context.Context, src dataSet, parent string, owners map[string]string, shares map[string]bool, m uids.Map, last bool, changing func()) error {
	// Before its first write into the child, a failure is the interrupt once ctx ended (what
	// ran under it says only "signal: killed"), and nothing was copied.
	before := func(err error) error {
		if interrupted(ctx, err) == errInterrupted {
			return fmt.Errorf("%w: nothing copied", errInterrupted)
		}
		return err
	}
	toDir, _, err := syncEnv(cli.SyncPushFlag)
	if err != nil {
		return err
	}
	present, files, volumes := src.entries, src.files, src.volumes
	if len(present) == 0 && len(volumes) == 0 {
		return nil
	}
	toProject := os.Getenv(remote.SyncToProjectEnv)

	to := os.Getenv(remote.SyncToEnv)
	syncID, toBase, reset := os.Getenv(remote.SyncIDEnv), os.Getenv(remote.SyncToBaseEnv), os.Getenv(remote.SyncResetEnv) != ""
	if to == "" {
		childMnt, err := filepath.EvalSymlinks(path.Join(toDir, "mnt"))
		if err != nil {
			return fmt.Errorf("the child's mnt: %w", err)
		}
		if !reset {
			// Before the claim: nothing written when one is missing. (A
			// reset's wipe takes them down with the rest at the claim,
			// and makes them again.)
			for _, v := range volumes {
				if ok, err := volumeExists(ctx, toProject+"_"+v.Key); err != nil {
					return before(err)
				} else if !ok {
					return fmt.Errorf("the child's volume %s_%s is missing: nothing copied", toProject, v.Key)
				}
			}
		}
		first, err := claimWrite(toBase)
		if err != nil {
			return err
		}
		// The claim of the child's gate is its first write there.
		changing()
		if first && reset {
			if err := wipeChild(ctx); err != nil {
				return err
			}
		}
		// The sync's writes into the child: what its holder ends.
		write := newContainer("sync", toProject, syncID, remote.SyncTask(syncID))
		shares = shareable(src, childMnt, shares)
		shared := map[string]string{}
		// The first that will not clone says so for all, and the rest are
		// rsynced too, without a try.
		share := func(c container, from, into, what string) bool {
			ok, cloneless := shareInto(ctx, c, from, into, what, m)
			if cloneless {
				report.Info("no reflinks between the parent's data and the child's: " + cli.DataCopyReflinkLabel + " rsynced as any")
				shares = nil
			}
			return ok
		}
		for i, d := range present {
			if shares[d] {
				if share(write.with(fmt.Sprintf("-share-%d", i)), filepath.Join(src.mnt, d), filepath.Join(childMnt, d), "mnt/"+d) {
					if o := owners[d]; o != "" {
						shared[d] = o
					}
					continue
				}
			}
			// An owned entry's files all go to its owner (--chown); any other's by the map,
			// rsync refusing the two together.
			opts := m.RsyncArgs()
			if o := owners[d]; o != "" {
				opts = []string{"--chown=" + o}
			}
			if err := rsyncEntry(ctx, write.with(fmt.Sprintf("-rsync-%d", i)), src.mnt, childMnt, d, slices.Contains(files, d), opts...); err != nil {
				return err
			}
		}
		for i, v := range volumes {
			if shares[v.Key] && share(write.with(fmt.Sprintf("-share-v%d", i)), v.Name, toProject+"_"+v.Key, "the volume "+v.Key) {
				continue
			}
			if err := rsyncVolume(ctx, write.with(fmt.Sprintf("-rsync-v%d", i)), v.Name+":/src/"+v.Key+":ro", toProject+"_"+v.Key+":/dst/"+v.Key, v.Key, m.RsyncArgs()...); err != nil {
				return err
			}
		}
		// A clone keeps the parent's owners, mapped by its script: an owned
		// entry's own, as the rsync's --chown gives them.
		if err := ownMnt(ctx, childMnt, shared, write.with("-owners")); err != nil {
			return err
		}
		if last {
			return recordWrite(toBase, remote.DoneLine(syncID))
		}
		return nil
	}

	// A daemon an earlier push left (its devopsy killed outright) goes:
	// this push holds the parent's sync lock, so no other is serving.
	if err := removeLeft(parent, remote.TaskSource); err != nil {
		return before(err)
	}
	daemon := append(append([]string{"run", "--rm", "-d", "--network", "none"}, newContainer("sync", parent, syncID+"-daemon", remote.TaskSource).runArgs()...), "-v", src.mnt+":/mnt:ro")
	var keys []string
	for _, v := range volumes {
		daemon = append(daemon, "-v", v.Name+":/vol/"+v.Key+":ro")
		keys = append(keys, v.Key)
	}
	// With no network and no password: it serves each session over docker exec
	// (daemonServe), and nothing else reaches it.
	start := append(daemon, "-e", "RSYNCD_CONF="+rsyncdConf(present, files, keys), remote.UtilImage,
		"sh", "-c", rsyncDaemonScript)
	trace(append([]string{"docker"}, start...))
	startCmd := exec.CommandContext(ctx, "docker", start...)
	startCmd.Stderr, startCmd.Env = errOut, dockerEnv("docker", os.Environ())
	out, err := startCmd.Output()
	id := strings.TrimSpace(string(out))
	if err != nil {
		return before(fmt.Errorf("starting the rsync daemon: %w", err))
	}
	if id == "" {
		return errors.New("starting the rsync daemon: docker named no container")
	}
	// Removed whatever happens, an interrupt included (ctx is cancelled
	// then: not this).
	defer func() {
		trace([]string{"docker", "rm", "-f", id})
		cmd := exec.Command("docker", "rm", "-f", id)
		cmd.Stderr, cmd.Env = errOut, dockerEnv("docker", os.Environ()) // stdout: the id again
		_ = cmd.Run()
	}()
	// Its settings are written last: a listing of its modules proves them there.
	ready := false
	for i := 0; i < 50 && !ready; i++ {
		if err := ctx.Err(); err != nil {
			return before(err)
		}
		c, err := daemonListing(ctx, id)
		if err != nil {
			return before(err)
		}
		out, _ := c.Output()
		c.Stdin.(*os.File).Close()
		if ready = bytes.Contains(out, []byte("@RSYNCD: EXIT")); !ready {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !ready {
		return fmt.Errorf("the rsync daemon did not answer in 5 seconds")
	}
	// One session per entry and volume: the child's rsync and this daemon at its two ends.
	var items []syncReceive
	for _, d := range present {
		items = append(items, syncReceive{Entry: d, File: slices.Contains(files, d)})
	}
	for _, k := range keys {
		items = append(items, syncReceive{Volume: k})
	}
	items[len(items)-1].Last = last
	// The first receive session claims the child's gate before its rsync says a word: changing
	// once a byte of it comes (receiveSession).
	for _, it := range items {
		if err := receiveSession(ctx, to, id, it, changing); err != nil {
			return err
		}
	}
	return nil
}
