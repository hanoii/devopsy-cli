package main

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// --export and --import: one service's data, the way its devopsy.data
// copy label says (custom through the data capability's export and
// import, volumes as a tar of its entries of mnt), without a target or in a
// target's current release (ExportScript, ImportScript run the same code there),
// with what devopsy.data.stop says stopped meanwhile (cli.DataStops).

// dataService finds name among services, with data a copy carries: a
// service without any, or whose copy is none, has nothing to move.
func dataService(services []cli.SyncService, name string) (cli.SyncService, error) {
	s, ok := cli.SyncFind(services, name)
	switch {
	case !ok:
		var names []string
		for _, s := range services {
			if s.Copies() {
				names = append(names, s.Name)
			}
		}
		msg := "no service " + name + " in the project"
		if len(names) > 0 {
			msg += " (with data a copy carries: " + report.Names(names).String() + ")"
		}
		return s, report.Refused(errors.New(msg))
	case !s.HasData:
		return s, report.Refused(fmt.Errorf("%s has no data: label it %s=true (its entries of mnt are copied; %s=%s for the data capability's scripts)", name, cli.DataLabel, cli.DataCopyLabel, cli.CopyCustom))
	case !s.Copies():
		return s, report.Refused(fmt.Errorf("%s has data no copy carries (%s=%s): %s and %s leave it out", name, cli.DataCopyLabel, cli.CopyNone, cli.ExportFlag, cli.ImportFlag))
	}
	return s, nil
}

// gateBeforeStop is the start gate (checkStartBinds) of the code at judged
// for what of set runs at cwd, before a flow stops it to start it again:
// nothing when none of it runs, which it neither stops nor starts
// (review: a read of the data was refused for a start that never came).
func gateBeforeStop(cwd, judged string, set []cli.Stopped) error {
	up, err := upServices(cwd)
	if err != nil || len(intersect(cli.StoppedNames(set), up)) == 0 {
		return nil
	}
	return gateRefusal(checkStartBinds(judged))
}

// gateRefusal is the start gate's failure (checkStartBinds) before anything stops, a refusal:
// never past a stop, where the restarts that check (startWaiting) fail.
func gateRefusal(err error) error {
	if err == nil {
		return nil
	}
	return report.Refused(err)
}

// stopSet stops what of set runs, in one docker compose stop, so Compose
// orders it (dependents first), saying what and why, and returns what it
// stopped and what brings those back (started, then waited for until
// healthy). With record (on a target), each gets a stop line in the
// record (syncState) before anything stops, and the restore puts the
// record back as it was: a devopsy killed after the stop leaves the
// record, which the next complete import, --resolved or sync restores.
func stopSet(cwd string, set []cli.Stopped, record bool) (stopped []string, restore func() error, err error) {
	return stopSetFor(cwd, set, record, "")
}

// stopSetFor is stopSet, recording each as a snapshot's line (snapshot
// <id> <name>) with snapshot: what a take killed outright leaves for the
// next settle to start (settleStops), inside a release's activation too,
// which keeps its own stop lines down.
func stopSetFor(cwd string, set []cli.Stopped, record bool, snapshot string) (stopped []string, restore func() error, err error) {
	restore = func() error { return nil }
	if len(set) == 0 {
		return nil, restore, nil
	}
	up, err := upServices(cwd)
	if err != nil {
		return nil, restore, err
	}
	stopped = intersect(cli.StoppedNames(set), up)
	if len(stopped) == 0 {
		return nil, restore, nil
	}
	prior, _ := readSyncRecord(cwd)
	lines := func(rec *syncRecord) *[]string {
		if snapshot != "" {
			rec.snapID = snapshot
			return &rec.snaps
		}
		return &rec.stops
	}
	if record {
		rec := prior
		rec.stops, rec.snaps = slices.Clone(prior.stops), slices.Clone(prior.snaps)
		l := lines(&rec)
		for _, name := range stopped {
			if !slices.Contains(*l, name) {
				*l = append(*l, name)
			}
		}
		if err := rec.write(cwd); err != nil {
			return nil, restore, err
		}
	}
	// A stop that fails may have stopped them all the same (Ctrl-C
	// reaching compose while the daemon carries it out): restored either
	// way.
	restore = func() error {
		report.Info("starting " + report.Names(stopped).String())
		if err := (starts{start: stopped}).startWaiting(cwd); err != nil {
			return err
		}
		if record {
			rec, _ := readSyncRecord(cwd)
			before := prior.stops
			if snapshot != "" {
				before = prior.snaps
			}
			l := lines(&rec)
			*l = slices.DeleteFunc(*l, func(s string) bool {
				return slices.Contains(stopped, s) && !slices.Contains(before, s)
			})
			return rec.save(cwd)
		}
		return nil
	}
	report.Info(cli.StoppingLine(set, stopped))
	if err := compose(cwd, errOut, append([]string{"stop"}, stopped...)...); err != nil {
		return stopped, restore, stopFailed(stopped, err)
	}
	return stopped, restore, nil
}

// stopFailed is err, a stop of names that failed, named as the line before it said that stop
// ("stopping app"), whichever of devopsy's stops it was.
func stopFailed(names []string, err error) error {
	return fmt.Errorf("stopping %s: %w", report.Names(names).String(), err)
}

// dependentNotices names the running services that depend on name and
// carry no stop label, left running while it is imported.
func dependentNotices(cwd string, services []cli.SyncService, imported []string, set []cli.Stopped) {
	deps := cli.UnlabeledDependents(services, imported, set)
	if len(deps) == 0 {
		return
	}
	up, err := upServices(cwd)
	if err != nil {
		return
	}
	for _, d := range deps {
		if slices.Contains(up, d.Name) {
			report.Warn(cli.DependentNotice(d))
		}
	}
}

// restartAlwaysNotice names the services kept down that Docker starts
// again by itself when its daemon starts (restart: always), on data
// nothing should run on.
func restartAlwaysNotice(services []cli.SyncService, down []string) {
	for _, name := range down {
		if s, ok := cli.SyncFind(services, name); ok && s.Restart == "always" {
			report.Warn(name+" has restart: always: Docker starts it again when its daemon starts (a reboot), on the data as it is", "restart: unless-stopped keeps it down until devopsy starts it")
		}
	}
}

// symlinkEntry is the first of entries of mnt that is a symlink: tar
// carries only the link, and the util image mounts mnt alone, so what
// it points to is out of reach.
func symlinkEntry(mnt string, entries []string) string {
	for _, e := range entries {
		if fi, err := os.Lstat(filepath.Join(mnt, e)); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return e
		}
	}
	return ""
}

// entryKindDiffers says whether mnt's entry is of another kind than what a
// tar or a snapshot brings, file or directory, naming each: a mount point
// of another kind would fail the extraction once the entry was emptied.
func entryKindDiffers(mnt, name string, file bool) (as, is string, differs bool) {
	p := filepath.Join(mnt, name)
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() != file {
		return "", "", false
	}
	// A project user's empty directory the door made as Docker would, not knowing: the
	// door replaces it (readyEntry). That user could not, where anyone else can rmdir.
	if file && !reachesDocker() {
		if entries, err := os.ReadDir(p); err == nil && len(entries) == 0 {
			return "", "", false
		}
	}
	as, is = "a directory", "a file"
	if file {
		as, is = is, as
	}
	return as, is, true
}

// ownedEntries are the owners of entries, those that have one.
func ownedEntries(owners map[string]string, entries []string) map[string]string {
	owned := map[string]string{}
	for _, e := range entries {
		if o := owners[e]; o != "" {
			owned[e] = o
		}
	}
	return owned
}

// dataMnt is the project's mnt, its link resolved (on servers it is
// shared/mnt): what the util image mounts.
func dataMnt(projectDir string) (string, error) {
	mnt := filepath.Join(projectDir, "mnt")
	if err := os.MkdirAll(mnt, 0o755); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(mnt)
}

// dockerRunIO is dockerRun with stdin and stdout of its own (stdout nil
// is errOut): docker run args as the container c, removed when ctx ends,
// since killing the docker client alone leaves its container running.
func dockerRunIO(ctx context.Context, c container, stdin io.Reader, stdout io.Writer, args ...string) error {
	name := c.name
	full := append(append([]string{"run", "--rm"}, c.runArgs()...), args...)
	trace(append([]string{"docker"}, full...))
	cmd := exec.CommandContext(ctx, "docker", full...)
	ran := dockerSaying(cmd, "docker", os.Environ())
	cmd.Stdin, cmd.Stdout = stdin, stdout
	if stdout == nil {
		cmd.Stdout = errOut
	}
	// The client first: one stuck writing to a dead session's full pipe
	// keeps dockerd from finishing the attach, and rm -f waits on it
	// (seen: an export's container "removing" for minutes, the
	// services it stopped down meanwhile).
	cmd.Cancel = func() error {
		err := cmd.Process.Kill()
		rm, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = exec.CommandContext(rm, "docker", "rm", "-f", name).Run()
		return err
	}
	cmd.WaitDelay = 5 * time.Second
	return ran(cmd.Run())
}

// localServices are the local project's services as compose resolves
// them, every profile's as a copy writes them, for ExportData to tell a
// pulled data service from a built one.
func localServices(cwd string) ([]images.Service, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	cmd := exec.Command(self, "--", "--profile", "*", "config", "--format", "json")
	cmd.Dir, cmd.Stdout, cmd.Stderr, cmd.Env = cwd, &out, errOut, proofEnv(os.Environ())
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("compose config: %w", err)
	}
	return images.ParseComposeConfig(out.Bytes(), false)
}

// exportHeader writes an export's record as the tar's first header, a
// pax global one (images.ExportKey), which tar itself skips: GNU tar's
// members follow, and the whole stays one archive any tar reads.
func exportHeader(w io.Writer, record string) error {
	tw := tar.NewWriter(w)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{images.ExportKey: record}}); err != nil {
		return err
	}
	return tw.Flush()
}

// tarRecord is the export's record in the tar at spool: its first
// header's, when that is a pax global one; "" otherwise.
func tarRecord(spool string) string {
	f, err := os.Open(spool)
	if err != nil {
		return ""
	}
	defer f.Close()
	h, err := tar.NewReader(f).Next()
	if err != nil || h.Typeflag != tar.TypeXGlobalHeader {
		return ""
	}
	return h.PAXRecords[images.ExportKey]
}

// composeName is the compose project at cwd: COMPOSE_PROJECT_NAME, which
// devopsy sets on a server, else what devopsy computes there.
func composeName(cwd string) string {
	if n := os.Getenv("COMPOSE_PROJECT_NAME"); n != "" {
		return n
	}
	return cmp.Or(projectVar(cwd, "COMPOSE_PROJECT_NAME"), "local")
}

// sessionHint is how a hint said on a server names the environment at cwd and the
// command the operator ran: the session's (remote.SessionFrom) when it is on that
// environment, else the release's DEVOPSY_TARGET for both forms of the address, else none
// (remote.Session.In). It only ever names a command in a hint: nothing decides or acts by it.
func sessionHint(cwd string) remote.Session {
	dir, _ := cli.FindProjectDir(cwd)
	return remote.SessionIn(dir, os.Getenv)
}

// addressCommands gives each devopsy command that rs, a project's own remedies (its status
// capability's, its commands' through --say), offer with no address (devopsy gc) the one a
// hint said at cwd names: the address typed in the session, else the release's (sessionHint).
// Such a command is copied on the operator's machine, where devopsy gc alone runs the
// checkout's. It stays as written with no address known, or when it takes none
// (cli.AddressScope). The session and the project are read only for a command that lacks an
// address: devopsy's own scripts name theirs, so their --say never waits on a disk here.
func addressCommands(cwd string, rs []report.Remedy) {
	for _, r := range rs {
		for i, c := range r.Cmds {
			args, ok := strings.CutPrefix(c, "devopsy ")
			words := strings.Fields(args)
			if !ok || len(words) == 0 || strings.HasPrefix(words[0], "@") {
				continue
			}
			projectDir, _ := cli.FindProjectDir(cwd)
			h := remote.SessionIn(projectDir, os.Getenv)
			switch scope := cli.AddressScope(projectDir, words[0]); {
			case scope == cli.Local:
			case scope == cli.Server:
				if server := cmp.Or(h.Server, h.Address); server != "" {
					r.Cmds[i] = remote.ServerCommand(server, args).Line
				}
			case h.Address == "":
			case releasing(words):
				r.Cmds[i] = h.Releasing(args).Line
			default:
				r.Cmds[i] = h.On(args).Line
			}
		}
	}
}

// releasing says whether words, a command's after devopsy, release, roll back, sync or
// restore: what a hint names by remote.Session.Hint, since an alias without source: cannot
// release.
func releasing(words []string) bool {
	return slices.Contains(releaseFlags, words[0]) || words[0] == "--sync" || words[0] == "--reset" ||
		len(words) > 1 && words[0] == "--snapshots" && words[1] == "restore"
}

// projectVar is key in the environment devopsy computes for the project
// at cwd, "" when unset.
func projectVar(cwd, key string) string {
	if plan, err := cli.Build(cwd, []string{"--", "ps"}, os.Environ()); err == nil {
		for _, kv := range plan.Env {
			if v, ok := strings.CutPrefix(kv, key+"="); ok {
				return v
			}
		}
	}
	return ""
}
