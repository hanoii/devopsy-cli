package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// writersWait is how long endWriters waits for the imports it signalled
// before killing them: an import's devopsy's grace (importGrace).
var writersWait = importGrace

// endWriters ends whatever the sync's record (remote.SyncTakenFile, in
// the child's directory base) names that may still write into the
// child, before anything is decided on its data: the holder's partial,
// settle. A write runs on past its sync when its devopsy is killed
// outright, or inside a container, which never gets the signal: an
// import's load through docker exec, a one-off run --rm, devopsy's own
// rsync. So, in order: the recorded imports' devopsy (SIGTERM, only a
// process still a devopsy import), the sync's own containers (by their
// labels: this environment's, remote.SyncTask of its id), the imported
// services and
// those depending on them (services, cli.WithDependents; stopped: the
// only way to end what docker exec started in them; one running before
// the sync is recorded, so the next completing sync starts it, and a
// dependent stopped here is) and their one-off containers (removed);
// then the imports are waited for, and killed after writersWait. Without
// services (labels it could not read) only the imported ones stop, said.
func endWriters(cwd, base string, services []cli.SyncService) error {
	data, err := os.ReadFile(filepath.Join(base, remote.SyncTakenFile))
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	first := strings.Fields(lines[0])
	var pids []int
	var imported []string
	was := map[string]string{}
	for _, l := range lines[1:] {
		f := strings.Fields(l)
		if len(f) != 5 || f[0] != "writer" || f[1] != "import" {
			continue
		}
		if pid, err := strconv.Atoi(f[3]); err == nil {
			pids = append(pids, pid)
		}
		if !slices.Contains(imported, f[2]) {
			imported = append(imported, f[2])
		}
		was[f[2]] = f[4]
	}
	// What depends on an imported service stops with it.
	stopping := imported
	if len(imported) > 0 && services == nil {
		imports := report.Names(imported)
		report.Warn("the project's labels could not be read: stopping only " + imports.String() + ", not what depends on " + imports.Pick("it", "them"))
	} else if len(imported) > 0 {
		stopping = cli.StoppedNames(cli.WithDependents(services, imported, "imported"))
	}
	var errs []error
	imports := importsEnding(base)
	var signalled []int
	for _, pid := range pids {
		if isSyncImport(pid, base) {
			report.Info(fmt.Sprintf("ending the import that may still write (pid %d)", pid))
			signalled = append(signalled, pid)
		}
	}
	imports.term(signalled)
	if len(first) == 2 {
		if err := removeLeft(composeName(cwd), remote.SyncTask(first[1])); err != nil {
			errs = append(errs, err)
		}
	}
	if len(stopping) > 0 {
		var out bytes.Buffer
		if err := compose(cwd, &out, append([]string{"ps", "--all", "--format", "json"}, stopping...)...); err != nil {
			errs = append(errs, fmt.Errorf("docker compose ps: %w", err))
		} else if entries, err := parsePS(out.Bytes()); err != nil {
			errs = append(errs, fmt.Errorf("docker compose ps: %w", err))
		} else {
			var stop, oneOffs []string
			for _, e := range entries {
				switch {
				case !slices.Contains(stopping, e.Service):
				case e.oneOff():
					if slices.Contains(imported, e.Service) {
						oneOffs = append(oneOffs, e.Name)
					}
				case e.State == "running" || e.State == "restarting":
					if !slices.Contains(stop, e.Service) {
						stop = append(stop, e.Service)
					}
				}
			}
			if len(oneOffs) > 0 {
				report.Info("removing " + strings.Join(oneOffs, " ") + ": an import may still write through it")
				if err := dockerRm(oneOffs); err != nil {
					errs = append(errs, err)
				}
			}
			if len(stop) > 0 {
				stopping := report.Names(stop)
				report.Say(report.InfoLevel, "stopping "+stopping.String()+": an import may still be writing", []string{"a sync that completes starts " + stopping.Pick("it", "them") + " again"})
				// What depends on an imported service was running when
				// stopped here: recorded.
				for _, s := range stop {
					if !slices.Contains(imported, s) {
						was[s] = "running"
					}
				}
				if err := stopRecording(cwd, stop, was); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	// Waited for from here: the stops above may take their time.
	imports.rest(pids)
	if len(errs) > 0 {
		return fmt.Errorf("ending the sync's writers: %w", errors.Join(errs...))
	}
	return nil
}

// stopRecording stops services, recording them first (recordStops, unless
// was is nil): a stop can fail partway with some stopped, and what the record
// leaves out no completing copy starts again.
func stopRecording(cwd string, stop []string, was map[string]string) error {
	var errs []error
	if was != nil {
		if err := recordStops(cwd, stop, was); err != nil {
			errs = append(errs, err)
		}
	}
	if err := compose(cwd, errOut, append([]string{"stop"}, stop...)...); err != nil {
		errs = append(errs, fmt.Errorf("docker compose stop: %w", err))
	}
	return errors.Join(errs...)
}

// recordStops adds to the sync's record (syncState) the services it
// stopped that ran before the sync (was), so a completing sync starts
// them; a service the import brought up stays down, as it was.
func recordStops(cwd string, stopped []string, was map[string]string) error {
	rec, _ := readSyncRecord(cwd)
	for _, s := range stopped {
		if was[s] == "running" && !slices.Contains(rec.stops, s) {
			rec.stops = append(rec.stops, s)
		}
	}
	return rec.write(cwd)
}

// isSyncImport reports whether pid is still a devopsy sync import
// (--sync-services import) into the environment at base, by its working
// directory (devopsy never changes it): a pid recorded long ago may be
// another process's now, another environment's import after a reboot
// included. Linux's /proc only: elsewhere nothing is signalled.
func isSyncImport(pid int, base string) bool {
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return false
	}
	args := strings.Split(string(cmdline), "\x00")
	if !slices.Contains(args, "--sync-services") || !slices.Contains(args, "import") {
		return false
	}
	dir, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
	if err != nil {
		return false
	}
	if b, err := filepath.EvalSymlinks(base); err == nil {
		base = b
	}
	return dir == base || strings.HasPrefix(dir, base+string(filepath.Separator))
}

// importsEnding is how endWriters ends the sync imports into base (isSyncImport), each a
// process, killed after writersWait.
func importsEnding(base string) ending {
	return ending{grace: writersWait, alive: func(pid int) bool { return isSyncImport(pid, base) }, killed: func(pid int) {
		report.Warn(fmt.Sprintf("the import (pid %d) did not end: killing it", pid))
	}}
}

// container is one of devopsy's own containers (its util image's): its
// name (none: Docker's), unique while it runs, and its labels
// (remote.ContainerLabels), which every cleanup finds it by: env, the
// compose name of the environment whose data it works on, and task,
// what it does.
type container struct{ name, env, task string }

// newContainer is one of devopsy's own containers doing task for the environment env (its
// compose name), named devopsy-<word>-<env>-<part>, part what makes it unique while it runs
// (devopsy's pid, a sync's id, with what it does); none when part is "", Docker's then. The
// name carries the environment its label does: the door takes a name only of its project's
// own environments (door.Policy.OwnContainerName), so no project user takes the name
// another's next container needs.
func newContainer(word, env, part, task string) container {
	c := container{env: env, task: task}
	if part != "" {
		c.name = "devopsy-" + word + "-" + env + "-" + part
	}
	return c
}

// with is c named name+suffix: one of several of a step's.
func (c container) with(suffix string) container {
	c.name += suffix
	return c
}

// runArgs are docker run's options naming and labelling c.
func (c container) runArgs() []string {
	var args []string
	if c.name != "" {
		args = []string{"--name", c.name}
	}
	return append(args, remote.ContainerLabels(c.env, c.task)...)
}

// removeLeft removes the containers of devopsy's that the environment
// env (its compose name) has doing task, every task when "": what a
// devopsy killed outright left, by their labels. The one way any cleanup
// finds them: a guarantee is a filter value (a holder's sync id, never
// another's; one environment's, never another's).
func removeLeft(env, task string) error {
	filters := []string{"label=" + remote.EnvLabel + "=" + env}
	if task != "" {
		filters = append(filters, "label="+remote.TaskLabel+"="+task)
	}
	return removeContainers(filters...)
}

// removeNamed removes the container of that very name, if any: one a
// devopsy killed outright whose pid (or snapshot) this one's name
// repeats left, which docker run would refuse the name for.
func removeNamed(name string) error {
	return removeContainers("name=^/?" + regexp.QuoteMeta(name) + "$")
}

// removeContainers removes every container matching all of docker ps's
// filters.
func removeContainers(filters ...string) error {
	var ps []string
	for _, f := range filters {
		ps = append(ps, "--filter", f)
	}
	out, err := exec.Command("docker", append([]string{"ps", "-aq"}, ps...)...).Output()
	if err != nil {
		return fmt.Errorf("docker ps: %w", err)
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil
	}
	report.Info("removing devopsy's containers " + strings.Join(ids, ", ") + ", which may still write")
	err = dockerRm(ids)
	// Docker refuses a removal already under way (a cancelled push
	// removing its own rsync container): gone within seconds all the
	// same, it is no failure.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for err != nil && ctx.Err() == nil {
		out, lerr := exec.CommandContext(ctx, "docker", append([]string{"ps", "-aq"}, ps...)...).Output()
		if lerr == nil && !slices.ContainsFunc(strings.Fields(string(out)), func(id string) bool { return slices.Contains(ids, id) }) {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return err
}

// dockerRm removes containers, bounded: a hung Docker never holds the
// lock for good.
func dockerRm(names []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", append([]string{"rm", "-f"}, names...)...).CombinedOutput(); err != nil {
		return fmt.Errorf("docker rm -f %s: %w: %s", strings.Join(names, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// importContainer is the container, named after devopsy's pid, an mnt
// --import (or a restore) of the project at cwd writes through:
// -extract-<n> for the extracting ones (extractEntries), -owners-<n> for
// the owners' after them (ownMnt), one per entry; remote.TaskImport, so
// the next lock-taker removes what a killed devopsy left
// (removeLeft(..., remote.TaskImport)), never another environment's.
func importContainer(cwd string) container {
	return newContainer("import", composeName(cwd), strconv.Itoa(os.Getpid()), remote.TaskImport)
}

// endImport ends an import into name that failed or was cut, which may
// still write (a docker exec never gets the cut, a killed devopsy's
// container extracts on): name's one-off containers and the project's
// import containers (remote.TaskImport) go, and name and what
// depends on it (cli.WithDependents) are stopped where they run, never
// started again: the data may be partial. With record (on a target) what
// it stops is recorded (syncState), name only when wasRunning (it ran
// before the import: a service down on purpose stays so). It returns
// what it stopped.
func endImport(cwd, name string, services []cli.SyncService, record, wasRunning bool) ([]string, error) {
	var errs []error
	closure := cli.StoppedNames(cli.WithDependents(services, []string{name}, "imported"))
	if !slices.Contains(closure, name) {
		closure = append([]string{name}, closure...)
	}
	if err := removeLeft(composeName(cwd), remote.TaskImport); err != nil {
		errs = append(errs, err)
	}
	var stop []string
	var out bytes.Buffer
	if err := compose(cwd, &out, append([]string{"ps", "--all", "--format", "json"}, closure...)...); err != nil {
		errs = append(errs, fmt.Errorf("docker compose ps: %w", err))
	} else if entries, err := parsePS(out.Bytes()); err != nil {
		errs = append(errs, fmt.Errorf("docker compose ps: %w", err))
	} else {
		var oneOffs []string
		for _, e := range entries {
			switch {
			case !slices.Contains(closure, e.Service):
			case e.oneOff():
				if e.Service == name {
					oneOffs = append(oneOffs, e.Name)
				}
			case e.State == "running" || e.State == "restarting":
				if !slices.Contains(stop, e.Service) {
					stop = append(stop, e.Service)
				}
			}
		}
		if len(oneOffs) > 0 {
			report.Info("removing " + strings.Join(oneOffs, " ") + ": the import may still write through it")
			if err := dockerRm(oneOffs); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if len(stop) > 0 {
		report.Info("stopping " + report.Names(stop).String() + ": the import may still write, and its data may be partial")
		var was map[string]string
		if record {
			was = map[string]string{}
			for _, s := range stop {
				if s != name || wasRunning {
					was[s] = "running"
				}
			}
		}
		if err := stopRecording(cwd, stop, was); err != nil {
			errs = append(errs, err)
		}
	}
	return stop, errors.Join(errs...)
}

// endMarkedWriters ends what a killed import or restore left writing, by
// the kind of the mark at base; a sync's mark has its own (endWriters).
func endMarkedWriters(cwd, base string, services []cli.SyncService) error {
	switch m := readMark(base); {
	case m.IsImport():
		return endLeftoverImport(cwd, base, services, m.From)
	case m.IsRestore():
		return removeLeft(composeName(cwd), remote.TaskImport)
	}
	return nil
}

// endLeftoverImport ends what an import of name a killed devopsy left may
// still write, before anything else under the release lock (a retry of
// it, --resolved, a sync's prepare): the hook's process group the record
// names (its writer lines, SIGTERM, only while /proc shows the data
// capability's import there, then SIGKILL after writersWait), then
// endImport, recording what it stops. A reboot ended it all already.
func endLeftoverImport(cwd, base string, services []cli.SyncService, name string) error {
	rec, _ := readSyncRecord(cwd)
	compose := composeName(cwd)
	var alive []int
	for _, pgid := range rec.writers {
		if isDataImport(pgid, compose) {
			report.Info(fmt.Sprintf("ending the import of %s a devopsy killed outright left (process group %d)", name, pgid))
			alive = append(alive, pgid)
		}
	}
	leftover := ending{group: true, grace: writersWait, alive: func(p int) bool { return isDataImport(p, compose) }, killed: func(p int) {
		report.Warn(fmt.Sprintf("the import (process group %d) did not end: killing it", p))
	}}
	leftover.term(alive)
	leftover.rest(alive)
	if len(alive) > 0 {
		goNote(base, activity.KindWriterEnded, func(l *activity.Line) { l.Service = name })
	}
	if len(rec.writers) > 0 {
		if err := recordWriter(cwd, 0, false, false); err != nil {
			return err
		}
	}
	// What it brought up for itself was down before: it stays down.
	_, err := endImport(cwd, name, services, true, !rec.writerDown)
	return err
}

// isDataImport reports whether pid is still the data capability's import
// (the hook's script, or the devopsy about to exec it) of the compose
// project compose, by the environment it started with (a hook may change
// its directory): a pid recorded long ago may be another process's now,
// another environment's import after a reboot included. Linux's /proc
// only.
func isDataImport(pid int, compose string) bool {
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return false
	}
	environ, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil || !slices.Contains(strings.Split(string(environ), "\x00"), "COMPOSE_PROJECT_NAME="+compose) {
		return false
	}
	args := strings.Split(string(cmdline), "\x00")
	hook := "capabilities/" + cli.DataCapability + "/import"
	return slices.ContainsFunc(args, func(a string) bool { return strings.HasSuffix(a, hook) }) ||
		slices.Contains(args, "--capability") && slices.Contains(args, cli.DataCapability) && slices.Contains(args, "import")
}

// recordWriter adds the import hook's process group (pgid, add) to the
// record (syncState), down when its service was not running before the
// import, or with add false removes every writer line: the next
// lock-taker ends a hook a killed devopsy left by it, and starts the
// service again later only if it ran.
func recordWriter(cwd string, pgid int, add, down bool) error {
	rec, _ := readSyncRecord(cwd)
	if add {
		rec.writers = append(rec.writers, pgid)
		rec.writerDown = down
	} else {
		rec.writers, rec.writerDown = nil, false
	}
	return rec.write(cwd)
}
