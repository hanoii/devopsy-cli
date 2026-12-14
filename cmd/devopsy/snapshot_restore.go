package main

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/compose-spec/compose-go/v2/dotenv"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// A restore on the server: a snapshot's release made, its tars checked, its data landed and
// what it restored recorded.

// mergeTargetEnv is the restored release's devopsy-target.env: snap's
// own lines (the config's env and the commit) but the ones about where it
// runs (remote.TargetWhereLines), each config line's
// comment naming its origin kept with it (cli.OriginMarker) and dropped
// with a line that is dropped, then current's of
// those, and neither's imports: the restore reads its own before its
// checks, as a release does (remote.PrepareScript), since the snapshot's
// are another moment's or server's and the current release's another
// code's.
func mergeTargetEnv(snap, current string) string {
	own := func(s string) []string {
		head, _, _ := strings.Cut(s, cli.ImportedMarker)
		return strings.Split(strings.TrimRight(head, "\n"), "\n")
	}
	key := func(line string) string {
		k, _, _ := strings.Cut(line, "=")
		return strings.TrimSpace(k)
	}
	var b strings.Builder
	origin := ""
	for _, l := range own(snap) {
		switch {
		case strings.HasPrefix(l, cli.OriginMarker):
			origin = l + "\n"
			continue
		case l != "" && !slices.Contains(remote.TargetWhereLines, key(l)):
			b.WriteString(origin + l + "\n")
		}
		origin = ""
	}
	for _, l := range own(current) {
		if slices.Contains(remote.TargetWhereLines, key(l)) {
			b.WriteString(l + "\n")
		}
	}
	return b.String()
}

// restoreFrom is the two releases a restore tells its target by, each read once: the
// snapshot's devopsy-target.env (snap) and the current release's (current), the target the
// snapshot was taken of (source) and the one restoring it (here), each by the one reader of
// those lines (remote.PlaceIn), and whether the source is another target (other): another
// project, instance or environment, whatever its server (a snapshot imported from another
// server for the same target is this target's). A snapshot or a release naming no
// environment is taken for the same target: nothing says otherwise.
type restoreFrom struct {
	snap, current string
	source, here  remote.ReleasePlace
	other         bool
}

// snapshotSource is the restoreFrom of a snapshot's devopsy-target.env and the current
// release's: the one test of a restore across targets, for what it says (saySnapshotSource),
// the lines it writes (restoredTargetEnv) and the keys it takes from its parent (envDiffers).
func snapshotSource(snapTargetEnv, currentTargetEnv string) restoreFrom {
	f := restoreFrom{snap: snapTargetEnv, current: currentTargetEnv}
	f.source, _ = remote.PlaceIn(snapTargetEnv)
	f.here, _ = remote.PlaceIn(currentTargetEnv)
	f.other = f.source.Environment != "" && f.here.Environment != "" &&
		(f.source.Project != f.here.Project || f.source.Instance != f.here.Instance || f.source.Environment != f.here.Environment)
	return f
}

// readSnapshotSource is snapshotSource for snapshot snap restored at cwd, a release's code,
// from their two files; a file that does not read names no target.
func readSnapshotSource(cwd, snap string) restoreFrom {
	current, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return restoreFrom{}
	}
	snapTargetEnv, _ := os.ReadFile(filepath.Join(snap, remote.TargetEnvFile))
	currentTargetEnv, _ := os.ReadFile(filepath.Join(filepath.Dir(current), remote.TargetEnvFile))
	return snapshotSource(string(snapTargetEnv), string(currentTargetEnv))
}

// placeSaid is a release's place as a message names it: its resolved address where that
// names the place's own instance and environment (remote.ReleasePlace.OwnAddress), the
// names a restore tells two targets apart by, else its instance and environment, said to
// be an environment (a name alone beside an address reads as a token): two targets told
// apart are never said by the same words. The words are the file's, an imported snapshot's
// anyone's, so they stay on the line that says them.
func placeSaid(r remote.ReleasePlace) string {
	if a := r.OwnAddress(); a != "" {
		return "@" + report.OnOneLine(a)
	}
	if r.Instance != "" {
		return "environment " + report.OnOneLine(r.Instance+"/"+r.Environment)
	}
	return "environment " + report.OnOneLine(r.Environment)
}

// said is what a restore says of a snapshot taken of another target: the two by their
// addresses, and by their projects too where those differ, which no address names.
func (f restoreFrom) said(id string) string {
	source, here := placeSaid(f.source), placeSaid(f.here)
	if f.source.Project != f.here.Project {
		source, here = "project "+report.OnOneLine(f.source.Project)+"'s "+source, "project "+report.OnOneLine(f.here.Project)+"'s "+here
	}
	return "snapshot " + id + " was taken of " + source + ", not of " + here
}

// saySnapshotSource says, before a restore's question or before anything stops, where snap
// comes from when that is another target than the one restoring it (from.other): a restore
// across projects, instances or environments is said, never a surprise. It is no failure,
// and a snapshot of this target says nothing.
func saySnapshotSource(snap string, from restoreFrom) {
	if from.other {
		report.Info(from.said(filepath.Base(snap)))
	}
}

// restoreSays says what a restore says of snap before its question, or before anything stops:
// its source when that is another target (saySnapshotSource) and, unless the restore brings
// the snapshot's env back (withEnv), the keys of its env that differ (envDiffers). The one
// place both are said, by the look before the question or the restore's own script
// (remote.RestoreSaidEnv).
func restoreSays(cwd string, p snapshotPaths, snap string, withEnv, noCode bool) {
	from := readSnapshotSource(cwd, snap)
	saySnapshotSource(snap, from)
	if !withEnv {
		envDiffers(cwd, p, snap, noCode, from)
	}
}

// restoredTargetEnv is the devopsy-target.env of the release a full restore of snap makes,
// from the snapshot's own and the current release's (from), merged as mergeTargetEnv says.
// A snapshot of this same target keeps its own config lines as they were released, a local
// config's among them, which the snapshot's code does not hold (a release's pack leaves
// config.local.yaml out). One of another target (from.other) would give this one that
// target's values, an instance's entry or an environment's own, so its config lines are
// computed again, from the snapshot's config for the target restoring it, by what a release
// writes them with (remote.ConfigTarget, targetEnv), the snapshot's commit kept: a config
// that does not give that target fails with its own error (noPlaceInConfig says it).
func restoredTargetEnv(snap string, from restoreFrom) (string, error) {
	if !from.other {
		return mergeTargetEnv(from.snap, from.current), nil
	}
	t, err := remote.ConfigTarget(filepath.Join(snap, remote.CodeDir, cli.ProjectDirName), from.here.Instance, from.here.Environment)
	if err != nil {
		return "", err
	}
	return mergeTargetEnv(string(targetEnv(t, "", from.source.Commit)), from.current), nil
}

// noPlaceInConfig is a full restore's refusal when snap's config does not give the target
// restoring it, cwd's (err, the config's own error, whatever it is: no such environment, an
// instance it lacks or needs, a file that does not read; its words a detail and its fixes
// left out: they name an address to type, which is no way out of a restore). The target is
// named as the session typed it, else by its release's address, and the way out is the same
// snapshot's data alone.
func noPlaceInConfig(cwd, snap string, err error) error {
	id, hint := filepath.Base(snap), sessionHint(cwd)
	on := "this environment"
	if hint.Address != "" {
		on = "@" + hint.Address
	}
	return report.Refused(&report.Failure{Msg: "snapshot " + id + "'s config.yaml does not give the variables for " + on + ": nothing restored", Details: []string{report.Default().Words(err)},
		Remedies: []report.Remedy{report.Offer(report.Fix, "to restore the snapshot's data alone, under the current release:", hint.Releasing("--snapshots restore "+id+" --no-code"))}})
}

// formatUnknown is the refusal of a snapshot whose manifest gives a format this devopsy
// does not know (format, "" for none), a newer devopsy's: what names the snapshot ("snapshot
// <id>", or "the snapshot" for one an import has not landed yet), outcome is what the refusal
// leaves (nothing restored, nothing imported), and the way out is the server's upgrade, its
// admin's to run for a project user, who cannot write the binary.
func formatUnknown(what, format, outcome string) error {
	return report.Refused(&report.Failure{Msg: what + "'s format (" + cmp.Or(format, "none") + ") is unknown to this server's devopsy: " + outcome,
		Remedies: []report.Remedy{report.Offer(report.Fix, "upgrade this server's devopsy:", remote.ServerCommand(sessionServer(), "--upgrade")),
			report.Fix("without the deploy user's login, ask the server's admin to run it")}})
}

// snapshotMakeRelease makes the restore's release rel from snapshot
// snap's copy of its release: its code, its files but its logs, its
// devopsy-target.env for the target restoring it (restoredTargetEnv), read
// before anything is made,
// a record naming the snapshot, pending until the switch, and the
// snapshot's images bookmarked for it, which its images restore from.
func snapshotMakeRelease(cwd string, p snapshotPaths, snap, rel string) error {
	m, err := readManifest(snap)
	if err != nil {
		return fmt.Errorf("snapshot %s: %w", filepath.Base(snap), err)
	}
	if m.format != remote.SnapshotFormat {
		return formatUnknown("snapshot "+filepath.Base(snap), m.format, "nothing restored")
	}
	if _, err := filepath.EvalSymlinks(cwd); err != nil {
		return err
	}
	targetLines, err := restoredTargetEnv(snap, readSnapshotSource(cwd, snap))
	if err != nil {
		return noPlaceInConfig(cwd, snap, err)
	}
	if err := os.Mkdir(rel, 0o755); err != nil {
		return err
	}
	if out, err := exec.Command("cp", "-a", filepath.Join(snap, remote.CodeDir), filepath.Join(rel, remote.CodeDir)).CombinedOutput(); err != nil {
		return fmt.Errorf("copying the snapshot's code: %w %s", err, out)
	}
	files, _ := os.ReadDir(snap)
	for _, f := range files {
		// Only what the new release needs of the snapshot's: the rest (its
		// marks, an image history forced, the images file the activation
		// writes) is the old release's state, and an imported one anyone's.
		switch name := f.Name(); {
		case name == remote.TargetEnvFile:
			if err := os.WriteFile(filepath.Join(rel, name), []byte(targetLines), 0o644); err != nil {
				return err
			}
		case name == remote.RecordFile:
			var r remote.Record
			data, _ := os.ReadFile(filepath.Join(snap, name))
			_ = json.Unmarshal(data, &r)
			r.Time, r.By, r.Restore = time.Now().UTC().Format(time.RFC3339), cmp.Or(os.Getenv(remote.RestoreByEnv), r.By), filepath.Base(snap)
			if err := os.WriteFile(filepath.Join(rel, name), []byte(r.JSON()), 0o644); err != nil {
				return err
			}
		}
	}
	if err := os.WriteFile(filepath.Join(rel, remote.PendingFile), nil, 0o644); err != nil {
		return err
	}
	unlock, err := imagesShared(context.Background())
	if err != nil {
		return err
	}
	defer unlock()
	set, err := serverImages(cwd, composeName(cwd), errOut)
	if err != nil {
		return err
	}
	return set.BookmarkFrom(rel, snap)
}

// snapshotTar is one of a snapshot's tars: its file in data/, what it
// holds (an entry of mnt, a file or not, or a volume) and its name.
type snapshotTarFile struct {
	file, name string
	isFile     bool
	volume     string
}

func snapshotTars(m *manifest) []snapshotTarFile {
	var ts []snapshotTarFile
	for _, e := range m.entries {
		ts = append(ts, snapshotTarFile{file: "mnt." + e + ".tar.zst", name: e, isFile: slices.Contains(m.files, e)})
	}
	for _, k := range slices.Sorted(maps.Keys(m.volumes)) {
		ts = append(ts, snapshotTarFile{file: "volume." + k + ".tar.zst", name: k, volume: m.volumes[k]})
	}
	return ts
}

// fifoPrefix starts the name of the directory, among an environment's
// snapshots, of a FIFO unzstd reads (its pid after it): one a devopsy
// killed outright left goes with the leftovers.
const fifoPrefix = ".fifo."

// unzstd streams the tar file of snap's data/, decompressed in the util
// image, to r; wait ends it. Through a FIFO in a directory beside snap,
// which the container writes, never its stdout: Docker's stream ran at 8
// MB/s on a small DigitalOcean Droplet, where the same bytes through a
// pipe go at the decompression's speed (a restore's check of 1 GiB took
// 114 s, measured 2026-10-26). The reader holds a writer of its own
// (keep), so it never waits for the container to open the FIFO, and
// gives it up once the container is gone: then r ends (EOF), however
// the container ended, and wait says how.
func unzstd(ctx context.Context, snap, file string, c container) (r io.ReadCloser, wait func() error, err error) {
	// A container of that name is one a check killed outright left
	// (blocked opening the FIFO nobody reads): every check holds the
	// snapshot lock, so none runs beside this one.
	if err := removeNamed(c.name); err != nil {
		return nil, nil, err
	}
	dir := filepath.Join(filepath.Dir(snap), fifoPrefix+strconv.Itoa(os.Getpid()))
	if err := os.RemoveAll(dir); err != nil {
		return nil, nil, err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, nil, err
	}
	fifo := filepath.Join(dir, "tar")
	fail := func(err error) (io.ReadCloser, func() error, error) {
		_ = os.RemoveAll(dir)
		return nil, nil, err
	}
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		return fail(err)
	}
	keep, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		return fail(err)
	}
	f, err := os.Open(fifo)
	if err != nil {
		keep.Close()
		return fail(err)
	}
	args := append(append([]string{"run", "--rm"}, c.runArgs()...), "--network", "none", "-v", filepath.Join(snap, remote.SnapshotData)+":/s:ro", "-v", dir+":/o", remote.UtilImage,
		"sh", "-c", restoreStreamScript, "sh", file)
	trace(append([]string{"docker"}, args...))
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout, cmd.Stderr, cmd.Env = errOut, errOut, dockerEnv("docker", os.Environ())
	if err := cmd.Start(); err != nil {
		keep.Close()
		f.Close()
		return fail(err)
	}
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		keep.Close()
		if ctx.Err() != nil {
			// The client killed: the container may write on, and the
			// reader stops here.
			f.Close()
		}
		done <- err
	}()
	return f, func() error {
		err := <-done
		f.Close()
		_ = os.RemoveAll(dir)
		return err
	}, nil
}

// snapshotCheckTars reads and checks each of snap's tars whole, as an
// import checks its tar (tarEntriesIn: complete, no member written
// through a link or out of its entry, only files, directories and links;
// a symbolic link's target is the data's own, wherever it leads), each
// carrying its own
// entry or volume alone and of the kind the manifest says; and has the
// images its data services ran there (pulled by digest when gone).
func snapshotCheckTars(cwd string, p snapshotPaths, snap string, restore bool) (err error) {
	ctx, stop := interruptible()
	defer stop()
	defer func() {
		if err != nil && interrupted(ctx, err) == errInterrupted {
			err = fmt.Errorf("%w: %s", errInterrupted, map[bool]string{true: "nothing restored", false: "nothing imported"}[restore])
		}
	}()
	m, err := readManifest(snap)
	if err != nil {
		return err
	}
	if m.format != remote.SnapshotFormat {
		return formatUnknown("snapshot "+filepath.Base(snap), m.format, map[bool]string{true: "nothing restored", false: "nothing imported"}[restore])
	}
	if err := ensureUtilImage(ctx); err != nil {
		return err
	}
	// The bind sources below entries of the code that will run (cwd: the
	// current release for --no-code, the restored one for a full
	// restore): a link the snapshot puts at one, or above one, is one
	// Docker would follow on the host at the service's next start.
	projectDir, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		return err
	}
	// The entries it does not carry stay as they are, their links too:
	// none may make a bind source lead out of its entry, which the
	// restore's start would mount from the host (a --no-code restore runs
	// no mounts check: review).
	if restore {
		if err := cli.CheckLeavingBinds(services, restoredEntries(m, services), "the restore: nothing restored"); err != nil {
			return report.Refused(err)
		}
	}
	sizes, err := tarSizes(ctx, cwd, snap, m, "-check", services, restore)
	if err != nil {
		return err
	}
	// An import checks the tars alone: its images come at its restore,
	// pulled as its own listing names them (cut to the current release's
	// services and repositories at the import), and its space too, which
	// the look before a restore's question said already.
	if !restore || os.Getenv(remote.RestoreLookedEnv) != "" {
		return nil
	}
	// Its images are a release's: a full restore's fetch pulls its pulled
	// names as they are now and builds what is gone.
	restoreSpace(ctx, cwd, filepath.Base(snap), projectDir, services, sizes)
	return nil
}

// tarSizes reads each of snap's tars whole (in a container named for it with suffix), checks
// that it carries its own entry or volume alone, of the kind m says, and, given services, that
// no member is a link at their binds; and returns the size of each one's files. For an import
// (restore false), each tar is written again as checked.
func tarSizes(ctx context.Context, cwd, snap string, m *manifest, suffix string, services []cli.SyncService, restore bool) (map[snapshotTarFile]int64, error) {
	sizes := map[snapshotTarFile]int64{}
	for _, t := range snapshotTars(m) {
		r, wait, err := unzstd(ctx, snap, t.file, snapshotContainer(cwd, "-"+filepath.Base(snap)+suffix))
		if err != nil {
			return nil, err
		}
		// An import's tars came from elsewhere: each is written again as checked (copyTar),
		// which is what a restore extracts; a take's, made here by GNU tar, are checked alone.
		var es []tarEntry
		var copied func(bool) error
		if restore {
			es, err = tarEntriesIn(r)
		} else {
			es, copied, err = copyTar(ctx, r, filepath.Join(snap, remote.SnapshotData, t.file))
		}
		_, _ = io.Copy(io.Discard, r)
		// Docker's failure first: what the tar's check says then follows
		// from it (a container that never wrote reads as a cut tar). What the tar holds is
		// the check's refusal; Docker's failure, or a copy's write, a failure.
		werr := wait()
		if werr != nil {
			err = werr
		}
		switch {
		case err != nil:
		case len(es) != 1 || es[0].name != t.name:
			err = errors.New("it carries something else than " + t.name)
		case es[0].file != t.isFile:
			err = errors.New("it carries " + t.name + " as another kind than the manifest says")
		case !slices.Equal(es[0].forms, []string{t.name}):
			// A take names members plainly; the extraction matches by that
			// name alone (GNU tar takes ./storage/x only by ./storage).
			err = errors.New("it names " + t.name + "'s members otherwise than " + t.name + "/...")
		case t.volume == "" && services != nil:
			err = linkAtBind(es[0], services)
		}
		if werr == nil {
			err = report.Refused(err)
		}
		if copied != nil {
			if cerr := copied(err == nil); err == nil {
				err = cerr
			}
		}
		if err != nil {
			return nil, fmt.Errorf("snapshot %s's %s: %w: nothing %s", filepath.Base(snap), t.file, err, map[bool]string{true: "restored", false: "imported"}[restore])
		}
		sizes[t] = es[0].size
	}
	return sizes, nil
}

// envDiffers warns when snap's shared/.env differs from the environment's, or its
// shared/inherit.env in a key the release the restore runs takes from its parent (the loader
// reads no other: a full restore's, by the snapshot's config for the environment restoring
// it, from.here, whose release it makes; a --no-code one's, the current release), which a
// restore without --with-env keeps: data made under the snapshot's values (a database's
// password, inherited or its own) may not work with these. Its hint is the same restore with
// --with-env.
func envDiffers(cwd string, p snapshotPaths, snap string, noCode bool, from restoreFrom) {
	var files, keys []string
	for its, to := range map[string]string{"shared.env": ".env", "inherit.env": remote.InheritFile} {
		ks, differs := envKeysDiffer(filepath.Join(snap, remote.SnapshotData, its), filepath.Join(p.base, "shared", to))
		if differs && to == remote.InheritFile {
			var takes []string
			switch code := filepath.Join(snap, remote.CodeDir, cli.ProjectDirName); {
			case noCode:
				takes, _ = remote.ReleaseInherits(filepath.Join(p.base, "current", cli.ProjectDirName))
			case from.here.Environment != "":
				takes, _ = remote.Inherits(code, from.here.Environment)
			default:
				takes, _ = remote.ReleaseInherits(code)
			}
			ks = slices.DeleteFunc(ks, func(k string) bool { return !slices.Contains(takes, k) })
			differs = len(ks) > 0
		}
		if differs {
			files = append(files, "shared/"+to)
			keys = append(keys, ks...)
		}
	}
	if len(files) == 0 {
		return
	}
	sort.Strings(files)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	in := " in " + strings.Join(keys, ", ")
	if len(keys) == 0 {
		in = ""
	}
	what := "the snapshot's " + files[0] + " differs from the environment's" + in + ": kept as it is"
	if len(files) > 1 {
		what = "the snapshot's " + report.JoinAnd(files) + " differ from the environment's" + in + ": kept as they are"
	}
	// The same restore again, its env too (review: a --no-code
	// restore's hint was a full one when copied).
	again := "--snapshots restore " + filepath.Base(snap) + " --with-env"
	if noCode {
		again = "--snapshots restore " + filepath.Base(snap) + " --no-code --with-env"
	}
	report.Say(report.WarnLevel, what, []string{"data made under the snapshot's values (a database's password) may not work with these"},
		report.Offer(report.Hint, "--with-env brings it back too:", sessionHint(cwd).Releasing(again)))
}

// restoreLook says, before a restore's question, what decides whether it will work: where
// snap comes from and its shared/.env differing (restoreSays), and its data not fitting,
// measured against the code at cwd (the current release's: the restored one is not made yet).
// It changes nothing and refuses nothing: the restore checks everything again. It exits 0
// only when it looked at everything, which spares the restore saying any of it again
// (RestoreLookedEnv), and remote.RestoreLookSaidExit, saying nothing more, when it said the
// first two and could not look at the data: the restore then says those two no more
// (RestoreSaidEnv), and looks at the data itself.
func restoreLook(cwd string, p snapshotPaths, snap string, withEnv, noCode bool) int {
	restoreSays(cwd, p, snap, withEnv, noCode)
	ctx, stop := interruptible()
	defer stop()
	m, err := readManifest(snap)
	if err != nil || m.format != remote.SnapshotFormat || ensureUtilImage(ctx) != nil {
		return remote.RestoreLookSaidExit
	}
	projectDir, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		return remote.RestoreLookSaidExit
	}
	sizes, err := tarSizes(ctx, cwd, snap, m, "-look", nil, true)
	if err != nil || !restoreSpace(ctx, cwd, filepath.Base(snap), projectDir, services, sizes) {
		return remote.RestoreLookSaidExit
	}
	return 0
}

// restoreSpace warns, before anything stops, when what a restore of the
// snapshot id writes (sizes: each tar's files, sparse ones whole) may
// not fit where it goes: per filesystem, more than its free space plus
// what it replaces there (each entry's and volume's current use). A
// warning only (decided 2026-10-26: sparse files make the estimate
// high): a disk filled midway fails the restore after its first write,
// the services down and the environment marked. Measured as root in the
// util image (volumes are root's), only volumes that exist mounted
// (docker run would make a missing one); one it cannot measure says
// nothing, and false.
func restoreSpace(ctx context.Context, cwd, id, projectDir string, services []cli.SyncService, sizes map[snapshotTarFile]int64) bool {
	mnt, err := dataMnt(projectDir)
	if err != nil {
		return false
	}
	// Only what the restore writes: the entries and volumes the code's
	// services with data have.
	names, entries := map[string]string{}, map[string]bool{}
	for _, s := range services {
		if !s.HasData {
			continue
		}
		for _, v := range s.Volumes {
			names[v.Key] = v.Name
		}
		for _, d := range s.Dirs {
			entries[d] = true
		}
	}
	run := []string{"-v", mnt + ":/m:ro"}
	var paths []string
	need := map[string]int64{}
	for t, n := range sizes {
		if t.volume == "" && !entries[t.name] {
			continue
		}
		p := "/m/" + t.name
		if t.volume != "" {
			name := names[t.name]
			if name == "" {
				continue
			}
			ok, err := volumeExists(ctx, name)
			if err != nil {
				return false
			}
			if !ok {
				continue
			}
			run = append(run, "-v", name+":/v/"+t.name+":ro")
			p = "/v/" + t.name
		}
		paths = append(paths, p)
		need[p] = n
	}
	if len(paths) == 0 {
		return true
	}
	sort.Strings(paths)
	args := append(append(append(append([]string{"run", "--rm"}, snapshotContainer(cwd, "-"+id+"-space").runArgs()...), "--network", "none"), run...), append([]string{remote.UtilImage, "sh", "-c", spaceProbeScript, "sh"}, paths...)...)
	trace(append([]string{"docker"}, args...))
	out, err := exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		return false
	}
	free := map[string]int64{}
	have := map[string]int64{}
	want := map[string]int64{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 4 {
			return false
		}
		avail, err1 := strconv.ParseInt(f[2], 10, 64)
		used, err2 := strconv.ParseInt(f[3], 10, 64)
		if err1 != nil || err2 != nil {
			return false
		}
		free[f[1]] = avail * 1024
		have[f[1]] += used * 1024
		want[f[1]] += need[f[0]]
	}
	for _, fs := range slices.Sorted(maps.Keys(want)) {
		if room := free[fs] + have[fs]; want[fs] > room {
			report.Warn("snapshot "+id+"'s data may not fit on "+fs+": "+size(want[fs])+" to write, "+size(room)+" free with what it replaces (sparse files counted whole)", "a disk filled midway fails the restore after its first write: the services stay down and the environment marked until a restore completes")
		}
	}
	return true
}

// restoredEntries are the entries of mnt a restore of m writes under
// services' labels: the manifest's that a service with data mounts there
// (snapshotRestoreData), never one the manifest names alone (a label
// changed since the take, an imported manifest), which stays as it is.
func restoredEntries(m *manifest, services []cli.SyncService) []string {
	var out []string
	for _, e := range m.entries {
		if slices.ContainsFunc(services, func(s cli.SyncService) bool { return s.HasData && slices.Contains(s.Dirs, e) }) {
			out = append(out, e)
		}
	}
	return out
}

// linkAtBind refuses an entry e of a snapshot's or an import's tar that
// makes a bind source of services (or a directory above one) a symbolic
// link that leads out of the entry, walked through the tar's own links
// as the host would (tarLinks.walkMnt): a tar's links may lead anywhere
// (tarEntriesIn), and Docker resolves a bind source on the host, so
// storage/public -> / mounts the host's root into the service binding
// ./mnt/storage/public (review: the mounts check allows a bind below an
// entry nobody owns). A link that stays in its entry (storage/public ->
// v1) is fine (review: refusing every link there made such backups
// unrestorable).
func linkAtBind(e tarEntry, services []cli.SyncService) error {
	if e.tar == nil {
		return nil
	}
	for _, s := range services {
		for _, b := range s.Binds {
			rest, ok := strings.CutPrefix(b, e.name+"/")
			if !ok || !slices.ContainsFunc(e.links, func(l string) bool { return b == l || strings.HasPrefix(b, l+"/") }) {
				continue
			}
			hops := 0
			if _, err := e.tar.walkMnt(e.name, rest, &hops); err != nil {
				return fmt.Errorf("%w: %s bind-mounts mnt/%s, which the tar's links make a path that %w, which Docker would follow on the host", errOutside, s.Name, b, err)
			}
		}
	}
	return nil
}

// snapshotImported takes the snapshot an import extracted into tmp: one
// directory, a snapshot's id, of a format this devopsy knows, its tars
// whole; renamed into place under a new id (the server's), a manual
// snapshot of this environment's from then on, which it returns. What it
// refuses is marked so (report.Refused).
func snapshotImported(cwd string, p snapshotPaths, tmp string) (string, error) {
	ents, err := os.ReadDir(tmp)
	if err != nil {
		return "", err
	}
	if len(ents) != 1 || !ents[0].IsDir() || !remote.ReleaseIDFormat.MatchString(ents[0].Name()) {
		return "", report.Refused(errors.New("stdin is no snapshot (one directory named by its id): nothing imported"))
	}
	old := ents[0].Name()
	dir := filepath.Join(tmp, old)
	// Files and directories only, but in its code (a release's tree may
	// hold links, and a restore runs that code anyway): a link among its
	// own files had the import read and write another snapshot's
	// (manifest -> ../../<id>/manifest), and a FIFO would hang a read.
	if err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if rel == remote.CodeDir && !d.IsDir() {
			return fmt.Errorf("its %s is no directory", remote.CodeDir)
		}
		if strings.HasPrefix(rel, remote.CodeDir+string(filepath.Separator)) {
			return nil
		}
		if !d.IsDir() && !d.Type().IsRegular() {
			return fmt.Errorf("%s is no file or directory", rel)
		}
		return nil
	}); err != nil {
		return "", report.Refused(fmt.Errorf("the snapshot holds what a snapshot never does (%w): nothing imported", err))
	}
	m, err := readManifest(dir)
	if err != nil {
		return "", report.Refused(fmt.Errorf("the snapshot has no manifest (%w): nothing imported", err))
	}
	if m.format != remote.SnapshotFormat {
		return "", formatUnknown("the snapshot", m.format, "nothing imported")
	}
	if err := snapshotCheckTars(cwd, p, dir, false); err != nil {
		return "", err
	}
	// Its listing cut to the current release's services and their
	// repositories (FilterImported): the images it names are anyone's.
	if cur := remote.ReleaseFile(filepath.Join(cwd, cli.ProjectDirName), images.ListFile); cur == "" {
		return "", errors.New("the current release cannot be found: nothing imported")
	} else if err := images.FilterImported(dir, filepath.Dir(cur)); err != nil {
		return "", err
	}
	var ids []string
	if es, err := os.ReadDir(p.snaps); err == nil {
		for _, e := range es {
			ids = append(ids, e.Name())
		}
	}
	id := remote.NextReleaseID(time.Now(), ids)
	// The server's images and their set before anything lands: a wait for the lock that gives
	// up, or a set that does not read, leaves nothing imported, so the give-up is the
	// command's first act's (lockGaveUp).
	unlock, err := imagesShared(context.Background())
	if err != nil {
		return "", lockGaveUp(fmt.Errorf("%w: nothing imported", err))
	}
	defer unlock()
	set, err := serverImages(cwd, composeName(cwd), io.Discard)
	if err != nil {
		return "", fmt.Errorf("%w: nothing imported", err)
	}
	// Imported, it is a snapshot someone chose to bring, as a take is: a
	// release snapshot's release is not here, and pruning would take it for
	// one whose release went.
	// Marked imported: how it was copied says nothing of the takes here.
	mf := filepath.Join(dir, remote.SnapshotManifest)
	if err := os.WriteFile(mf, []byte(strings.Replace(fileText(mf), "\nkind\t"+m.kind+"\n", "\nkind\tmanual\n", 1)+"imported\t"+time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(dir, filepath.Join(p.snaps, id)); err != nil {
		return "", err
	}
	_ = os.RemoveAll(tmp)
	// Its listing as the snapshot's (BookmarkFrom): its ids cleared
	// (FilterImported), it tags nothing, and its images come back at its
	// restore, pulled by digest in each service's own repository or built
	// from its code.
	_ = set.BookmarkFrom(filepath.Join(p.snaps, id), filepath.Join(p.snaps, id))
	report.Say(report.InfoLevel, "imported snapshot "+old+" as "+id+" (taken "+m.taken+" in release "+m.release+")", nil, report.Offer(report.Hint, "to restore it:", sessionHint(cwd).Releasing("--snapshots restore "+id)))
	return id, nil
}

// snapshotCheckFit refuses a --no-code restore whose snapshot the current
// release's labels do not fit, naming each mismatch (devopsy would have
// to guess which service to stop, hold on the snapshot's image and give
// the files to): a data service of the snapshot gone or without data
// now, an entry or a volume it held that no service of that name mounts
// now, or one another service with data mounts now; and on a marked
// environment one that leaves a service with data of the current labels,
// or any of its entries and volumes, out (the run step would start it on
// its half-written data).
func snapshotCheckFit(cwd string, p snapshotPaths, snap string) error {
	m, err := readManifest(snap)
	if err != nil {
		return err
	}
	_, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		return err
	}
	var bad []string
	for _, ms := range m.services {
		cur, ok := cli.SyncFind(services, ms.name)
		if !ok || !cur.HasData {
			bad = append(bad, "the snapshot has data for "+ms.name+", which the current release has no service with data of")
			continue
		}
		for _, e := range ms.entries {
			if !slices.Contains(cur.Dirs, e) {
				bad = append(bad, ms.name+" held mnt/"+e+", which it no longer mounts")
			}
			for _, o := range services {
				if o.Name != ms.name && o.HasData && slices.Contains(o.Dirs, e) {
					bad = append(bad, "mnt/"+e+", "+ms.name+"'s in the snapshot, is "+o.Name+"'s now")
				}
			}
		}
		for _, k := range ms.volumes {
			if !slices.Contains(cli.VolumeKeys(cur.Volumes), k) {
				bad = append(bad, ms.name+" held the volume "+k+", which it no longer mounts")
			}
			for _, o := range services {
				if o.Name != ms.name && o.HasData && slices.Contains(cli.VolumeKeys(o.Volumes), k) {
					bad = append(bad, "the volume "+k+", "+ms.name+"'s in the snapshot, is "+o.Name+"'s now")
				}
			}
		}
	}
	if readMark(p.base) != nil {
		// All of each, as a sync clears a mark (copiesService): an entry
		// or a volume the snapshot lacks would keep the half-written data.
		for _, s := range services {
			if !s.HasData {
				continue
			}
			i := slices.IndexFunc(m.services, func(ms manifestService) bool { return ms.name == s.Name })
			if i < 0 {
				bad = append(bad, "the environment is marked, and the snapshot has no data for "+s.Name+", which would run on what is there")
				continue
			}
			for _, e := range s.Dirs {
				if !slices.Contains(m.services[i].entries, e) {
					bad = append(bad, "the environment is marked, and the snapshot has no mnt/"+e+" of "+s.Name+", which would stay as it is")
				}
			}
			for _, k := range cli.VolumeKeys(s.Volumes) {
				if !slices.Contains(m.services[i].volumes, k) {
					bad = append(bad, "the environment is marked, and the snapshot has no volume "+k+" of "+s.Name+", which would stay as it is")
				}
			}
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return report.Refused(&report.Failure{Msg: "snapshot " + filepath.Base(snap) + " does not fit the current release's labels: nothing restored", Details: bad,
		Remedies: []report.Remedy{report.Offer(report.Fix, "restore it whole, its code included:", sessionHint(cwd).Releasing("--snapshots restore "+filepath.Base(snap)))}})
}

// snapshotRestoreData writes snap's data into the environment, for the
// release rel being restored, as an import writes its tar: the current
// release's services with data and their dependents stopped (recorded),
// a restore mark right before the first write, each entry and volume
// emptied and extracted in its own util container, the data's history
// taken over from the snapshot's; then the
// mark goes (it covers every service with data the restored code runs),
// and so do its stop lines: the run step starts them.
func snapshotRestoreData(cwd string, p snapshotPaths, snap, rel string, noCode bool) int {
	signal.Ignore(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	ctx := context.Background()
	id := filepath.Base(snap)
	m, err := readManifest(snap)
	if err != nil {
		return failErr(err)
	}
	// What its snapshot of the data it replaces left stopped (release
	// snapshots on, its pre-restore pass in this same session, named by
	// remote.RestoreSnapshotEnv) stays down for its data step, never
	// started by the settle as a take's cut off; it becomes the restore's
	// at its mark, below, and a refusal before that leaves it to the
	// script's hook, which starts it again.
	own := os.Getenv(remote.RestoreSnapshotEnv)
	if rec, ok := readSyncRecord(cwd); own == "" || !ok || rec.snapID != own {
		if err := settleStops(cwd, p.base); err != nil {
			return failErr(err)
		}
	}
	projectDir, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		return failErr(err)
	}
	if err := endMarkedWriters(cwd, p.base, services); err != nil {
		return failErr(err)
	}
	mnt, err := dataMnt(projectDir)
	if err != nil {
		return failErr(fmt.Errorf("the project's mnt: %w", err))
	}
	// Every tar goes where the restored code's services with data have it,
	// a volume by the name compose gives its key there, never by what the
	// manifest says (an imported one is anyone's), all checked before
	// anything stops.
	restoredCode := filepath.Join(rel, remote.CodeDir)
	_, restored, err := cli.SyncServices(restoredCode, os.Environ())
	if err != nil {
		return failErr(fmt.Errorf("nothing restored, the restored code's labels cannot be read: %w", err))
	}
	entries, volumes := map[string]bool{}, map[string]cli.Volume{}
	for _, s := range restored {
		if s.HasData {
			for _, d := range s.Dirs {
				entries[d] = true
			}
			for _, v := range s.Volumes {
				volumes[v.Key] = v
			}
		}
	}
	owners, err := cli.MntOwners(restored)
	if err != nil {
		return failErr(fmt.Errorf("nothing restored, the restored code's labels cannot be read: %w", err))
	}
	tars := snapshotTars(m)
	for _, t := range tars {
		if _, ok := volumes[t.name]; t.volume != "" && !ok || t.volume == "" && !entries[t.name] {
			return fail(fmt.Sprintf("snapshot %s holds %s, which no service with data of the restored code has: nothing restored", id, map[bool]string{true: "the volume " + t.name, false: "mnt/" + t.name}[t.volume != ""]))
		}
		// As an import refuses: a mount point of another kind would fail
		// the extraction once the entry was emptied.
		if t.volume != "" {
			continue
		}
		if e := symlinkEntry(mnt, []string{t.name}); e != "" {
			return fail("mnt/" + e + " is a symlink: the restore would not reach what it points to: make it a directory, mounting that there: nothing restored")
		}
		if as, is, differs := entryKindDiffers(mnt, t.name, t.isFile); differs {
			return fail(fmt.Sprintf("snapshot %s holds mnt/%s as %s, and it is %s here: make it %s first: nothing restored", id, t.name, as, is, as))
		}
	}
	// On a marked environment the restore clears the mark, so it must write
	// all of the data a service with data has now, the current release's
	// and the restored one's, as a sync clears one (copiesService): an
	// entry or a volume there now that the snapshot lacks (absent at the
	// take) would keep what the cut copy left.
	if readMark(p.base) != nil {
		var bad []string
		for _, s := range append(slices.Clone(services), restored...) {
			if !s.HasData {
				continue
			}
			for _, d := range s.Dirs {
				if _, err := os.Lstat(filepath.Join(mnt, d)); err == nil && !slices.Contains(m.entries, d) && !slices.Contains(bad, "mnt/"+d) {
					bad = append(bad, "mnt/"+d)
				}
			}
			for _, v := range s.Volumes {
				if _, ok := m.volumes[v.Key]; ok || slices.Contains(bad, "volume "+v.Key) {
					continue
				}
				if there, err := volumeExists(ctx, v.Name); err != nil {
					return failErr(fmt.Errorf("%w: nothing restored", err))
				} else if there {
					bad = append(bad, "volume "+v.Key)
				}
			}
		}
		if len(bad) > 0 {
			return fail("the environment is marked, and snapshot " + id + " has no " + strings.Join(bad, ", ") + ", which would stay as the cut copy left it: nothing restored")
		}
	}
	// A volume it restores that Docker lacks is made first, before anything
	// stops, as the restored code's compose makes it (its options among
	// them), never the current release's, which may lack its service.
	for _, t := range tars {
		if t.volume == "" {
			continue
		}
		if err := ensureVolumes(ctx, restoredCode, composeName(cwd), []cli.Volume{volumes[t.name]}, restored); err != nil {
			return failErr(fmt.Errorf("%w: nothing restored", err))
		}
	}
	// Stopped: the current release's services with data, and any of its
	// services that mounts what the restore writes, a label or not.
	var names []string
	for _, s := range services {
		writes := slices.ContainsFunc(s.Dirs, func(d string) bool { return slices.Contains(m.entries, d) }) ||
			slices.ContainsFunc(s.Volumes, func(v cli.Volume) bool { _, ok := m.volumes[v.Key]; return ok })
		if s.HasData || writes {
			names = append(names, s.Name)
		}
	}
	set := cli.WithDependents(services, names, "restore")
	// The environment's own uids, which the restored data takes (extractEntry), read before
	// anything stops.
	idmap, err := ownMap(cwd)
	if err != nil {
		return failErr(fmt.Errorf("this environment's own uids, which its data takes: %w: nothing restored", err))
	}
	_, restore, err := stopSet(cwd, set, true)
	// Up to the mark, a failure starts again what was stopped.
	before := func(err error) int {
		if rerr := restore(); rerr != nil {
			report.Fail(rerr)
		}
		return failErr(fmt.Errorf("%w: nothing restored", err))
	}
	if err != nil {
		return before(err)
	}
	if err := markIncomplete(p.base, id, remote.IncompleteRestore, "it failed or was cut after its first write: its data may be partial", invocationOp(), false); err != nil {
		return before(err)
	}
	// From the mark on, the restore rule: whatever fails keeps the set
	// down under the mark, its ways out a restore again or another.
	stayDown := func(err error) int {
		return failErr(fmt.Errorf("%w: the services stay down", err), restoreRemedies(cwd, id)...)
	}
	// Its release snapshot's stopped set is the restore's once its mark is
	// there: a mark that cannot be written leaves the snapshot's lines, which
	// the script's hook starts; a conversion that fails after it leaves the
	// set down under the mark, as it should be.
	if rec, ok := readSyncRecord(cwd); own != "" && ok && rec.snapID == own {
		for _, name := range rec.snaps {
			if !slices.Contains(rec.stops, name) {
				rec.stops = append(rec.stops, name)
			}
		}
		rec.snaps, rec.snapID = nil, ""
		if err := rec.write(cwd); err != nil {
			return stayDown(err)
		}
	}
	cname := importContainer(cwd)
	for i, t := range tars {
		e := tarEntry{name: t.name, forms: []string{t.name}, file: t.isFile}
		if t.volume != "" {
			v := volumes[t.name]
			e.volume = &v
		}
		report.Info("restoring " + map[bool]string{true: "the volume ", false: "mnt/"}[t.volume != ""] + t.name)
		if err := extractEntry(ctx, restoredCode, mnt, filepath.Join(snap, remote.SnapshotData, t.file), e, cname.with(fmt.Sprintf("-extract-%d", i)), composeName(cwd), restored, idmap); err != nil {
			return stayDown(err)
		}
	}
	// What it extracted goes to its owner, as an import's does: the tar
	// carries the owners of when it was taken, or of another server.
	if err := ownMnt(ctx, mnt, ownedEntries(owners, m.entries), cname.with("-owners")); err != nil {
		return stayDown(err)
	}
	// By the restored code's labels, as its entries' owners: the release replaced may own what
	// the snapshot's does not.
	if err := ownProjectVolumes(ctx, restoredCode, cname.with("-owners")); err != nil {
		return stayDown(err)
	}
	if os.Getenv(remote.RestoreEnvEnv) != "" {
		for from, to := range map[string]string{"shared.env": ".env", "inherit.env": remote.InheritFile} {
			if src := filepath.Join(snap, remote.SnapshotData, from); fileExists(src) {
				if err := copyFile(src, filepath.Join(p.base, "shared", to+".restoring")); err != nil {
					return stayDown(err)
				}
				if err := os.Rename(filepath.Join(p.base, "shared", to+".restoring"), filepath.Join(p.base, "shared", to)); err != nil {
					return stayDown(err)
				}
				report.Info("shared/" + to + " restored from the snapshot")
			}
		}
	}
	// It lands under the variables it leaves (its labels read with the
	// snapshot's, --with-env, moved in place above): its history comes back
	// with it, a hold the restored data no longer needs goes (the held image
	// would upgrade it again), and one it needs is on the image the
	// snapshot's window ends on. --accept-image (remote.ImagesAcceptEnv,
	// a --no-code restore's) forces a service its check refused.
	imgs, err := copyImages(cwd)
	if err != nil {
		return stayDown(err)
	}
	if err := land(imgs, p.base, rel, snapshotLanding(imgs, snap)); err != nil {
		return stayDown(fmt.Errorf("the snapshot's data is in, but %w", err))
	}
	// The mark and the record stay until the run step has started the set
	// (restored): a shell killed before it leaves the set down, marked. The
	// script says the data restored, with its time.
	return 0
}

// snapshotLanding is what the snapshot at snap lands, its windows from its
// images file and the services its manifest holds something of.
func snapshotLanding(set *images.Set, snap string) images.Landing {
	data, _ := os.ReadFile(filepath.Join(snap, remote.SnapshotData, "images"))
	var services []string
	if m, err := readManifest(snap); err == nil {
		// Only what it holds: one with nothing at the take keeps its data
		// and its history.
		for _, svc := range m.services {
			if len(svc.entries)+len(svc.volumes) > 0 {
				services = append(services, svc.name)
			}
		}
	}
	return set.RestoreLanding(string(data), filepath.Base(snap), services)
}

// snapshotReceive extracts the tar on in (an exported snapshot) into dir
// with GNU tar, reading the same stream with archive/tar to its end: a
// stream cut at a member's boundary (a dropped session, a pipe that
// died, a truncated file) has no end-of-archive blocks, and GNU tar
// takes it for complete. Modes come as the tar has them (-p): the
// import's umask 077 would strip the code's, which a restore runs and
// bind-mounts into containers running as another user.
func snapshotReceive(in io.Reader, dir string) error {
	cmd := exec.Command("tar", "-xmpf", "-", "-C", dir)
	cmd.Stdout, cmd.Stderr = errOut, errOut
	w, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	// What tar stops reading past its end (the record's padding) is no
	// failure of the stream: tar's own exit says how it went.
	tw := &lenientWriter{w: w}
	r := &endReader{r: io.TeeReader(in, tw)}
	tr := tar.NewReader(r)
	var rerr error
	for {
		if _, err := tr.Next(); err == io.EOF {
			if r.atEOF {
				rerr = errNoTarEnd
			}
			break
		} else if err != nil {
			rerr = err
			break
		}
	}
	if rerr == nil {
		_, rerr = io.Copy(tw, in)
	}
	_ = w.Close()
	err = cmd.Wait()
	switch {
	case err != nil:
		err = fmt.Errorf("stdin is not a complete snapshot: tar: %w: nothing imported", err)
	case rerr != nil:
		err = fmt.Errorf("stdin is not a complete snapshot: %w: nothing imported", rerr)
	}
	// A stream that ends before its end-of-archive blocks, inside a member or at a member's
	// boundary, is its session's end (a Ctrl-C, a connection dropped, its guard's silence),
	// whatever tar made of it: nothing is stored, as for an import of data cut so.
	if err != nil && (errors.Is(rerr, errNoTarEnd) || errors.Is(rerr, io.ErrUnexpectedEOF)) {
		return sessionEnded{err}
	}
	return err
}

// lenientWriter passes writes on until one fails, then takes the rest
// without writing.
type lenientWriter struct {
	w   io.Writer
	err error
}

func (l *lenientWriter) Write(p []byte) (int, error) {
	if l.err == nil {
		_, l.err = l.w.Write(p)
	}
	return len(p), nil
}

// restoreRemedies are a restore mark's ways out, as commands that work
// copied (the environment's address).
func restoreRemedies(cwd, id string) []report.Remedy {
	return remote.RestoreFixes(sessionHint(cwd).Hint, id, projectVar(cwd, "DEVOPSY_PARENT") != "")
}

// snapshotRestored completes a restore once its run step went through:
// its mark (still its own) and the record's stop lines, every one (a
// restore run again after a cut one stopped nothing itself: the lines
// are the first one's, and the run step started them all); the record's
// other lines stay, for whatever settles next.
func snapshotRestored(cwd string, p snapshotPaths, snap string) error {
	id := filepath.Base(snap)
	if err := clearMark(p.base, func(m *remote.Incomplete) bool { return m.Code == remote.IncompleteRestore && m.From == id }); err != nil {
		return err
	}
	// What the restore stopped and its run step left down (a run step
	// need not up every service) is started, said, as a release
	// snapshot's set is. What it could not start stays in the record, for
	// whatever takes the lock next: nothing else would start it.
	if rec, ok := readSyncRecord(cwd); ok {
		if down := startLeftDown(cwd, rec.stops); len(down) > 0 {
			rec.stops = down
			if err := rec.write(cwd); err != nil {
				return err
			}
			report.Info("the restore of snapshot " + id + " is complete")
			return leftDown(p.base, down)
		}
	}
	// Every stop line started: what else the record holds stays (save).
	if rec, ok := readSyncRecord(cwd); ok {
		rec.stops, rec.own, rec.ownID = nil, nil, ""
		if err := rec.save(cwd); err != nil {
			return err
		}
	}
	report.Info("the restore of snapshot " + id + " is complete")
	return nil
}

// envKeysDiffer are the keys whose values differ between two .env files,
// sorted, read with compose's parser (never the values: a line of a
// value over several lines is no key). differs without keys is a file
// that does not parse.
func envKeysDiffer(a, b string) (keys []string, differs bool) {
	read := func(p string) ([]byte, map[string]string, bool) {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, map[string]string{}, true
		}
		m, err := dotenv.UnmarshalBytesWithLookup(data, nil)
		return data, m, err == nil
	}
	da, ma, oka := read(a)
	db, mb, okb := read(b)
	if !oka || !okb {
		return nil, !bytes.Equal(da, db)
	}
	for k, v := range ma {
		if w, ok := mb[k]; !ok || w != v {
			keys = append(keys, k)
		}
	}
	for k := range mb {
		if _, ok := ma[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys, len(keys) > 0
}
