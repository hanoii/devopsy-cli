package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// A checked tar's entries extracted into mnt, each emptied first.

// emptyAndExtract empties the entry of mnt $2 (a sync's --delete: what
// the source does not have goes) and extracts the members named by the
// rest ($2 as the archive names it: storage, ./storage) of the tar $1, a
// file mounted read-only (decompressed when it is a .zst: a snapshot's),
// as root in the util image so owners and modes come as they were. A
// directory is emptied, never removed, and a file overwritten in place:
// a running container bind-mounts their inodes. It runs in a container
// that mounts that entry alone and the tar (extractEntries). The tar is
// read there, never sent on the container's stdin: Docker's stream ran
// at 8 MB/s on a small DigitalOcean Droplet, a restore's downtime for 1
// GiB 131 s against some 9 for the same tar read in the container
// (measured 2026-10-26). Then what it extracted is mapped to this
// environment's own uids, $3 and $4 (uids.MapScript, "-" for none): GNU
// tar maps owners only when it creates a tar, and the tar carries its
// maker's.
var emptyAndExtract = "set -eu\nset -o pipefail\n" + uids.MapScript + `src=$1 e=$2 ue=$3 up=$4; shift 4
if [ -d "/mnt/$e" ] && [ ! -L "/mnt/$e" ]; then
  find "/mnt/$e" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
fi
case $src in
  *.zst)
    # What tar leaves unread past its end blocks (a tar of large records)
    # is drained: zstd killed by SIGPIPE would fail the pipe.
    zstd -dcq -- "$src" | { s=0; tar -C /mnt -xf - --numeric-owner --overwrite --no-wildcards -- "$@" || s=$?; cat >/dev/null; exit "$s"; } ;;
  *) tar -C /mnt -xf "$src" --numeric-owner --overwrite --no-wildcards -- "$@" ;;
esac
map_owners "/mnt/$e" "$ue" "$up"
`

// extractEntries empties and extracts each entry of mnt the tar in spool
// carries (emptyAndExtract), in a util container of its own, c named
// c.name-extract-<n>, that mounts that entry alone, without a network, and
// reads the whole spool for that entry's members. Why one per entry: the
// service whose entry it is may run meanwhile (its stop label says, and
// never is the default), and its owner can swap a directory the
// extraction just made for a link to ../<another entry>, which GNU tar
// follows as root; here it leads only into the entry itself or the
// throwaway container, never another entry or the host (review of
// 2026-10-23, round 3: one container mounting all of mnt let the app
// plant files in another entry). A missing entry is made first, an
// empty directory or file as the tar has it, for the container to mount;
// a named volume (project's, by its key) is made when missing as compose
// would, and mounted by name.
func extractEntries(ctx context.Context, cwd, mnt, spool string, entries []tarEntry, c container, project string, services []cli.SyncService, m uids.Map) error {
	for i, e := range entries {
		if err := extractEntry(ctx, cwd, mnt, spool, e, c.with(fmt.Sprintf("-extract-%d", i)), project, services, m); err != nil {
			return err
		}
	}
	return nil
}

// extractEntry empties and extracts the entry or volume e from the tar
// file tarFile (plain, or a snapshot's .tar.zst), as extractEntries does
// each, in the util container c, which mounts the file read-only, its
// owners then mapped by m, the environment's own uids (ownMap). An entry
// on macOS without a target is not mapped: Docker fakes a bind mount's
// owners there, and its file sharing may refuse the chown, where a
// volume is Docker's own.
func extractEntry(ctx context.Context, cwd, mnt, tarFile string, e tarEntry, c container, project string, services []cli.SyncService, m uids.Map) error {
	var mount string
	var err error
	if e.volume != nil {
		// A volume: made when missing, as compose would, and mounted
		// by name.
		if err := ensureVolumes(ctx, cwd, project, []cli.Volume{*e.volume}, services); err != nil {
			return err
		}
		mount = "type=volume,source=" + e.volume.Name + ",target=/mnt/" + e.name
	} else {
		if err := readyEntry(mnt, e); err != nil {
			return err
		}
		if mount, err = bindMount(filepath.Join(mnt, e.name), "/mnt/"+e.name); err != nil {
			return err
		}
	}
	// The tar under its own name: a .zst is decompressed (emptyAndExtract).
	in := "/in/" + filepath.Base(tarFile)
	src, err := bindMount(tarFile, in)
	if err != nil {
		return err
	}
	mapped := m.Args()
	if e.volume == nil && runtime.GOOS == "darwin" {
		mapped = []string{"-", "-"}
	}
	run := append(append([]string{"--network", "none", "--mount", mount, "--mount", src + ",readonly", remote.UtilImage, "sh", "-c", emptyAndExtract, "sh", in, e.name}, mapped...), e.forms...)
	if err := dockerRunFresh(ctx, c, run...); err != nil {
		what := "mnt/" + e.name
		if e.volume != nil {
			what = "the volume " + e.name
		}
		return fmt.Errorf("extracting %s: %w", what, err)
	}
	return nil
}

// readyEntry makes the entry e of mnt when missing, as the tar has it: a
// directory (makeEntry) or an empty file.
func readyEntry(mnt string, e tarEntry) error {
	if !e.file {
		return makeEntry(mnt, e.name)
	}
	f, err := os.OpenFile(filepath.Join(mnt, e.name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	// A project user's mnt is the deploy user's: the door makes its entries, and a
	// directory there may be its own, made before it knew this one is a file.
	if errors.Is(err, fs.ErrPermission) && !reachesDocker() {
		return doorEntry(mnt, e.name, true)
	}
	if errors.Is(err, os.ErrExist) {
		if fi, serr := os.Lstat(filepath.Join(mnt, e.name)); serr == nil && fi.IsDir() && !reachesDocker() {
			return doorEntry(mnt, e.name, true)
		}
		return nil
	}
	if err != nil {
		return err
	}
	return f.Close()
}
