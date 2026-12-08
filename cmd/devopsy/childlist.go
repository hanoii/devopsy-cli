package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// The child's list of its services (--sync-services list), read on the parent, and its checks
// against the parent's labels.

// childService is a line of the child's --sync-services list: a service,
// how a copy carries its data there (volumes, custom or none) and its
// stop word, its
// containers' state (running, exited..., none without one), its
// entries of mnt, the owners of those it owns (entry to <uid>:<gid>,
// cli.MntOwnerLabel), and its named volumes, by key.
type childService struct {
	Name, Copy, Stop, State string
	Dirs, Volumes           []string
	Owners                  map[string]string
	// Reflink is its cli.DataCopyReflinkLabel.
	Reflink bool
	// Kinds are its entries the child has, each a file, a dir or a link (listKinds).
	Kinds map[string]string
}

// listReflink is the list's seventh field for a service labeled
// cli.DataCopyReflinkLabel=true, empty otherwise.
const listReflink = "reflink"

// childShares are the entries and volumes (by key: no entry is named
// like one) the child's labels share with the parent by reflinks (its
// list's seventh field).
func childShares(child []childService) map[string]bool {
	shares := map[string]bool{}
	for _, c := range child {
		if !c.Reflink {
			continue
		}
		for _, d := range append(slices.Clone(c.Dirs), c.Volumes...) {
			shares[d] = true
		}
	}
	return shares
}

// childOwners are the owners of the child's entries, from its list: what
// the rsync gives every file it writes there (--chown), so a parent's
// owners never land on the child. The child's own check refuses two
// owners on one entry.
// childNamed are dirs and vols, the parent's to copy, that the child's labels name too, the
// rest said and left out: the child mounts none of them, and its receive refuses what its
// labels do not name.
func childNamed(dirs []string, vols []cli.Volume, child []childService) ([]string, []cli.Volume) {
	var named, keys []string
	for _, c := range child {
		named, keys = append(named, c.Dirs...), append(keys, c.Volumes...)
	}
	var d []string
	for _, e := range dirs {
		if slices.Contains(named, e) {
			d = append(d, e)
		} else {
			report.Info("mnt/" + e + " not copied: the child's labels name no such entry")
		}
	}
	var v []cli.Volume
	for _, vol := range vols {
		if slices.Contains(keys, vol.Key) {
			v = append(v, vol)
		} else {
			report.Info("the volume " + vol.Key + " not copied: the child's labels name no such volume")
		}
	}
	return d, v
}

// kindMismatch refuses an entry the parent copies that the child has as another kind (a file
// for a directory), before anything stops: the copy would fail at that entry, past the ones
// before it. A link, and an empty directory for a file, are refused across servers only, as
// the receive refuses them: on one server the rsync mounts the child's mnt whole, a link
// there is the child's data on another disk, and an empty directory is what its first release
// made for an entry it did not know is a file, which the rsync replaces. A reset wipes the
// child's entries first, so none is refused there.
func kindMismatch(src dataSet, child []childService, reset, across bool) error {
	if reset {
		return nil
	}
	kinds := childKinds(child)
	for _, e := range src.entries {
		want := "dir"
		if slices.Contains(src.files, e) {
			want = "file"
		}
		switch k := kinds[e]; {
		case k == "link" && across:
			return report.Refused(fmt.Errorf("the child's mnt/%s is a symbolic link: nothing copied", e))
		case k == "empty" && want == "file" && across:
			return report.Refused(fmt.Errorf("the child's mnt/%s is a directory and the parent's a file: make it a file there, or start it over (--reset): nothing copied", e))
		case k == "link", k == "empty":
		case k != "" && k != want:
			return report.Refused(fmt.Errorf("the child's mnt/%s is a %s and the parent's a %s: make it a %s there, or start it over (--reset): nothing copied", e, kindName(k), kindName(want), kindName(want)))
		}
	}
	return nil
}

func kindName(k string) string {
	if k == "dir" {
		return "directory"
	}
	return k
}

// childKinds are the kinds of the entries the child has (its list's eighth field).
func childKinds(child []childService) map[string]string {
	kinds := map[string]string{}
	for _, c := range child {
		for e, k := range c.Kinds {
			kinds[e] = k
		}
	}
	return kinds
}

// listKinds is a service's kinds column in --sync-services list: <entry>=file|dir|empty|link
// for each of its entries mnt has, space separated, empty an empty directory (one a first
// release made for its start, the entry's kind not known yet).
func listKinds(mnt string, s cli.SyncService) string {
	var out []string
	for _, d := range s.Dirs {
		fi, err := os.Lstat(filepath.Join(mnt, d))
		switch {
		case err != nil:
		case fi.Mode()&os.ModeSymlink != 0:
			out = append(out, d+"=link")
		case fi.IsDir():
			if ents, err := os.ReadDir(filepath.Join(mnt, d)); err == nil && len(ents) == 0 {
				out = append(out, d+"=empty")
			} else {
				out = append(out, d+"=dir")
			}
		default:
			out = append(out, d+"=file")
		}
	}
	return strings.Join(out, " ")
}

func childOwners(child []childService) map[string]string {
	owners := map[string]string{}
	for _, c := range child {
		for e, o := range c.Owners {
			owners[e] = o
		}
	}
	return owners
}

// listOwners is a service's owners column in --sync-services list:
// <entry>=<uid>:<gid> for each entry it owns, space separated (entries
// have no whitespace, owners no =).
func listOwners(s cli.SyncService) string {
	var out []string
	if s.Owner != "" {
		for _, d := range s.Writable {
			out = append(out, d+"="+s.Owner)
		}
	}
	return strings.Join(out, " ")
}

// listMark starts the list's line for the child's import mark, followed
// by a tab and the service: no service is named so.
const listMark = "!import"

// restoreMarkNeed is what a parent's devopsy needs to sync into a child
// a restore left marked: the flag that came with restores' marks.
const restoreMarkNeed = "snapshot-step"

// listRestore starts the child's list's lines for a restore's mark: one
// per service with data of the snapshot it names, its entries and
// volumes, which a sync must copy all of to clear the mark.
const listRestore = "!restore"

// childServices asks the child's release for its services, and the
// service of its import's mark if any, through --sync-exec, after it
// prepared them: across servers the sync's first session there, which
// checks the child's devopsy for needs too.
func childServices(ctx context.Context) ([]childService, string, []childService, uids.Map, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, "", nil, uids.Map{}, err
	}
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, self, cli.SyncExecFlag, cli.SyncServicesFlag, "list")
	stderr := childErr()
	defer stderr.Flush()
	cmd.Stdout, cmd.Stderr, cmd.Env = &out, stderr, syncExecEnv(os.Environ())
	if err := cmd.Run(); err != nil {
		return nil, "", nil, uids.Map{}, fmt.Errorf("listing the child's services: %w", err)
	}
	services, mark, restore := parseChildServices(out.String())
	m, err := parseChildUIDs(out.String())
	return services, mark, restore, m, err
}

// listUIDs starts the child's list's line of its own two uids, the environment's and its
// project's (uids.Map), what a copy into it maps the parent's owners to: no service is
// named so.
const listUIDs = "!uids"

// parseChildUIDs reads the child's own uids from its list (listUIDs): a list without them
// refuses the copy, whose map would otherwise give the parent's files to no one's uid.
func parseChildUIDs(out string) (uids.Map, error) {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) != 3 || f[0] != listUIDs {
			continue
		}
		env, err := uids.ParseUID(f[1])
		if err != nil {
			break
		}
		project, err := uids.ParseUID(f[2])
		if err != nil {
			break
		}
		return uids.Map{Env: env, Project: project}, nil
	}
	return uids.Map{}, errors.New("the child's list gives no uids of its own: nothing copied")
}

// ownMap is the uid map of the environment at cwd, the receiving side of a copy: its own
// two uids as its load gives them (cli.UIDEnv, cli.ProjectUIDEnv; in a release the
// server's claims, without a target the plain hashes under the caller's).
func ownMap(cwd string) (uids.Map, error) {
	envUID, projectUID, err := cli.LoadedUIDs(cwd, os.Environ())
	if err != nil {
		return uids.Map{}, err
	}
	env, err := uids.ParseUID(envUID)
	if err != nil {
		return uids.Map{}, fmt.Errorf("%s: %w", cli.UIDEnv, err)
	}
	project, err := uids.ParseUID(projectUID)
	if err != nil {
		return uids.Map{}, fmt.Errorf("%s: %w", cli.ProjectUIDEnv, err)
	}
	return uids.Map{Env: env, Project: project}, nil
}

// childUtilImage gets the child's server's devopsy-util ready
// (remote.UtilImageFlag) through --sync-exec, in a session of its own.
func childUtilImage(ctx context.Context) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, self, cli.SyncExecFlag, remote.UtilImageFlag)
	stderr := childErr()
	defer stderr.Flush()
	cmd.Stdout, cmd.Stderr, cmd.Env = childOut(), stderr, syncExecEnv(os.Environ())
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("getting the child's server's %s ready: %w", remote.UtilImage, err)
	}
	return nil
}

// parseChildServices reads --sync-services list: per service its name,
// label (<copy>+<stop word>), state, entries, owners (listOwners),
// volumes and listReflink,
// the import mark's line (listMark), whose service it returns, and a
// restore mark's (listRestore), its services with their entries and
// volumes.
func parseChildServices(out string) (services []childService, mark string, restore []childService) {
	// Lines one by one: the last service's entries may be empty, its
	// line ending in a tab.
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) == 2 && f[0] == listMark {
			mark = f[1]
			continue
		}
		if len(f) == 4 && f[0] == listRestore {
			restore = append(restore, childService{Name: f[1], Dirs: strings.Fields(f[2]), Volumes: strings.Fields(f[3])})
			continue
		}
		if len(f) < 4 {
			continue
		}
		copy, stop, _ := strings.Cut(f[1], "+")
		c := childService{Name: f[0], Copy: copy, Stop: cmp.Or(stop, cli.StopNever), State: f[2], Dirs: strings.Fields(f[3]), Owners: map[string]string{}}
		if len(f) > 4 {
			for _, eo := range strings.Fields(f[4]) {
				if i := strings.LastIndex(eo, "="); i > 0 {
					c.Owners[eo[:i]] = eo[i+1:]
				}
			}
		}
		if len(f) > 5 {
			c.Volumes = strings.Fields(f[5])
		}
		if len(f) > 6 {
			c.Reflink = f[6] == listReflink
		}
		if len(f) > 7 {
			c.Kinds = map[string]string{}
			for _, ek := range strings.Fields(f[7]) {
				if e, k, ok := strings.Cut(ek, "="); ok {
					c.Kinds[e] = k
				}
			}
		}
		services = append(services, c)
	}
	return services, mark, restore
}

// streamMismatches names the services one side copies as custom and the
// other does not: a parent custom one the child does not label custom
// (its import would refuse it, after the rsync and the streams before
// it), and a child custom one the parent copies as volumes (its import
// would never run).
// Refused before anything stops, with the way out (labelsAlike).
func streamMismatches(parent []cli.SyncService, streams []string, child []childService) []string {
	var out []string
	for _, name := range streams {
		i := slices.IndexFunc(child, func(c childService) bool { return c.Name == name })
		switch {
		case i < 0:
			out = append(out, fmt.Sprintf("the parent streams %s (%s=%s) and the child has no service %s", name, cli.DataCopyLabel, cli.CopyCustom, name))
		case child[i].Copy != cli.CopyCustom:
			out = append(out, fmt.Sprintf("the parent streams %s (%s=%s) and the child copies it as %s: its import would refuse it", name, cli.DataCopyLabel, cli.CopyCustom, childCopy(child[i])))
		}
	}
	for _, c := range child {
		if p, ok := cli.SyncFind(parent, c.Name); ok && c.Copy == cli.CopyCustom && p.Copy == cli.CopyVolumes {
			out = append(out, fmt.Sprintf("the child streams %s (%s=%s) and the parent copies it as files (%s=%s): its import would never run", c.Name, cli.DataCopyLabel, cli.CopyCustom, cli.DataCopyLabel, cli.CopyVolumes))
		}
	}
	return out
}

// stopMismatches names the services whose stop word differs between the
// sides (parent import, child never from its own shared/.env): the child
// then serves, or stops, otherwise than the parent's labels say. Only
// said.
func stopMismatches(parent []cli.SyncService, child []childService) []string {
	var out []string
	for _, c := range child {
		if p, ok := cli.SyncFind(parent, c.Name); ok && p.Stop != c.Stop {
			out = append(out, fmt.Sprintf("%s is %s=%s on the parent and %s on the child, which stops it by its own", c.Name, cli.DataStopLabel, p.Stop, c.Stop))
		}
	}
	return out
}

// syncListLabel is a service's label column in --sync-services list: how
// a copy carries its data (volumes, custom, or none, which a service
// without data has too), + and its stop word.
func syncListLabel(s cli.SyncService) string {
	return s.Copy + "+" + s.Stop
}

// childCopy says how the child's service c is copied, for a message.
func childCopy(c childService) string {
	if c.Copy == cli.CopyNone {
		return "nothing (no data, or " + cli.DataCopyLabel + "=" + cli.CopyNone + ")"
	}
	return cli.DataCopyLabel + "=" + c.Copy
}

// syncConflicts names the child's services the rsync would change under:
// running, with an entry the parent copies among their mounts, and not
// copied as volumes there (which says so on purpose). One the child's
// side stopped is not running any more; one copied as custom, as none or
// without data is left running, and the two sides disagree.
func syncConflicts(parent []cli.SyncService, child []childService) []string {
	dirs, vols := cli.SyncDirs(parent), cli.SyncVolumes(parent)
	if len(dirs)+len(vols) == 0 {
		return nil
	}
	copied := func(d string) bool { return slices.Contains(dirs, d) }
	from := func(d string) string {
		for _, s := range parent {
			if s.Copy == cli.CopyVolumes && slices.Contains(s.Dirs, d) {
				return s.Name + " (" + cli.DataCopyLabel + "=" + s.Copy + ")"
			}
		}
		return "another service"
	}
	var conflicts []string
	for _, c := range child {
		if c.State != "running" && c.State != "restarting" || c.Copy == cli.CopyVolumes {
			continue
		}
		// One line per service: its first entry, else its first volume.
		what := ""
		if i := slices.IndexFunc(c.Dirs, copied); i >= 0 {
			what = "mnt/" + c.Dirs[i] + " would change under it: the parent copies it for " + from(c.Dirs[i])
		} else if i := slices.IndexFunc(c.Volumes, func(k string) bool { return slices.Contains(vols, k) }); i >= 0 {
			what = "the volume " + c.Volumes[i] + " would change under it: the parent copies it"
		}
		if what != "" {
			conflicts = append(conflicts, fmt.Sprintf("the child's %s is running, copied as %s, and %s", c.Name, childCopy(c), what))
		}
	}
	return conflicts
}
