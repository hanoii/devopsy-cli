package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// The server's facts, read on the server (--server-facts): its system, Docker, disks and
// containers, which --server-info, --server-setup, --status and --gc share.

// runServerFacts implements the hidden --server-facts on a server: its
// facts as one JSON document on stdout (remote.ServerInfo).
func runServerFacts() int {
	info, err := serverFacts()
	if err != nil {
		return failErr(err)
	}
	// Last, so only the way to the operator is between it and the
	// operator's clock.
	info.Time = time.Now().UnixNano()
	out, err := json.Marshal(info)
	if err != nil {
		return failErr(err)
	}
	fmt.Println(string(out))
	return 0
}

// serverFacts is this machine's facts as a server. It reads and tries,
// never changes anything but a file of its own it removes, and takes no
// lock.
func serverFacts() (remote.ServerInfo, error) {
	r, err := remote.ReleaseSettings()
	if err != nil {
		return remote.ServerInfo{}, err
	}
	info := remote.ServerInfo{
		Version: version,
		Root:    r.Root, Keep: r.Keep, MaxKeep: r.MaxKeep,
		SnapshotRoot: r.Snapshots.Root, SnapshotMaxKeep: r.Snapshots.MaxKeep, MirrorsOff: r.Snapshots.MirrorsOff(),
		Arch: runtime.GOARCH, CPUs: runtime.NumCPU(),
	}
	systemFacts(&info)
	h := setupHost{root: os.Getenv(remote.HostRootEnv)}
	var hd hostDocker
	if asProjectUser() {
		info.Docker.Door = true
	} else {
		var p setup.ProcFact
		p, info.ProcRefused = procHidingAt(h, groupOf)
		info.HidePID = p.HidePID
		hd = readHostDocker(h)
		info.Docker = hd.facts
		info.Docker.ClientProxies = clientProxies(dockerConfigDir())
	}
	// The images and the volumes, for what is left (leftFacts), each a listing of its own that
	// waits on nothing else.
	var lists dockerLists
	var listsRead sync.WaitGroup
	if !asProjectUser() && info.Docker.Error == "" {
		listsRead.Go(func() { lists.images, lists.imagesErr = imageRows("docker") })
		listsRead.Go(func() { lists.volumes, lists.volumesErr = hostVolumes("docker") })
	}
	// The firewall's chains read as root, for the setup's judgment and the door's listeners,
	// an install's even where the setup cannot be read; a project user's, whose server's setup
	// is its admin's and whose docker is the door, none of it nor of Docker but what the door
	// tells (projectUserFacts): the door would refuse Docker's reads and log each. The slowest
	// of the reads, a container's or a door's, so it runs beside the rest, which reads neither
	// info.Setup, info.Door nor info.ForAdmin until it is done.
	var rootReads sync.WaitGroup
	rootReads.Go(func() {
		read := ""
		if asProjectUser() {
			projectUserFacts(&info, askDoorFirewall)
		} else {
			// What the login cannot read of another deploy user, as root where the util image
			// is there already, else said unread.
			hr := h
			hr.rootRead = rootReadOther(h, false)
			if rd, err := readSetup(hr, hd); err == nil {
				info.Setup = &rd.facts
				if a := rd.facts.Activity; a != nil && activityLog().On() {
					a.DayErrors, a.DayWarnings = activityDay(h, time.Now())
				}
				read = readChains(rd.facts.Firewall, rd.docker, false)
			} else if kind, _ := firewallHere(h); kind != setup.NoFirewall {
				read = readChains(&setup.FirewallFact{Loaded: kind}, dockerHere(hd.facts), false)
			}
		}
		info.Door = doorFacts(read, !asProjectUser())
		if !asProjectUser() {
			if err := doorServes(); err != nil {
				info.DoorUnread = err.Error()
			}
		}
	})
	info.Disks = diskFacts(info.Root, info.Docker.RootDir, containerdRoot(info.Docker), info.SnapshotRoot, true)
	info.Missing = missingTools(toolsSaid)
	trees := doorTrees(info.Root)
	// The containers beside the environments: neither reads the other.
	var containersRead sync.WaitGroup
	containersRead.Go(func() {
		var err error
		if info.Containers, err = hostContainers("docker", releaseDirs(info.Root, trees)); err != nil {
			info.ContainersUnread = err.Error()
		}
	})
	for _, who := range trees {
		info.DoorProjects = append(info.DoorProjects, strings.TrimPrefix(who, "devopsy-"))
	}
	slices.Sort(info.DoorProjects)
	if info.Environments, err = environments(info.Root, trees, func(who, tree string) []remote.Environment {
		return treeEnvironments(who, tree, doorTreeWait)
	}, ownedByMe); err != nil {
		info.EnvironmentsUnread = err.Error()
	}
	containersRead.Wait()
	var d *remote.Door
	if asProjectUser() {
		// The claims are the deploy user's, in a directory closed to every other user.
		info.UIDs = askDoorClaims()
		ownView(&info, currentLogin().name)
	} else {
		info.UIDsDir, info.UIDs = uidFacts(info.Root)
		d, _ = remote.ServerDoor()
		listsRead.Wait()
		leftFacts(&info, r, d, trees, lists)
	}
	rootReads.Wait()
	if !asProjectUser() {
		leftDoorFacts(&info, d)
	}
	return info, nil
}

// ownView keeps of info, read as the project user user, what is its project's: the door
// releases nothing else for it, so another directory in its tree is none of its environments.
func ownView(info *remote.ServerInfo, user string) {
	info.ProjectUser = user
	project := door.ProjectOfUser(user)
	info.Environments = slices.DeleteFunc(info.Environments, func(e remote.Environment) bool {
		return !envPathIn(project, e.Path)
	})
	info.UIDs = slices.DeleteFunc(info.UIDs, func(c remote.UIDClaim) bool {
		o, err := uids.ParseOwner(c.Owner)
		return c.Bad == "" && err == nil && o.Project != project
	})
}

// releaseDirs are where a release's compose project works: the release root, by its path and
// its links resolved, and each project user's tree.
func releaseDirs(root string, trees map[string]string) []string {
	dirs := []string{root}
	if real, err := filepath.EvalSymlinks(root); err == nil && real != root {
		dirs = append(dirs, real)
	}
	return append(dirs, slices.Sorted(maps.Keys(trees))...)
}

// systemFacts fills the machine's facts from /etc and /proc; what is
// missing stays empty.
func systemFacts(info *remote.ServerInfo) {
	if data, err := os.ReadFile("/etc/os-release"); err == nil {
		info.OS = osRelease(string(data))
	}
	if data, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		info.Kernel = strings.TrimSpace(string(data))
	}
	cmaAreas := int64(0)
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		m := meminfo(string(data))
		info.MemTotal, info.MemAvailable, info.SwapTotal = m["MemTotal"], m["MemAvailable"], m["SwapTotal"]
		cmaAreas = m["CmaTotal"]
	}
	// Kexec HandOver's scratch is CMA pageblocks no CMA area counts
	// (init_cma_reserved_pageblock): in each zone's cma, not in
	// CmaTotal. /proc/pagetypeinfo would say it too, but it is root's.
	if data, err := os.ReadFile("/proc/zoneinfo"); err == nil {
		info.KHOScratch = max(0, zoneCMA(string(data))*int64(os.Getpagesize())-cmaAreas)
	}
	if data, err := os.ReadFile("/sys/kernel/kexec_crash_size"); err == nil {
		info.CrashKernel, _ = strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	}
	if data, err := os.ReadFile("/proc/loadavg"); err == nil {
		if f := strings.Fields(string(data)); len(f) >= 3 {
			info.Load = strings.Join(f[:3], " ")
		}
	}
	if data, err := os.ReadFile("/proc/uptime"); err == nil {
		if f := strings.Fields(string(data)); len(f) > 0 {
			info.Uptime, _ = strconv.ParseFloat(f[0], 64)
		}
	}
	info.RebootRequired, info.RebootPackages = rebootFlag("")
	if out, err := exec.Command("timedatectl", "show", "-p", "NTP", "-p", "NTPSynchronized").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
			switch k {
			case "NTP":
				info.NTPService = v
			case "NTPSynchronized":
				info.NTP = v
			}
		}
	}
	if data, err := os.ReadFile("/sys/module/apparmor/parameters/enabled"); err == nil {
		info.AppArmor = strings.TrimSpace(string(data)) == "Y"
	}
	// In sbin, which a deploy user's PATH lacks.
	for _, p := range []string{"/usr/sbin/apparmor_parser", "/sbin/apparmor_parser"} {
		if _, err := os.Stat(p); err == nil {
			info.AppArmorParser = true
		}
	}
}

// osRelease is os-release's PRETTY_NAME, else its NAME and VERSION.
func osRelease(data string) string {
	values := map[string]string{}
	for _, line := range strings.Split(data, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		if u, err := strconv.Unquote(v); err == nil {
			v = u
		} else {
			v = strings.Trim(v, `'"`)
		}
		values[k] = v
	}
	if values["PRETTY_NAME"] != "" {
		return values["PRETTY_NAME"]
	}
	return strings.TrimSpace(values["NAME"] + " " + values["VERSION"])
}

// meminfo is /proc/meminfo's values, in bytes.
func meminfo(data string) map[string]int64 {
	m := map[string]int64{}
	for _, line := range strings.Split(data, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		f := strings.Fields(v)
		if len(f) == 0 {
			continue
		}
		n, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			continue
		}
		if len(f) > 1 && f[1] == "kB" {
			n *= 1024
		}
		m[k] = n
	}
	return m
}

// zoneCMA is /proc/zoneinfo's cma pages, every zone's.
func zoneCMA(data string) int64 {
	var pages int64
	for _, line := range strings.Split(data, "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "cma" {
			n, _ := strconv.ParseInt(f[1], 10, 64)
			pages += n
		}
	}
	return pages
}

// hostDocker is the host's Docker as devopsy reads it once, for --server-info's facts and the
// setup's: docker info, its compose and buildx, and daemon.json as the file holds it
// (daemonErr why it could not be read; a missing file is none).
type hostDocker struct {
	facts     remote.DockerFacts
	daemon    []byte
	daemonErr error
}

// readHostDocker asks Docker of itself (dockerFacts), and reads the daemon's configuration
// file, its log-opts as --server-info shows them.
func readHostDocker(h setupHost) hostDocker {
	hd := hostDocker{facts: dockerFacts()}
	hd.daemon, hd.daemonErr = readDaemonFile(h)
	if hd.daemonErr == nil {
		var conf struct {
			LogOpts map[string]string `json:"log-opts"`
		}
		if len(bytes.TrimSpace(hd.daemon)) == 0 || json.Unmarshal(hd.daemon, &conf) == nil {
			hd.facts.LogOptsKnown, hd.facts.LogOpts = true, conf.LogOpts
		}
	}
	return hd
}

// readDaemonFile is the host's daemon.json, nil with no error when there is none.
func readDaemonFile(h setupHost) ([]byte, error) {
	data, err := os.ReadFile(h.path(setup.DaemonFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// containerdRoot is where d's images and layers are when it uses the
// containerd image store, the system containerd's root, not Docker's;
// else empty.
func containerdRoot(d remote.DockerFacts) string {
	if d.Containerd {
		return "/var/lib/containerd"
	}
	return ""
}

// dockerFacts is what Docker answers of itself, as every check of it reads it (dockerAnswers):
// docker info, and its compose's and buildx's versions, "" for a plugin that does not answer,
// the three asked at once.
func dockerFacts() remote.DockerFacts {
	var d remote.DockerFacts
	var compose, buildx string
	var wg sync.WaitGroup
	wg.Go(func() { d = dockerInfo() })
	wg.Go(func() {
		if out, err := exec.Command("docker", "compose", "version", "--short").Output(); err == nil {
			compose = strings.TrimSpace(string(out))
		}
	})
	wg.Go(func() {
		if out, err := exec.Command("docker", "buildx", "version").Output(); err == nil {
			buildx = versionOf(string(out))
		}
	})
	wg.Wait()
	d.Compose, d.Buildx = compose, buildx
	return d
}

// dockerInfo is what docker info says, alone.
func dockerInfo() remote.DockerFacts { return dockerInfoWith(context.Background(), "docker") }

// dockerInfoWith is dockerInfo through docker, within ctx.
func dockerInfoWith(ctx context.Context, docker string) remote.DockerFacts {
	var d remote.DockerFacts
	out, err := exec.CommandContext(ctx, docker, "info", "--format", "{{json .}}").Output()
	if err != nil {
		d.Error = "docker info: " + cmdError(err)
	} else if err := parseDockerInfo(out, &d); err != nil {
		d.Error = "docker info: " + err.Error()
	}
	return d
}

// parseDockerInfo reads docker info's JSON into d.
func parseDockerInfo(out []byte, d *remote.DockerFacts) error {
	var info struct {
		ServerVersion   string
		Driver          string
		DriverStatus    [][2]string
		DockerRootDir   string
		SecurityOptions []string
		CgroupVersion   string
		LoggingDriver   string
		HTTPProxy       string `json:"HttpProxy"`
		HTTPSProxy      string `json:"HttpsProxy"`
		ServerErrors    []string
		Name            string
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return err
	}
	if len(info.ServerErrors) > 0 {
		return errors.New(strings.Join(info.ServerErrors, "; "))
	}
	running, err := setup.InfoVisible(out)
	if err != nil {
		return err
	}
	d.Version, d.Driver, d.RootDir, d.LogDriver, d.Name, d.Running = info.ServerVersion, info.Driver, info.DockerRootDir, info.LoggingDriver, info.Name, running
	if info.CgroupVersion != "" {
		d.Cgroup = "v" + info.CgroupVersion
	}
	for _, s := range info.DriverStatus {
		if s[0] == "driver-type" && s[1] == containerdStore {
			d.Containerd = true
		}
	}
	// name=seccomp,profile=builtin: the name alone.
	for _, o := range info.SecurityOptions {
		name, _, _ := strings.Cut(o, ",")
		d.Security = append(d.Security, strings.TrimPrefix(name, "name="))
	}
	d.Proxy = cmp.Or(info.HTTPSProxy, info.HTTPProxy)
	return nil
}

// dockerConfigDir is where the Docker client of this user reads its config.json: DOCKER_CONFIG,
// else ~/.docker.
func dockerConfigDir() string {
	if d := os.Getenv("DOCKER_CONFIG"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".docker")
}

// clientProxies are the proxies config.json in dir gives the containers its client creates,
// those naming one, by the daemon they are for; none when the file is missing or unreadable,
// which gives containers none either.
func clientProxies(dir string) []remote.ClientProxy {
	file := filepath.Join(dir, "config.json")
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	var c struct {
		Proxies map[string]struct {
			HTTPProxy  string `json:"httpProxy"`
			HTTPSProxy string `json:"httpsProxy"`
			AllProxy   string `json:"allProxy"`
			NoProxy    string `json:"noProxy"`
		} `json:"proxies"`
	}
	if json.Unmarshal(data, &c) != nil {
		return nil
	}
	var ps []remote.ClientProxy
	for _, k := range sortedKeysOf(c.Proxies) {
		p := c.Proxies[k]
		if proxy := cmp.Or(p.HTTPSProxy, p.HTTPProxy, p.AllProxy); proxy != "" {
			ps = append(ps, remote.ClientProxy{For: k, File: file, Proxy: proxy, NoProxy: p.NoProxy})
		}
	}
	return ps
}

// loopbackProxied is what of localhost, 127.0.0.1 and ::1 a noProxy list leaves to the proxy, as
// curl and libcurl match it: each entry trimmed, its case and a leading dot ignored, * naming
// every host, a range naming its addresses. Go never proxies them; curl does unless named.
func loopbackProxied(noProxy string) []string {
	var left []string
	for _, h := range []string{"localhost", "127.0.0.1", "::1"} {
		named := false
		for _, e := range strings.Split(noProxy, ",") {
			e = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(e)), ".")
			if _, n, err := net.ParseCIDR(e); err == nil {
				named = named || n.Contains(net.ParseIP(h))
				continue
			}
			named = named || e == "*" || e == h || strings.Trim(e, "[]") == h
		}
		if !named {
			left = append(left, h)
		}
	}
	return left
}

// cmdError is a command's error with what it said on stderr.
func cmdError(err error) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(bytes.TrimSpace(ee.Stderr)) > 0 {
		return strings.TrimSpace(string(ee.Stderr))
	}
	return err.Error()
}

// diskFacts is the filesystems of the release root, Docker's data,
// containerd's (empty: not its image store), the snapshot root and /,
// one per device, each path where it is: the
// nearest existing directory above it, for a root not made yet. reflink
// tries a clone in the release root (a file made and removed there).
func diskFacts(root, docker, containerd, snapshots string, reflink bool) []remote.Disk {
	var disks []remote.Disk
	var devs []uint64
	add := func(what, path string) {
		if path == "" {
			return
		}
		at := path
		var fi os.FileInfo
		var err error
		for {
			if fi, err = os.Stat(at); err == nil || at == "/" || at == "." {
				break
			}
			at = filepath.Dir(at)
		}
		label := what + "=" + path
		if err != nil {
			disks = append(disks, remote.Disk{Paths: []string{label}, Error: err.Error()})
			devs = append(devs, ^uint64(0))
			return
		}
		dev := deviceOf(fi)
		if i := slices.Index(devs, dev); i >= 0 {
			disks[i].Paths = append(disks[i].Paths, label)
			return
		}
		d := remote.Disk{Paths: []string{label}, Mount: mountPoint(at, dev)}
		if d.Type, d.Size, d.Free, d.Used, err = statDisk(at); err != nil {
			d.Error = err.Error()
		}
		disks = append(disks, d)
		devs = append(devs, dev)
	}
	add("releases", root)
	if reflink && len(disks) > 0 && disks[0].Error == "" {
		disks[0].Reflinks = tryReflink(root)
	}
	add("docker", docker)
	add("containerd", containerd)
	add("snapshots", snapshots)
	add("/", "/")
	return disks
}

// mountPoint is where the filesystem of dev, which path is on, is
// mounted: the highest directory above path, its links resolved, still
// on dev, "" when one on the way does not read.
func mountPoint(path string, dev uint64) string {
	at, err := filepath.EvalSymlinks(path)
	if err == nil {
		at, err = filepath.Abs(at)
	}
	if err != nil {
		return ""
	}
	for at != "/" {
		up := filepath.Dir(at)
		fi, err := os.Stat(up)
		if err != nil {
			return ""
		}
		if uint64(fi.Sys().(*syscall.Stat_t).Dev) != dev {
			return at
		}
		at = up
	}
	return at
}

// tryReflink tries a clone in dir: yes, no, or empty when it could not
// tell (no file could be made there, a system without clones).
func tryReflink(dir string) string {
	src, err := os.CreateTemp(dir, ".devopsy-reflink.*")
	if err != nil {
		return ""
	}
	defer os.Remove(src.Name())
	defer src.Close()
	if _, err := src.WriteString("devopsy\n"); err != nil {
		return ""
	}
	dst, err := os.CreateTemp(dir, ".devopsy-reflink.*")
	if err != nil {
		return ""
	}
	defer os.Remove(dst.Name())
	defer dst.Close()
	err = cloneFile(int(dst.Fd()), int(src.Fd()))
	switch {
	case err == nil:
		return "yes"
	case errors.Is(err, syscall.EOPNOTSUPP), errors.Is(err, syscall.EXDEV), errors.Is(err, syscall.EINVAL), errors.Is(err, syscall.ENOTTY):
		return "no"
	}
	return ""
}

// hostContainers is every container, any state, with its compose
// project and service, state and health, its role and exports, its image
// and when it exited, as docker (its command) lists them, each released
// when compose worked under one of dirs: the one inspect of every
// container --server-info makes. A list docker failed to give is an
// error, with what it gave: unknown, never none.
func hostContainers(docker string, dirs []string) ([]remote.HostContainer, error) {
	out, err := exec.Command(docker, "ps", "-aq", "--no-trunc").Output()
	if err != nil {
		return nil, dockerFailed("docker ps", err)
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil, nil
	}
	out, err = inspectAll(docker, ids, "inspect", "--format", "{{.State.Status}} {{.State.ExitCode}} {{if .State.Health}}{{.State.Health.Status}}{{else}}-{{end}} {{.Image}} {{json .State.FinishedAt}} {{json .Config.Labels}}")
	return parseHostContainers(out, dirs), err
}

// inspectAll is docker (its command) run with args, an inspect, and every one of ids after
// them, its output: one gone since its listing (a run --rm, a util container) fails it, which
// printed every other all the same, and is none (onlyGone); any other failure is an error,
// with what it printed.
func inspectAll(docker string, ids []string, args ...string) ([]byte, error) {
	return inspectAllWith(context.Background(), docker, ids, args...)
}

// inspectAllWith is inspectAll ended with ctx.
func inspectAllWith(ctx context.Context, docker string, ids []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, docker, slices.Concat(args, ids)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil && !onlyGone(stderr.String()) {
		what := "docker " + strings.Join(args[:slices.Index(args, "inspect")+1], " ")
		// Docker's own words, else its exit.
		if said := strings.TrimSpace(stderr.String()); said != "" {
			return out, errors.New(what + ": " + said)
		}
		return out, fmt.Errorf("%s: %w", what, err)
	}
	return out, nil
}

// onlyGone says whether docker's stderr says only of objects not there: "No such container"
// (the daemon), "No such object" (the CLI).
func onlyGone(stderr string) bool {
	for _, line := range strings.Split(strings.TrimSpace(stderr), "\n") {
		if !strings.Contains(strings.ToLower(line), "no such ") {
			return false
		}
	}
	return true
}

// dockerFailed is the error of what, a docker command run for its output, with its stderr.
func dockerFailed(what string, err error) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(bytes.TrimSpace(ee.Stderr)) > 0 {
		return errors.New(what + ": " + string(bytes.TrimSpace(ee.Stderr)))
	}
	return fmt.Errorf("%s: %w", what, err)
}

// parseHostContainers reads lines of "<state> <exit code> <health or ->
// <image id> <finish time as JSON> <labels as JSON>": a container whose
// compose working directory is under one of dirs is a release's
// (Released).
func parseHostContainers(out []byte, dirs []string) []remote.HostContainer {
	var cs []remote.HostContainer
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		f := strings.SplitN(sc.Text(), " ", 6)
		if len(f) < 6 {
			continue
		}
		var labels map[string]string
		if json.Unmarshal([]byte(f[5]), &labels) != nil {
			continue
		}
		c := remote.HostContainer{State: f[0], Project: labels["com.docker.compose.project"], Service: labels["com.docker.compose.service"],
			OneOff: labels["com.docker.compose.oneoff"] == "True", Image: f[3]}
		_ = json.Unmarshal([]byte(f[4]), &c.Finished)
		if wd := labels["com.docker.compose.project.working_dir"]; wd != "" {
			c.Released = slices.ContainsFunc(dirs, func(d string) bool { return within(wd, d) })
		}
		c.ExitCode, _ = strconv.Atoi(f[1])
		if f[2] != "-" {
			c.Health = f[2]
		}
		for k, v := range labels {
			if k == cli.RoleLabel || strings.HasPrefix(k, cli.ExportPrefix) {
				if c.Labels == nil {
					c.Labels = map[string]string{}
				}
				c.Labels[k] = v
			}
		}
		cs = append(cs, c)
	}
	return cs
}

// activityDay counts the lines of the day before now that are errors and warnings by their
// syslog copy (activity.Troubles), read as --activity reads them; none where the log does not
// read, which the log's own facts say, and a file left unread left out.
func activityDay(h setupHost, now time.Time) (errs, warns int) {
	r, err := activity.ReadAll(h.path(activity.Path), h.path(activity.ProjectsDir), now.Add(-24*time.Hour))
	if err != nil {
		return 0, 0
	}
	return activity.Troubles(r.Entries)
}
