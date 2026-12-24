package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"strconv"
	"syscall"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/howto"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/testfile"
	"github.com/hanoii/devopsy-cli/internal/uids"

	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// The facts read on a server: os-release, /proc/meminfo, docker info,
// the containers' inspect lines.
func TestServerFactsParsers(t *testing.T) {
	t.Parallel()
	if got := osRelease("NAME=\"Debian GNU/Linux\"\nPRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\n"); got != "Debian GNU/Linux 13 (trixie)" {
		t.Errorf("os-release: %q", got)
	}
	if got := osRelease("NAME='Alpine Linux'\nVERSION=3.22\n"); got != "Alpine Linux 3.22" {
		t.Errorf("os-release without PRETTY_NAME: %q", got)
	}
	m := meminfo("MemTotal:        8000000 kB\nMemAvailable:    2000000 kB\nSwapTotal:             0 kB\nHugePages_Total:       0\n")
	if m["MemTotal"] != 8000000*1024 || m["MemAvailable"] != 2000000*1024 || m["SwapTotal"] != 0 || m["HugePages_Total"] != 0 {
		t.Errorf("meminfo: %v", m)
	}
	// Every zone's cma, never nr_free_cma's.
	if got := zoneCMA("Node 0, zone      DMA\n        managed  3840\n        cma      0\n      nr_free_cma  12\nNode 0, zone   Normal\n        managed  480000\n        cma      320512\n      nr_free_cma  300000\n"); got != 320512 {
		t.Errorf("zoneinfo: %d", got)
	}
	var d remote.DockerFacts
	if err := parseDockerInfo([]byte(`{"ServerVersion":"29.9.1","Driver":"overlayfs","DriverStatus":[["driver-type","io.containerd.snapshotter.v1"]],"DockerRootDir":"/var/lib/docker","SecurityOptions":["name=apparmor","name=seccomp,profile=builtin","name=cgroupns"],"CgroupVersion":"2","LoggingDriver":"json-file","HttpsProxy":"http://proxy:3128"}`), &d); err != nil {
		t.Fatal(err)
	}
	if d.Version != "29.9.1" || !d.Containerd || d.RootDir != "/var/lib/docker" || !slices.Equal(d.Security, []string{"apparmor", "seccomp", "cgroupns"}) || d.Cgroup != "v2" || d.LogDriver != "json-file" || d.Proxy != "http://proxy:3128" {
		t.Errorf("  docker     info: %+v", d)
	}
	d = remote.DockerFacts{}
	if err := parseDockerInfo([]byte(`{"Driver":"overlay2","DriverStatus":[["Backing Filesystem","xfs"]]}`), &d); err != nil || d.Containerd {
		t.Errorf("classic store: %+v %v", d, err)
	}
	if err := parseDockerInfo([]byte(`{"ServerErrors":["Cannot connect to the Docker daemon"]}`), &d); err == nil || !strings.Contains(err.Error(), "Cannot connect") {
		t.Errorf("daemon down: %v", err)
	}
	// /proc's hidepid, as /proc/mounts prints it: the kernel's names since 5.8 and its numbers
	// before, none printed for off; the last mount on /proc counts, never one below it (Docker
	// mounts /proc/sys and others), and no proc mount there is unknown.
	const mounts = "sysfs /sys sysfs rw,nosuid,nodev,noexec,relatime 0 0\n%s\nproc /proc/sys proc ro,nosuid,nodev,noexec,relatime 0 0\n"
	for line, want := range map[string]string{
		"proc /proc proc rw,nosuid,nodev,noexec,relatime,gid=990,hidepid=invisible 0 0": "invisible",
		"proc /proc proc rw,nosuid,nodev,noexec,relatime,hidepid=2,gid=990 0 0":         "2",
		"proc /proc proc rw,relatime,gid=990,hidepid=ptraceable 0 0":                    "ptraceable",
		"proc /proc proc rw,relatime,gid=990,hidepid=noaccess 0 0":                      "noaccess",
		"proc /proc proc rw,relatime,hidepid=1 0 0":                                     "1",
		"proc /proc proc rw,nosuid,nodev,noexec,relatime 0 0":                           "off",
		"proc /proc proc rw,hidepid=invisible 0 0\nproc /proc proc rw,relatime 0 0":     "off",
		"proc /proc proc rw,relatime 0 0\nproc /proc proc rw,hidepid=invisible 0 0":     "invisible",
		"tmpfs /proc tmpfs rw 0 0":                                                      "",
		"proc /var/lib/x/proc proc rw,hidepid=off 0 0":                                  "",
		"/dev/sda1 / ext4 rw,relatime,errors=remount-ro 0 0":                            "",
	} {
		if got := procHidePID(fmt.Sprintf(mounts, line)); got != want {
			t.Errorf("hidepid of %q: %q, want %q", line, got, want)
		}
	}
	for hidepid, hidden := range map[string]bool{"invisible": true, "2": true, "ptraceable": true, "4": true, "noaccess": true, "1": true, "off": false, "0": false} {
		if processesHidden(hidepid) != hidden || processesShown(hidepid) == hidden {
			t.Errorf("hidepid=%s: hidden %v, shown %v", hidepid, processesHidden(hidepid), processesShown(hidepid))
		}
	}
	// Another system, with no /proc (macOS): unknown, never said.
	if p, refused := procHidingAt(setupHost{root: t.TempDir()}, nil); p.HidePID != "" || refused != nil || processesShown(p.HidePID) {
		t.Errorf("no mounts file: %+v, %v", p, refused)
	}
	cs := parseHostContainers([]byte("running 0 healthy sha256:t1 \"0001-01-01T00:00:00Z\" {\"com.docker.compose.project\":\"traefik-prod\",\"com.docker.compose.service\":\"traefik\",\"devopsy.role\":\"proxy\",\"devopsy.export.BASE_DOMAIN\":\"vm1.example.com\",\"traefik.http.routers.x.rule\":\"Host(`a`, `b`)\"}\nexited 1 - sha256:t2 \"2026-01-01T00:00:00Z\" null\nexited 2 - sha256:t2 \"2026-01-01T00:00:00Z\" {\"com.docker.compose.project\":\"shop-prod\",\"com.docker.compose.service\":\"app\",\"com.docker.compose.oneoff\":\"True\"}\n"), nil)
	if len(cs) != 3 || cs[0].Project != "traefik-prod" || cs[0].Service != "traefik" || cs[0].Health != "healthy" || len(cs[0].Labels) != 2 || cs[0].Labels["devopsy.role"] != "proxy" || cs[0].OneOff ||
		cs[1].State != "exited" || cs[1].Health != "" || cs[1].ExitCode != 1 || !cs[2].OneOff ||
		cs[0].Image != "sha256:t1" || !cs[0].Finished.IsZero() || cs[2].Image != "sha256:t2" || !cs[2].Finished.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("containers: %+v", cs)
	}
}

// The containers are what docker lists, a container gone since its ps aside: a list docker
// failed to give is unknown, never none, so --server-info says it rather than show no role
// and no container.
func TestHostContainers(t *testing.T) {
	t.Parallel()
	line := `running 0 - sha256:t1 "0001-01-01T00:00:00Z" {"com.docker.compose.project":"shop-prod","com.docker.compose.service":"app"}`
	for name, c := range map[string]struct {
		docker string
		want   int
		err    string
	}{
		"listed":     {"case $1 in ps) echo c1 ;; inspect) echo '" + line + "' ;; esac", 1, ""},
		"none":       {"case $1 in ps) ;; inspect) exit 9 ;; esac", 0, ""},
		"gone since": {"case $1 in ps) echo c1; echo gone ;; inspect) echo '" + line + "'; echo 'Error response from daemon: No such container: gone' >&2; exit 1 ;; esac", 1, ""},
		"ps fails":   {"case $1 in ps) echo 'Cannot connect to the Docker daemon' >&2; exit 1 ;; esac", 0, "Cannot connect to the Docker daemon"},
		"inspect fails": {"case $1 in ps) echo c1; echo c2 ;; inspect) echo '" + line + "'; echo 'Error response from daemon: No such container: c2' >&2; echo 'error during connect: EOF' >&2; exit 1 ;; esac",
			1, "error during connect: EOF"},
	} {
		docker := filepath.Join(t.TempDir(), "docker")
		write(t, docker, "#!/bin/sh\n"+c.docker+"\n", 0o755)
		cs, err := hostContainers(docker, nil)
		if len(cs) != c.want || (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: %+v, %v", name, cs, err)
		}
	}
}

// What --server-info prints of the facts, and what it warns about: a
// healthy server says nothing; each problem is one warning with its fix.
// clientProxies reads the proxies config.json gives containers, those naming one, by the
// daemon they are for, a login in one masked, and none from a file that is missing or not JSON.
func TestClientProxies(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if ps := clientProxies(dir); ps != nil {
		t.Errorf("no config.json: %+v", ps)
	}
	file := filepath.Join(dir, "config.json")
	if err := os.WriteFile(file, []byte(`{"auths":{"registry.example.com":{"auth":"eA=="}},"proxies":{
		"tcp://docker.example.com:2376":{"httpProxy":"http://other.example.com:8080"},
		"default":{"httpProxy":"http://proxy.example.com:8080","httpsProxy":"http://alice:s3cret@proxy.example.com:3128","noProxy":"localhost"},
		"tcp://none.example.com:2376":{"noProxy":"localhost"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	want := []remote.ClientProxy{
		{For: "default", File: file, Proxy: "http://***@proxy.example.com:3128", NoProxy: "localhost"},
		{For: "tcp://docker.example.com:2376", File: file, Proxy: "http://other.example.com:8080"},
	}
	if ps := clientProxies(dir); !slices.Equal(ps, want) {
		t.Errorf("proxies: %+v, want %+v", ps, want)
	}
	if err := os.WriteFile(file, []byte(`not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if ps := clientProxies(dir); ps != nil {
		t.Errorf("not JSON: %+v", ps)
	}
}

// loopbackProxied matches a noProxy list as curl does: trimmed, any case, a leading dot, *,
// a range, IPv6 in brackets.
func TestLoopbackProxied(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ list, want string }{
		{"", "localhost 127.0.0.1 ::1"},
		{"localhost", "127.0.0.1 ::1"},
		{" Localhost , 127.0.0.1,::1", ""},
		{".localhost,127.0.0.0/8,[::1]", ""},
		{"*", ""},
		{"10.0.0.0/8,example.com,::1/128", "localhost 127.0.0.1"},
	} {
		if got := strings.Join(loopbackProxied(c.list), " "); got != c.want {
			t.Errorf("%q: %q, want %q", c.list, got, c.want)
		}
	}
}

// healthyServerInfo is a server with nothing to warn of: devopsy, Docker and the disks as
// they should be, Traefik and two projects released.
func healthyServerInfo() remote.ServerInfo {
	return remote.ServerInfo{
		Version: "0.53.0", Root: "/home/devopsy", Keep: 5, MaxKeep: 5, SnapshotMaxKeep: 5,
		OS: "Debian GNU/Linux 13 (trixie)", Kernel: "6.12.48+deb13-amd64", Arch: "amd64", CPUs: 2,
		MemTotal: 4 << 30, MemAvailable: 2 << 30, Load: "0.10 0.20 0.30", Uptime: 3 * 86400, NTP: "yes",
		AppArmor: true, AppArmorParser: true,
		Docker: remote.DockerFacts{Version: "29.9.1", Compose: "5.5.0", Buildx: "0.38.2", Containerd: true, Driver: "overlayfs", Cgroup: "v2",
			RootDir: "/var/lib/docker", Security: []string{"apparmor", "seccomp"}, LogDriver: "json-file",
			LogOpts: map[string]string{"max-size": "20m", "max-file": "5"}, LogOptsKnown: true},
		Disks: []remote.Disk{{Paths: []string{"releases=/home/devopsy", "docker=/var/lib/docker", "/=/"}, Type: "xfs", Size: 80e9, Free: 40e9, Used: 40e9, Reflinks: "yes"}},
		Containers: []remote.HostContainer{
			{Project: "traefik-prod", Service: "traefik", State: "running", Labels: map[string]string{"devopsy.role": "proxy", "devopsy.export.BASE_DOMAIN": "vm1.example.com"}},
			{Project: "shop-prod", Service: "app", State: "running", Health: "healthy"},
			{Project: "shop-prod", Service: "migrate", State: "exited"},
			// Stopped with a healthcheck: Docker says unhealthy once its
			// monitor stopped (Docker 29.8), which is no warning (review).
			{Project: "shop-prod", Service: "db", State: "exited", Health: "unhealthy"},
			// An environment's name keeps its case in its directory, its
			// compose name is lowercased (review).
			{Project: "shop-staging", Service: "app", State: "running"},
		},
		Environments: []remote.Environment{
			{Path: "traefik/prod", Status: "release\t20261026120000\t{\"mode\":\"image\",\"time\":\"2026-10-26T12:00:00Z\",\"by\":\"ci\"}\nkept\t1\nsynced\t\n"},
			{Path: "shop/prod", Status: "release\t20261027115000\t{\"mode\":\"build\",\"time\":\"2026-10-27T11:50:00Z\",\"by\":\"ana\"}\nkept\t2\nsynced\t\n"},
			{Path: "shop/Staging", Status: "release\t20261027110000\t{\"mode\":\"build\",\"time\":\"2026-10-27T11:00:00Z\",\"by\":\"ana\"}\nkept\t1\nsynced\t\n"},
		},
	}
}

func TestServerInfoReport(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	healthy := healthyServerInfo

	out, warnings := serverInfoSays(healthy(), "vm1", "vm1:", "0.53.0", now)
	for _, want := range []string{
		// The server's own, then devopsy's install, each its own section.
		"\ndevopsy\n-------\n\n  version     0.53.0\n  releases    /home/devopsy, keep 5 (at most 5)\n",
		"  snapshots   in each environment's directory, keep at most 5",
		"\nserver\n------\n\n  system      Debian GNU/Linux 13 (trixie), 6.12.48+deb13-amd64, amd64",
		"2 CPUs, 4.3 GB memory (2.1 GB available), no swap, load 0.10 0.20 0.30, up 3 days",
		"              clock: synchronized\n",
		"  docker      29.9.1, compose 5.5.0, buildx 0.38.2, containerd image store (overlayfs), cgroup v2",
		"security: apparmor seccomp",
		"logs: json-file max-file=5 max-size=20m",
		"              data: /var/lib/docker\n",
		"  disks       /  xfs  40.0 GB free of 80.0 GB  50% used  reflinks  releases, docker\n",
		"\nprojects\n--------\n\n  shop\n  ├─ prod     released 10 min ago by ana  1 of 3 running\n  └─ Staging  released 1 h ago by ana     1 of 1 running\n" +
			"\n  traefik\n  └─ prod     released 24 h ago by ci     1 of 1 running\n              role: proxy, exports: BASE_DOMAIN=vm1.example.com\n",
	} {
		if !strings.Contains(out+"\n", want) {
			t.Errorf("healthy: no %q in:\n%s", want, out)
		}
	}
	// An instance a level under its project, its project uid on its name's line, its
	// environments under it; a project with none its environments right under it, each
	// project a tree; a project user's project says whose it is, on the deploy user's report
	// and on that user's own.
	inst := healthy()
	inst.Environments = append(inst.Environments,
		remote.Environment{Path: "bookshop/usa/prod", User: "devopsy-bookshop", Status: "release\t20261027115000\t{\"mode\":\"image\",\"time\":\"2026-10-27T11:50:00Z\",\"by\":\"ana\"}\nkept\t1\nsynced\t\n"},
		remote.Environment{Path: "bookshop/usa/dev", User: "devopsy-bookshop", Status: "release\t20261027115000\t{\"mode\":\"image\",\"time\":\"2026-10-27T11:50:00Z\",\"by\":\"ana\"}\nkept\t1\nsynced\t\n"},
		remote.Environment{Path: "bookshop/asia/prod", User: "devopsy-bookshop", Status: "release\t20261027115000\t{\"mode\":\"image\",\"time\":\"2026-10-27T11:50:00Z\",\"by\":\"ana\"}\nkept\t1\nsynced\t\n"})
	inst.UIDs = []remote.UIDClaim{
		{Owner: "project:bookshop:usa", UID: 7}, {Owner: "project:bookshop:asia", UID: 8},
		{Owner: "env:bookshop:usa:prod", UID: 9}, {Owner: "env:bookshop:usa:dev", UID: 10}, {Owner: "env:bookshop:asia:prod", UID: 11},
		{Owner: "project:traefik", UID: 5}, {Owner: "env:traefik:prod", UID: 6},
	}
	inst.DoorProjects = []string{"bookshop"}
	tree := "\nprojects\n--------\n\n" +
		"  bookshop    project user devopsy-bookshop\n" +
		"  ├─ asia     project uid 8\n" +
		"  │  └─ prod  released 10 min ago by ana                  uid 11\n" +
		"  └─ usa      project uid 7\n" +
		"     ├─ dev   released 10 min ago by ana                  uid 10\n" +
		"     └─ prod  released 10 min ago by ana                  uid 9\n" +
		"\n  shop\n" +
		"  ├─ prod     released 10 min ago by ana  1 of 3 running\n" +
		"  └─ Staging  released 1 h ago by ana     1 of 1 running\n" +
		"\n  traefik     project uid 5\n" +
		"  └─ prod     released 24 h ago by ci     1 of 1 running  uid 6\n"
	if out, _ := serverInfoSays(inst, "vm1", "vm1:", "0.53.0", now); !strings.Contains(out, tree) {
		t.Errorf("instances: no %q in:\n%s", tree, out)
	}
	own := inst
	own.DoorProjects, own.ProjectUser = nil, "devopsy-bookshop"
	if out, _ := serverInfoSays(own, "vm1", "vm1:", "0.53.0", now); !strings.Contains(out, "\n  bookshop    project user devopsy-bookshop\n  ├─ asia ") {
		t.Errorf("a project user's own: no mark in:\n%s", out)
	}
	// The sections in their order: the server's, devopsy's, the projects.
	if s, d, p := strings.Index(out, "\nserver\n"), strings.Index(out, "\ndevopsy\n"), strings.Index(out, "\nprojects\n"); s < 0 || d < s || p < d {
		t.Errorf("healthy: sections out of order:\n%s", out)
	}
	if len(warnings) != 0 {
		t.Errorf("healthy: warnings %+v", warnings)
	}
	// No project on the server: the section says none as its value.
	empty := healthy()
	empty.Environments, empty.Containers = nil, nil
	if out, _ := serverInfoSays(empty, "vm1", "vm1:", "0.53.0", now); !strings.Contains(out, "\nprojects\n--------\n\n             none\n") {
		t.Errorf("no project:\n%s", out)
	}
	// A count says one in the singular.
	one := healthy()
	one.Door = &remote.DoorFacts{Space: "/space", Users: 1}
	if out, _ := serverInfoSays(one, "vm1", "vm1:", "0.53.0", now); !strings.Contains(out, "  door        /space, 1 project user\n") {
		t.Errorf("one project user:\n%s", out)
	}
	// The proxy the deploy user's client gives containers is said under docker, and the
	// loopback its noProxy leaves to it is a note with its hint, never a warning: an app's
	// request to itself goes there through curl, and nothing devopsy runs needs it.
	proxied := healthy()
	proxied.Docker.ClientProxies = []remote.ClientProxy{{For: "default", File: "/home/devopsy/.docker/config.json",
		Proxy: "http://proxy.example.com:3128", NoProxy: "localhost,10.0.0.0/8"}}
	out, ws := serverInfoSays(proxied, "vm1", "vm1:", "0.53.0", now)
	if !strings.Contains(out, "              containers' proxy: http://proxy.example.com:3128\n") ||
		!strings.Contains(out, "its noProxy leaves 127.0.0.1, ::1 to the proxy") {
		t.Errorf("a proxy leaving loopback to it:\n%s", out)
	}
	// The daemon proxied too (none of it said: the containers' alone).
	if len(ws) != 2 || !ws[0].note || len(ws[0].fixes) != 1 || !ws[0].fixes[0].Hint ||
		ws[0].fixes[0].Text != "add 127.0.0.1,::1 to noProxy in /home/devopsy/.docker/config.json, as the deploy user: containers created after it get it"+stepsWords ||
		!slices.Equal(ws[0].fixes[0].Cmds, []string{howto.Command(howto.Proxy)}) {
		t.Errorf("a proxy leaving loopback to it: said %+v", ws)
	}
	proxied.Docker.Proxy = "http://proxy.example.com:3128"
	proxied.Docker.ClientProxies[0].NoProxy = "LOCALHOST, 127.0.0.0/8,[::1]"
	if out, ws := serverInfoSays(proxied, "vm1", "vm1:", "0.53.0", now); strings.Contains(out, "its noProxy") || len(ws) != 0 {
		t.Errorf("a proxy leaving no loopback to it: said %+v in:\n%s", ws, out)
	}
	// One proxy without the other is a warning with the topic's steps, either way.
	for _, c := range []struct {
		daemon  string
		clients []remote.ClientProxy
		want    string
	}{
		{"http://proxy.example.com:3128", nil, "Docker's daemon pulls through a proxy and the deploy user's containers get none"},
		{"", proxied.Docker.ClientProxies, "the deploy user's containers get a proxy and Docker's daemon none"},
	} {
		one := healthy()
		one.Docker.Proxy, one.Docker.ClientProxies = c.daemon, c.clients
		_, ws := serverInfoSays(one, "vm1", "vm1:", "0.53.0", now)
		var found bool
		for _, w := range ws {
			if strings.HasPrefix(w.msg, c.want) && !w.note && len(w.fixes) == 1 && slices.Equal(w.fixes[0].Cmds, []string{howto.Command(howto.Proxy)}) {
				found = true
			}
		}
		if !found {
			t.Errorf("one proxy without the other: no warning %q with the topic's steps in %+v", c.want, ws)
		}
	}

	for _, c := range []struct {
		name   string
		change func(*remote.ServerInfo)
		local  string
		want   string // the warning, then its fix after |
	}{
		{"older devopsy", func(*remote.ServerInfo) {}, "0.54.0", "W0003: the server's devopsy is older than " + vocab.Operator.Poss + "\nthe server's 0.53.0, " + vocab.Operator.Poss + " 0.54.0|devopsy @vm1: --upgrade\n\n$ devopsy @vm1: --match-server-version"},
		// The local devopsy judges the server's facts, and an older one reads a field it does
		// not know as missing (buildx's version, renamed, read as no buildx plugin).
		{"older local devopsy", func(*remote.ServerInfo) {}, "0.52.0", "the devopsy " + vocab.Operator.On + " is older than the server's\nthe server's 0.53.0, " + vocab.Operator.Poss + " 0.52.0: what it does not know of the server's facts reads as missing|$ devopsy @vm1: --match-server-version"},
		{"reboot", func(i *remote.ServerInfo) { i.RebootRequired, i.RebootPackages = true, []string{"linux-image-amd64"} }, "", "W0004: the server needs a reboot\n/run/reboot-required, for linux-image-amd64|reboot the server"},
		// The door: a space that takes setuid, sshd waiting for a reboot.
		{"door unguarded", func(i *remote.ServerInfo) {
			i.Door = &remote.DoorFacts{Space: "/space", Unguarded: "the project users' directory /space is not on a mount with nosuid and nodev"}
		}, "", "W0002: the project users' directory is not on a mount with nosuid and nodev\nthe project users' directory /space is not on a mount with nosuid and nodev, so the door refuses every request|set the server up for project users:\n$ devopsy @vm1: --project-users setup"},
		// An sshd that has not read the door's drop-in: what that leaves, and setup, which
		// reloads it.
		{"door sshd behind", func(i *remote.ServerInfo) { i.Door = &remote.DoorFacts{Space: "/space", SSHDBehind: true} }, "",
			remote.SSHDBehindMsg + ": " + remote.SSHDConfig + " or a file in " + filepath.Dir(remote.DoorSSHDropIn) + "\nuntil it does, project users log in by the settings it read before, or not at all where it read none|have devopsy reload sshd, which keeps open sessions:\n$ devopsy @vm1: --project-users setup"},
		// An sshd that refuses its config: the admin's to fix, never a reload of devopsy's.
		{"door sshd refuses", func(i *remote.ServerInfo) {
			i.Door = &remote.DoorFacts{Space: "/space", SSHDRefuses: "line 3: Bad configuration option: Bogus"}
		}, "", "sshd refuses its config: line 3: Bad configuration option: Bogus\nits next reload or start ends every new login, and devopsy reloads it for none of the door's changes|see what it refuses, as root:\n$ sshd -t"},
		// The door's pieces that differ from this devopsy's, each named, and setup, which
		// writes them again; a sudo rule that differs says the op its lines can lack.
		{"door pieces stale", func(i *remote.ServerInfo) {
			i.Door = &remote.DoorFacts{Space: "/space", Users: 1, Stale: []string{"the group " + remote.DoorRunGroup, remote.DoorSudoers}}
		}, "", "the door's pieces on the host differ from this devopsy's\nthe group " + remote.DoorRunGroup + "\n" + remote.DoorSudoers + "\nwhile the sudo rule differs, the door's lines in the activity log can lack their op: the rule on the host might not pass it to the door|write them as this devopsy does:\n$ devopsy @vm1: --project-users setup"},
		{"door group stale", func(i *remote.ServerInfo) {
			i.Door = &remote.DoorFacts{Space: "/space", Users: 1, Stale: []string{"the group " + remote.DoorRunGroup}}
		}, "", "the door's pieces on the host differ from this devopsy's\nthe group " + remote.DoorRunGroup + "|write them as this devopsy does:\n$ devopsy @vm1: --project-users setup"},
		{"door pieces unread", func(i *remote.ServerInfo) {
			i.Door = &remote.DoorFacts{Space: "/space", Users: 1, StaleUnread: "devopsy.internal/util:5 is not here"}
		}, "", "the door's pieces on the host were not checked: devopsy.internal/util:5 is not here|"},
		{"door listeners", func(i *remote.ServerInfo) {
			i.Door = &remote.DoorFacts{Space: "/space", Listeners: []string{"0.0.0.0:5432 (postgres)"}}
		}, "", "every container reaches what the host listens on beyond loopback\n0.0.0.0:5432 (postgres)|make each listen on 127.0.0.1"},
		// The builders' config leaves RUN steps with no DNS: the file, and the builders to make
		// again.
		{"door builders with no DNS", func(i *remote.ServerInfo) {
			i.Door = &remote.DoorFacts{Space: "/space", Users: 1, BuildersNoDNS: "cni"}
		}, "", "the RUN steps of project users' builds have no DNS\n/space/buildx/buildkitd.default.toml sets networkMode to cni, where Docker's DNS does not answer, and has no [dns] section\na builder already made keeps the config it was made with|$ env BUILDX_CONFIG=/space/buildx docker buildx rm --all-inactive --force"},
		// Project users on a host that shows them every user's processes: what it exposes, and
		// the setup that hides them, as the fix.
		{"door processes shown", func(i *remote.ServerInfo) {
			i.Door, i.HidePID = &remote.DoorFacts{Space: "/space", Users: 2}, "off"
		}, "", "/proc shows project users every other user's processes (no hidepid)\ntheir command lines can hold a secret|set the server up for project users:\n$ devopsy @vm1: --project-users setup"},
		// A /proc hidden another way, judged as --project-users setup judges it, in its words.
		{"door processes hidden with no gid=", func(i *remote.ServerInfo) {
			i.Door = &remote.DoorFacts{Space: "/space", Users: 2}
			var p setup.ProcFact
			p, i.ProcRefused = procHiding("proc /proc proc rw,relatime,hidepid=2 0 0\n", false, "devopsy", nil)
			i.HidePID = p.HidePID
		}, "", "/proc hides other users' processes (hidepid=2) with no gid=, so the deploy user sees only its own|add gid= with a group the deploy user is in to /proc's options where they are set (its line in /etc/fstab)"},
		{"clock", func(i *remote.ServerInfo) { i.NTP = "no" }, "", "W0005: the server's clock is not synchronized\ncertificates and logs need it synchronized|timedatectl set-ntp true"},
		// Its time service on and no answer: a network blocking NTP.
		{"clock unanswered", func(i *remote.ServerInfo) {
			i.NTP, i.NTPService, i.Time = "no", "yes", now.Add(-800*time.Millisecond).UnixNano()
		}, "", "W0005: the server's clock is not synchronized\nabout 0.8 s behind " + vocab.Operator.Poss + ": certificates|UDP 123 blocked out?"},
		// Ubuntu 26.04's 7.0 kernel turns it on by default.
		{"kexec handover", func(i *remote.ServerInfo) { i.KHOScratch = 1252 << 20 }, "", "W0006: Kexec HandOver keeps memory as CMA, which only movable pages may use\nit keeps 1.3 GB: the kernel's own allocations|kho=off on the kernel's command line, then a reboot; this prints the steps:\n$ devopsy --server-setup-howto kexec-handover"},
		// Docker's own, said once under docker with the docker topic, the setup's judgment of
		// them (setupDocker's refusals) not said again under setup.
		{"docker down", func(i *remote.ServerInfo) {
			i.Docker = remote.DockerFacts{Error: "docker info: Cannot connect"}
			i.Setup = setUp("")
			i.Setup.Refusals = dockerAnswers(i.Docker)
		}, "", "Docker's daemon does not answer: docker info: Cannot connect|install Docker, with its compose and buildx plugins, and start it; this prints the steps:\n$ devopsy --server-setup-howto docker"},
		{"no compose", func(i *remote.ServerInfo) {
			i.Docker.Compose = ""
			i.Setup = setUp("")
			i.Setup.Refusals = dockerAnswers(i.Docker)
		}, "", "Docker has no compose plugin|$ devopsy --server-setup-howto docker"},
		{"no buildx", func(i *remote.ServerInfo) { i.Docker.Buildx = "" }, "", "Docker has no buildx plugin|$ devopsy --server-setup-howto docker"},
		// The floor, every server's, said under docker with the docker topic, on a server with
		// no door as on one with project users.
		{"classic store", func(i *remote.ServerInfo) { i.Docker.Containerd, i.Docker.Driver = false, "overlay2" }, "",
			"Docker here uses the classic image store, and devopsy needs the containerd image store|set up Docker with the containerd image store, on a new server if this one already runs projects; this prints the steps:\n$ devopsy --server-setup-howto docker"},
		{"classic store, project users", func(i *remote.ServerInfo) {
			i.Docker.Containerd, i.Door = false, &remote.DoorFacts{Space: "/space", Users: 1}
		}, "", "Docker here uses the classic image store|$ devopsy --server-setup-howto docker"},
		{"old buildx", func(i *remote.ServerInfo) { i.Docker.Buildx = "0.29.1" }, "", "buildx here is 0.29.1, and devopsy needs 0.33.0 or later|upgrade Docker's buildx plugin; this prints the steps:\n$ devopsy --server-setup-howto docker"},
		{"old compose", func(i *remote.ServerInfo) {
			i.Docker.Compose = "2.32.4"
			i.Setup = setUp("")
			i.Setup.Refusals = dockerAnswers(i.Docker)
		}, "", "compose here is 2.32.4, and devopsy needs 2.39.3 or later|upgrade Docker's compose plugin; this prints the steps:\n$ devopsy --server-setup-howto docker"},
		// Docker lists apparmor whenever the kernel has it, and needs
		// apparmor_parser to load its profile (review).
		{"no apparmor_parser", func(i *remote.ServerInfo) { i.AppArmorParser = false }, "", "no apparmor_parser: Docker cannot load its profile, so containers fail to start|install the apparmor package"},
		{"unbounded logs", func(i *remote.ServerInfo) { i.Docker.LogOpts = nil }, "", "grow without a limit|max-size"},
		{"full disk", func(i *remote.ServerInfo) { i.Disks[0].Free, i.Disks[0].Used = 4e9, 76e9 }, "", "/ is 95% full, 4.0 GB free|devopsy @vm1: --gc"},
		{"little free", func(i *remote.ServerInfo) { i.Disks[0].Size, i.Disks[0].Free, i.Disks[0].Used = 9e9, 4.5e9, 4.5e9 }, "", "is 50% full, 4.5 GB free|"},
		{"no reflinks", func(i *remote.ServerInfo) { i.Disks[0].Type, i.Disks[0].Reflinks = "ext4", "no" }, "", "(ext4) makes no reflinks|mirror: true} for the environments with large data, in their project's .devopsy/config.yaml"},
		// The server's mirror: false refuses every project's (review).
		{"no reflinks, no mirrors", func(i *remote.ServerInfo) { i.Disks[0].Type, i.Disks[0].Reflinks, i.MirrorsOff = "ext4", "no", true }, "", "(ext4) makes no reflinks|the server's snapshots: {mirror: false} (its devopsy config) lifted, then snapshots: {mirror: true}"},
		// A full backup volume: snapshots to remove, not Docker's cache
		// (review).
		{"full snapshot disk", func(i *remote.ServerInfo) {
			i.SnapshotRoot = "/backups"
			i.Disks = append(i.Disks, remote.Disk{Paths: []string{"snapshots=/backups"}, Type: "ext4", Size: 100e9, Free: 1e9, Used: 99e9})
		}, "", "/backups is 99% full|--snapshots lists them, --snapshots remove removes one"},
		{"snapshot root on the data", func(i *remote.ServerInfo) {
			i.SnapshotRoot = "/backups"
			i.Disks[0].Paths = append(i.Disks[0].Paths, "snapshots=/backups")
		}, "", "W0007: the snapshot root is on the release root's filesystem\n/backups: a volume meant for it is not mounted|mount the backup volume on /backups"},
		{"missing tool", func(i *remote.ServerInfo) { i.Missing = []string{"setsid"} }, "", "W0008: the server lacks a tool devopsy uses\nthe server has no setsid: a release snapshot's archive is not detached from the release's script|install what is missing with the system's packages; this prints the steps:\n$ devopsy --server-setup-howto tools"},
		// The door's tools, which only --project-users add refuses without, on a server with
		// project users.
		{"missing setfacl", func(i *remote.ServerInfo) {
			i.Missing, i.Door = []string{"setfacl"}, &remote.DoorFacts{Space: "/space", Users: 1}
		}, "", "has no setfacl: no project user can be added|$ devopsy --server-setup-howto project-users"},
		// Held by a restarting container too, as releases and imports see
		// it: docker ps lists it (review).
		{"role twice", func(i *remote.ServerInfo) {
			i.Containers = append(i.Containers, remote.HostContainer{Project: "other-prod", State: "restarting", Labels: map[string]string{"devopsy.role": "proxy"}})
		}, "", "role proxy is held by traefik-prod and other-prod|"},
		{"first release failed", func(i *remote.ServerInfo) {
			i.Environments = append(i.Environments, remote.Environment{Path: "shop/dev", Status: "none\t20261027110000\n"})
		}, "", "nothing live: 20261027110000 failed|$ devopsy @vm1:dev --status"},
		{"cut", func(i *remote.ServerInfo) {
			i.Environments[1].Status += "cut\t20261027115000\trelease\t20261026000000\n"
		}, "", "release 20261027115000 was cut off past its switch: its run step may not have run|devopsy @vm1:prod --status"},
		// In --status' words: a failed run step's restart is no switch.
		{"cut restart", func(i *remote.ServerInfo) {
			i.Environments[1].Status += "cut\t20261026000000\trestart\t20261027115000\n"
		}, "", "the restart of 20261026000000 after 20261027115000 failed was cut off: its run step may not have run|devopsy @vm1:prod --status"},
		{"sync", func(i *remote.ServerInfo) {
			i.Environments[1].Status += "partial\t" + remote.IncompleteLine("2026-10-27 11:00:00", "vm1:prod", remote.IncompleteCopy, "the copy was cut", "")
		}, "", "from a sync that did not complete: the copy was cut|"},
		{"import", func(i *remote.ServerInfo) {
			i.Environments[1].Status += "partial\t" + remote.IncompleteLine("2026-10-27 11:00:00", "db", remote.IncompleteImport, "the import was cut", "")
		}, "", "the import of db did not complete: the import was cut|"},
		{"left", func(i *remote.ServerInfo) { i.Environments[1].Status += "left\tdb app \n" }, "", "an earlier operation left db and app stopped|"},
		{"left-make", func(i *remote.ServerInfo) { i.Environments[1].Status += "left-make\tdb \n" }, "", "an earlier operation did not create db|"},
		{"restarting", func(i *remote.ServerInfo) {
			i.Containers = append(i.Containers, remote.HostContainer{Project: "shop-prod", Service: "db", State: "restarting"}, remote.HostContainer{Project: "shop-prod", Service: "worker", State: "running", Health: "unhealthy"})
		}, "", "db restarting, worker unhealthy|"},
		// A release with containers and none running (a stop, a crash) is down.
		{"none running", func(i *remote.ServerInfo) {
			for j := range i.Containers {
				if i.Containers[j].Project == "shop-staging" {
					i.Containers[j].State = "exited"
				}
			}
		}, "", "none of 1 running|"},
		// None running where a mark says why (a restore that did not complete keeps what it
		// stopped down): the mark's warning alone, never a reload's that it refuses.
		{"none running, marked", func(i *remote.ServerInfo) {
			for j := range i.Containers {
				if i.Containers[j].Project == "shop-staging" {
					i.Containers[j].State = "exited"
				}
			}
			for j := range i.Environments {
				if i.Environments[j].Path == "shop/Staging" {
					i.Environments[j].Status += "partial\t" + remote.IncompleteLine("2026-10-27 11:00:00", "20261020000000", remote.IncompleteRestore, "it failed", "")
				}
			}
		}, "", "the restore of snapshot 20261020000000 did not complete|"},
		{"paused", func(i *remote.ServerInfo) {
			i.Containers = append(i.Containers, remote.HostContainer{Project: "shop-prod", Service: "web", State: "paused"})
		}, "", "web paused|"},
		// Judged as --status judges it (containerTrouble): an exit on an
		// error of its own, never a one-off's.
		// The server's setup: never set up, each item not devopsy's, what refuses releases
		// there, and Docker yet to take daemon.json, each fixed by --server-setup.
		{"setup never", func(i *remote.ServerInfo) { i.Setup = setUp(""); i.Setup.Record = "" }, "", "never set up by devopsy: --upgrade applies nothing here|devopsy @vm1: --server-setup"},
		{"setup part", func(i *remote.ServerInfo) {
			i.Setup = setUp("")
			i.Setup.Parts[1].State, i.Setup.Parts[1].Observed = setup.Changed, `{"live-restore":false}`
		}, "",
			`live-restore: {"live-restore":false}, someone else's; devopsy's {"live-restore":true}|devopsy @vm1: --server-setup`},
		{"setup file", func(i *remote.ServerInfo) { i.Setup = setUp(""); i.Setup.Files[1].InSync = false }, "", "/etc/systemd/system/docker.service.d/devopsy-mounts.conf differs from what devopsy writes|devopsy @vm1: --server-setup"},
		{"setup file missing", func(i *remote.ServerInfo) {
			i.Setup = setUp("")
			i.Setup.Files[1].InSync, i.Setup.Files[1].Missing = false, true
		}, "", "/etc/systemd/system/docker.service.d/devopsy-mounts.conf does not exist yet|devopsy @vm1: --server-setup"},
		{"setup buffer", func(i *remote.ServerInfo) {
			i.Setup = setUp("")
			i.Setup.Sysctls[0].Live, i.Setup.Sysctls[0].Low = 212992, true
		}, "", "net.core.rmem_max is 212992, below 7500000|devopsy @vm1: --server-setup"},
		{"setup nonlocal bind", func(i *remote.ServerInfo) {
			i.Setup = setUp("")
			n := len(i.Setup.Sysctls) - 1
			i.Setup.Sysctls[n].Live, i.Setup.Sysctls[n].Low = 0, true
		}, "", "net.ipv4.ip_nonlocal_bind is 0, below 1|devopsy @vm1: --server-setup"},
		{"setup pending", func(i *remote.ServerInfo) { i.Setup = setUp(""); i.Setup.Pending = true }, "", "Docker: needs a restart to take daemon.json\nit waits for Docker's next restart, whoever makes it|to restart Docker sooner:\n$ devopsy @vm1: --server-setup"},
		{"setup firewall", func(i *remote.ServerInfo) {
			i.Setup = setUp("")
			i.Setup.Firewall = &setup.FirewallFact{State: setup.FirewallLoad}
		}, "", "metadata firewall: containers reach the cloud's metadata services|devopsy @vm1: --server-setup"},
		// The firewall's chains, read as root, not as devopsy loads them (a wipe): one line, its
		// files and mark in sync or not, the door's or the containers' alike.
		{"setup firewall wiped", func(i *remote.ServerInfo) {
			i.Setup = setUp("")
			i.Setup.Firewall = &setup.FirewallFact{State: setup.FirewallInSync, Door: true}
			i.Setup.Firewall.Chains([]string{"iptables: DEVOPSY-PROJECTS differs from what devopsy loads"}, nil)
		}, "", "metadata firewall: W0001: the server's firewall is not loaded as devopsy loads it\niptables: DEVOPSY-PROJECTS differs from what devopsy loads|devopsy @vm1: --server-setup"},
		// A project user's: what it can pass on to the server's admin, by its code, no remedy.
		{"for the admin", func(i *remote.ServerInfo) {
			i.Setup = nil
			i.ForAdmin = []string{report.FirewallNotLoaded.ID}
		}, "", "W0001: the server's firewall is not loaded as devopsy loads it\nreport W0001 to the server's admin|"},
		{"setup firewall failed", func(i *remote.ServerInfo) {
			i.Setup = setUp("")
			i.Setup.Firewall = &setup.FirewallFact{State: setup.FirewallReload, Unit: "exit-code"}
		}, "", "W0001: the server's firewall is not loaded as devopsy loads it\ndevopsy-firewall.service: exit-code|devopsy @vm1: --server-setup"},
		{"setup root", func(i *remote.ServerInfo) { i.Setup = setUp(setup.RootMake) }, "", "the release root /home/devopsy is missing: releases refuse it|devopsy @vm1: --server-setup"},
		{"setup refusal", func(i *remote.ServerInfo) {
			i.Setup = setUp("")
			i.Setup.Refusals = []setup.Refusal{{Item: "Docker", Message: "systemd is not this host's init, which --server-setup restarts Docker with"}}
		}, "", "Docker: systemd is not this host's init|"},
		{"exited on an error", func(i *remote.ServerInfo) {
			i.Containers = append(i.Containers, remote.HostContainer{Project: "shop-prod", Service: "worker", State: "exited", ExitCode: 1},
				remote.HostContainer{Project: "shop-prod", Service: "app", State: "exited", ExitCode: 2, OneOff: true})
		}, "", "worker exited 1|"},
		// A list that failed is unknown, never none: said, with what was read shown.
		{"containers unread", func(i *remote.ServerInfo) {
			i.Containers, i.ContainersUnread = nil, "docker ps: Cannot connect to the Docker daemon"
		}, "", "the roles are unknown: the containers could not be listed: docker ps: Cannot connect to the Docker daemon|"},
		// The door's settings that do not read, said to the admin by the code a project user is
		// refused with, the error its detail.
		{"door unread", func(i *remote.ServerInfo) {
			i.DoorUnread = "door/users/devopsy-shop.yaml: unknown key \"shell\""
		}, "", "W0014: the server's settings for project users cannot be read, so every project user is refused\ndoor/users/devopsy-shop.yaml: unknown key \"shell\"|"},
		{"environments unread", func(i *remote.ServerInfo) {
			i.EnvironmentsUnread = "open /home/devopsy/blog: permission denied"
		}, "", "not every environment could be read: open /home/devopsy/blog: permission denied|"},
	} {
		info := healthy()
		c.change(&info)
		_, warnings := serverInfoSays(info, "vm1", "vm1:", cmp.Or(c.local, "0.53.0"), now)
		msg, fix, _ := strings.Cut(c.want, "|")
		if len(warnings) != 1 || !strings.Contains(warnings[0].msg, msg) || (fix != "" && !strings.Contains(fixText(warnings[0].fixes), fix)) {
			t.Errorf("%s: want one warning %q (fix %q), got %+v", c.name, msg, fix, warnings)
		}
	}

	// What is running is said, and warned as --status warns it: an
	// import under way, and a restore, whose mark is there while it runs,
	// keep what they stopped down (envState.entries).
	for status, want := range map[string]string{
		"importing\nbusy\npartial\t" + remote.IncompleteLine("2026-10-27 11:00:00", "db", remote.IncompleteImport, "the import was cut", ""): "1 of 3 running  importing|importing db: what it stopped stays down until it completes",
		"busy\npartial\t" + remote.IncompleteLine("2026-10-27 11:00:00", "20261020000000", remote.IncompleteRestore, "restoring", ""):        "1 of 3 running  an operation running|restoring snapshot 20261020000000: what it stopped stays down until it completes",
	} {
		said, warned, _ := strings.Cut(want, "|")
		info := healthy()
		info.Environments[1].Status += status
		out, warnings = serverInfoSays(info, "vm1", "vm1:", "0.53.0", now)
		if len(warnings) != 1 || warnings[0].msg != warned || !strings.Contains(out, said) {
			t.Errorf("running (%q): %+v\n%s", said, warnings, out)
		}
	}

	// How far the server's clock is from the local one, synchronized or
	// not.
	for d, want := range map[time.Duration]string{
		50 * time.Millisecond: "matching " + vocab.Operator.Poss, -800 * time.Millisecond: "about 0.8 s behind " + vocab.Operator.Poss,
		42 * time.Second: "about 42 s ahead of " + vocab.Operator.Poss, -3 * time.Hour: "about 3 hours behind " + vocab.Operator.Poss,
	} {
		if got := clockOffset(d); got != want {
			t.Errorf("clock %v: %q, want %q", d, got, want)
		}
	}
	info0 := healthy()
	info0.Time = now.Add(42 * time.Second).UnixNano()
	if out, warnings := serverInfoSays(info0, "vm1", "vm1:", "0.53.0", now); len(warnings) != 0 || !strings.Contains(out, "clock: synchronized, about 42 s ahead of "+vocab.Operator.Poss) {
		t.Errorf("clock ahead: %+v\n%s", warnings, out)
	}

	// The deploy user not recorded yet, on a server set up before the record: a line under
	// setup naming the login the next setup records, with --server-setup as a hint, a note
	// and no warning, so no exit 3.
	info0 = healthy()
	info0.Setup = setUp("")
	info0.Setup.Files[2].InSync, info0.Setup.Files[2].Missing, info0.Setup.Files[2].User = false, true, "devopsy"
	if out, warnings := serverInfoSays(info0, "vm1", "vm1:", "0.53.0", now); len(warnings) != 1 || !warnings[0].note || !warnings[0].fixes[0].Hint ||
		!strings.Contains(out, "no deploy user recorded yet ("+setup.DeployUserFile+"), so any user in the docker group can act as one; the next --server-setup records the login it runs as (devopsy here)") ||
		!strings.Contains(out, "to record devopsy as the deploy user, run --server-setup as devopsy:\n") || !strings.Contains(out, "$ devopsy @vm1: --server-setup") {
		t.Errorf("the deploy user not recorded: %+v\n%s", warnings, out)
	}
	// Recorded: named, a line of no note.
	info0.Setup.Files[2].InSync, info0.Setup.Files[2].Missing = true, false
	if out, warnings := serverInfoSays(info0, "vm1", "vm1:", "0.53.0", now); len(warnings) != 0 || !strings.Contains(out, "deploy user devopsy ("+setup.DeployUserFile+")\n") {
		t.Errorf("the deploy user recorded: %+v\n%s", warnings, out)
	}
	// A deploy user's refusal, said to a reader who runs no setup (its Info), and the setup's
	// closing fix naming the deploy user, whose own fixes say what to run.
	info1 := healthy()
	info1.Setup = setUp("")
	info1.Setup.Files = info1.Setup.Files[:2]
	info1.Setup.Refusals = []setup.Refusal{otherDeployRefusal(otherUser{name: "devopsy", evidence: "/usr/local/lib/devopsy/devopsy", binary: "/usr/local/lib/devopsy"}, login{uid: 1001, name: "admin"}, remote.Session{Host: "admin@vm1"})}
	info1.Setup.Firewall = &setup.FirewallFact{State: setup.FirewallLoad}
	if out, _ := serverInfoSays(info1, "vm1", "vm1:", "0.53.0", now); !strings.Contains(out, "deploy user: the server's devopsy belongs to devopsy (/usr/local/lib/devopsy/devopsy): a --server-setup as admin would record admin and lock devopsy out") ||
		strings.Contains(out, "this setup runs as") || !strings.Contains(out, "fix the deploy user first, then run --server-setup") || strings.Contains(out, "fix what refuses every step") {
		t.Errorf("a deploy user's refusal in --server-info:\n%s", out)
	}
	// Never set up: the first setup records whoever runs it, said before it does.
	info0.Setup.Record, info0.Setup.Files[2].InSync, info0.Setup.Files[2].Missing, info0.Setup.Files[2].User = "", false, true, "admin"
	if out, _ := serverInfoSays(info0, "vm1", "vm1:", "0.53.0", now); !strings.Contains(out, "no deploy user recorded yet: the first --server-setup records the login it runs as (admin here), and from then on refuses every other login") {
		t.Errorf("the deploy user on a server never set up:\n%s", out)
	}

	// Other users' processes are never said with them hidden (a name, a number, noaccess's
	// closed /proc/<pid>) or unknown (an older server's facts, a project user's, which hold
	// none); shown with no project user, with or without a door, they are a line with the
	// way out and no warning.
	for name, c := range map[string]struct {
		hidepid string
		door    *remote.DoorFacts
		note    bool
	}{
		"hidden":            {"invisible", &remote.DoorFacts{Users: 2}, false},
		"hidden, by number": {"2", &remote.DoorFacts{Users: 2}, false},
		"noaccess":          {"noaccess", &remote.DoorFacts{Users: 2}, false},
		"unknown":           {"", &remote.DoorFacts{Users: 2}, false},
		"no project user":   {"off", &remote.DoorFacts{}, true},
		"no door":           {"off", nil, true},
	} {
		info := healthy()
		info.HidePID = c.hidepid
		if c.door != nil {
			c.door.Space = "/space"
			info.Door = c.door
		}
		out, warnings := serverInfoSays(info, "vm1", "vm1:", "0.53.0", now)
		noted := len(warnings) == 1 && warnings[0].note && len(warnings[0].fixes) == 2 && warnings[0].fixes[0].Hint && warnings[0].fixes[1].Hint &&
			warnings[0].msg == "/proc shows every user's processes (no hidepid), which matters once the server has project users" &&
			warnings[0].fixes[0].Text == "set the server up for project users:" && slices.Equal(warnings[0].fixes[0].Cmds, []string{"devopsy @vm1: --project-users setup"}) &&
			warnings[0].fixes[1].Text == "or set it up by hand, with the steps this prints:" && slices.Equal(warnings[0].fixes[1].Cmds, []string{howto.Command(howto.Processes)})
		if c.note != noted || (!c.note && (len(warnings) != 0 || strings.Contains(out, "processes"))) {
			t.Errorf("processes, %s: %+v\n%s", name, warnings, out)
		}
	}

	// The door's tools missing (sudo, visudo, setfacl) on a server with no project user are a
	// line with the tools topic as a hint, never a warning, as a /proc without hidepid is: they
	// matter once one is added, which refuses without them. Any other tool missing is a warning.
	for name, c := range map[string]struct {
		door *remote.DoorFacts
		warn bool
	}{
		"no door":         {nil, false},
		"no project user": {&remote.DoorFacts{Space: "/space"}, false},
		"a project user":  {&remote.DoorFacts{Space: "/space", Users: 1}, true},
	} {
		info := healthy()
		info.Door, info.Missing = c.door, []string{"sudo", "setfacl"}
		out, warnings := serverInfoSays(info, "vm1", "vm1:", "0.53.0", now)
		said := len(warnings) == 2 && strings.HasSuffix(warnings[0].msg, "the server has no sudo: no project user can be added, nor reach Docker through the door") &&
			strings.Contains(warnings[1].msg, "the server has no setfacl: ") && strings.Count(out, howto.Command(howto.ProjectUsers)) == 1
		for _, w := range warnings {
			said = said && w.note != c.warn && len(w.fixes) == 1 && w.fixes[0].Hint != c.warn && slices.Equal(w.fixes[0].Cmds, []string{howto.Command(howto.ProjectUsers)})
		}
		if !said {
			t.Errorf("the door's tools, %s: %+v\n%s", name, warnings, out)
		}
	}
	info := healthy()
	info.Missing = []string{"mkfifo"}
	if _, warnings := serverInfoSays(info, "vm1", "vm1:", "0.53.0", now); len(warnings) != 1 || warnings[0].note {
		t.Errorf("mkfifo missing, no project user: %+v", warnings)
	}

	// A project user's: Docker is the door's to answer, read not at all and no warning.
	infoDoor := healthy()
	infoDoor.Docker, infoDoor.Setup = remote.DockerFacts{Door: true}, nil
	if out, warnings := serverInfoSays(infoDoor, "vm1", "vm1:", "0.53.0", now); len(warnings) != 0 || !strings.Contains(out, "  docker      the server's admin's, through the door") {
		t.Errorf("a project user's docker: %+v\n%s", warnings, out)
	}
	// What only the server's admin fixes reads to a project user as its code to pass on, with
	// no remedy; what is the project's own keeps its fix, and a note its words only.
	for _, c := range []struct {
		name   string
		change func(*remote.ServerInfo)
		local  string
		code   report.Code
	}{
		{"older devopsy", func(*remote.ServerInfo) {}, "0.54.0", report.OlderDevopsy},
		{"reboot", func(i *remote.ServerInfo) { i.RebootRequired = true }, "", report.RebootNeeded},
		{"clock", func(i *remote.ServerInfo) { i.NTP = "no" }, "", report.ClockUnsynced},
		{"kexec handover", func(i *remote.ServerInfo) { i.KHOScratch = 1252 << 20 }, "", report.KexecHandOver},
		{"snapshot root on the data", func(i *remote.ServerInfo) {
			i.SnapshotRoot = "/backups"
			i.Disks[0].Paths = append(i.Disks[0].Paths, "snapshots=/backups")
		}, "", report.SnapshotOnData},
		{"missing tool", func(i *remote.ServerInfo) { i.Missing = []string{"setsid"} }, "", report.ToolMissing},
		{"missing door tool", func(i *remote.ServerInfo) { i.Missing = []string{"setfacl"} }, "", report.ToolMissing},
	} {
		info := healthy()
		info.Docker, info.Setup = remote.DockerFacts{Door: true}, nil
		c.change(&info)
		out, warnings := serverInfoSays(info, "vm1", "vm1:", cmp.Or(c.local, "0.53.0"), now)
		if len(warnings) != 1 || warnings[0].note || len(warnings[0].fixes) != 0 || !strings.HasPrefix(warnings[0].msg, c.code.Msg()+"\n") ||
			!strings.HasSuffix(warnings[0].msg, "\n"+c.code.ForAdmin()) || strings.Contains(out, "$ ") {
			t.Errorf("a project user's %s: %+v\n%s", c.name, warnings, out)
		}
	}
	info = healthy()
	info.Docker, info.Setup = remote.DockerFacts{Door: true}, nil
	info.CrashKernel, info.Disks[0].Type, info.Disks[0].Reflinks = 512<<20, "ext4", "no"
	if out, warnings := serverInfoSays(info, "vm1", "vm1:", "0.53.0", now); len(warnings) != 1 || !strings.Contains(warnings[0].msg, "makes no reflinks") ||
		len(warnings[0].fixes) != 1 || !strings.Contains(warnings[0].fixes[0].Text, "snapshots: {mirror: true}") || !strings.Contains(out, "kdump keeps 536.9 MB") || strings.Contains(out, "$ ") {
		t.Errorf("a project user's kdump and reflinks: %+v\n%s", warnings, out)
	}

	// What kdump keeps is a note, never a warning: crash dumps are a
	// choice.
	info = healthy()
	info.CrashKernel = 512 << 20
	out, warnings = serverInfoSays(info, "vm1", "vm1:", "0.53.0", now)
	if len(warnings) != 1 || !warnings[0].note || !strings.Contains(warnings[0].msg, "kdump keeps 536.9 MB of memory for its crash kernel") ||
		!strings.Contains(fixText(warnings[0].fixes), "crashkernel= taken off the kernel's command line and kdump's service disabled, then a reboot; this prints the steps:\n$ devopsy --server-setup-howto kdump\n") || !strings.Contains(out, "kernel keeps 536.9 MB for kdump") {
		t.Errorf("kdump: %+v\n%s", warnings, out)
	}

	// This machine's: fixes run here, no session to the server.
	info = healthy()
	info.Version = "0.54.0"
	info.Disks[0].Free, info.Disks[0].Used = 4e9, 76e9
	info.Environments = append(info.Environments, remote.Environment{Path: "shop/dev", Status: "none\t20261027110000\n"})
	_, warnings = serverInfoSays(info, "", "", "0.54.0", now)
	if len(warnings) != 2 || !strings.HasPrefix(fixText(warnings[0].fixes), "remove what nothing on the server owns, which --gc lists with its sizes before it removes anything, with the server's address in place of {server}:\n$ devopsy @{server}: --gc\n") ||
		strings.Contains(fixText(warnings[0].fixes), "--shell-host") ||
		fixText(warnings[1].fixes) != "\n$ cd /home/devopsy/shop/dev/current && devopsy --status\n" {
		t.Errorf("local: %+v", warnings)
	}

	// Set up by devopsy: where its record is, a kept part said and never warned, the volume
	// hint its lines, one not offered with why, and a hint per volume offered on the address;
	// the logs part covering json-file without max-size, said once.
	info = healthy()
	info.Setup = setUp("")
	info.Setup.Parts[2].State, info.Setup.Parts[2].Observed = setup.Kept, `{"default-address-pools":[{"base":"10.200.0.0/16","size":24}]}`
	info.Setup.Candidates = []setup.Candidate{{MountPoint: "/srv", Source: "/dev/sdb", FSType: "xfs", Size: 100e9, Free: 99e9},
		{MountPoint: "/mnt/vol 2", Source: "/dev/sdc", FSType: "ext4", Size: 50e9, Free: 49e9},
		{MountPoint: "/mnt/vol3", Source: "/dev/sdd", FSType: "ext4", Size: 10e9, Free: 9e9, Refusal: &setup.Refusal{Item: setup.RefusalRoot, Message: "nothing mounts /mnt/vol3 at boot", Fix: "add it to /etc/fstab, as root, then reload systemd:", Command: "systemctl daemon-reload"}}}
	out, warnings = serverInfoSays(info, "vm1", "vm1:", "0.53.0", now)
	for _, want := range []string{"  setup       by devopsy, its record /home/devopsy/.config/devopsy/server.yaml\n", `              daemon.json: default-address-pools: {"default-address-pools":[{"base":"10.200.0.0/16","size":24}]}, kept by the admin`,
		"              volumes: releases live in the deploy user's home, /home/devopsy, while releases: root names no other; volumes that could hold them:\n              /srv (xfs on /dev/sdb, 100.0 GB, 99.0 GB free)\n              /mnt/vol 2 (ext4 on /dev/sdc, 50.0 GB, 49.0 GB free)\n              /mnt/vol3 (ext4 on /dev/sdd, 10.0 GB, 9.0 GB free), not offered: nothing mounts /mnt/vol3 at boot\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("set up: no %q in:\n%s", want, out)
		}
	}
	if len(warnings) != 1 || !warnings[0].note || fixText(warnings[0].fixes) != "to keep releases on /srv:\n$ devopsy @vm1: --server-setup --root /srv\nto keep releases on /mnt/vol 2:\n$ devopsy @vm1: --server-setup --root '/mnt/vol 2'\nfor /mnt/vol3, add it to /etc/fstab, as root, then reload systemd:\n$ systemctl daemon-reload\n" {
		t.Errorf("set up: %+v", warnings)
	}
	// Without a target, with no address to name, each hint by the server's placeholder.
	if es := volumeEntries(*info.Setup, "", "setup"); len(es) != 1 || fixText(es[0].Remedies) != "to keep releases on /srv, with the server's address in place of {server}:\n$ devopsy @{server}: --server-setup --root /srv\nto keep releases on /mnt/vol 2, with the server's address in place of {server}:\n$ devopsy @{server}: --server-setup --root '/mnt/vol 2'\nfor /mnt/vol3, add it to /etc/fstab, as root, then reload systemd:\n$ systemctl daemon-reload\n" {
		t.Errorf("locally: %+v", es)
	}
	// Every volume refused: the hint still says each one and why, with its fix and no --root.
	only := *info.Setup
	only.Candidates = only.Candidates[2:]
	if es := volumeEntries(only, "vm1:", "setup"); len(es) != 1 || !strings.Contains(strings.Join(es[0].Lines, "\n"), "/mnt/vol3 (ext4 on /dev/sdd, 10.0 GB, 9.0 GB free), not offered: nothing mounts /mnt/vol3 at boot") || fixText(es[0].Remedies) != "for /mnt/vol3, add it to /etc/fstab, as root, then reload systemd:\n$ systemctl daemon-reload\n" {
		t.Errorf("none offered: %+v", es)
	}
	info.Setup.Candidates = nil
	info.Docker.LogOpts = nil
	info.Setup.Parts[0].State, info.Setup.Parts[0].Observed = setup.Changed, `{"log-driver":"json-file"}`
	if _, warnings = serverInfoSays(info, "vm1", "vm1:", "0.53.0", now); len(warnings) != 1 || !strings.Contains(warnings[0].msg, "logs: ") {
		t.Errorf("json-file without max-size, judged as the logs part: %+v", warnings)
	}
	info.Setup.Record = ""
	if _, warnings = serverInfoSays(info, "", "", "0.53.0", now); len(warnings) != 2 || fixText(warnings[0].fixes) != "run the server's setup, with the server's address in place of {server}:\n$ devopsy @{server}: --server-setup\n" {
		t.Errorf("never set up, locally: %+v", warnings)
	}

	// Items one --server-setup fixes are each said, the command offered once after the last of
	// them, each still its own warning with its fix in --json; a line with a fix of its own (a
	// missing plugin, whose refusal stops nothing) keeps it under it.
	info = healthy()
	info.Setup = setUp("")
	info.Setup.Record = ""
	info.Setup.Files[0].InSync, info.Setup.Files[1].InSync = false, false
	info.Setup.Firewall = &setup.FirewallFact{State: setup.FirewallLoad}
	info.Setup.Refusals = []setup.Refusal{{Item: "Docker", Message: "Docker has no compose plugin", Fix: "install Docker's compose plugin", Stops: setup.RefusalPlugins}}
	out, warnings = serverInfoSays(info, "vm1", "vm1:", "0.53.0", now)
	want := "  setup       warning: never set up by devopsy: --upgrade applies nothing here\n" +
		"              warning: Docker: Docker has no compose plugin\n              | to fix it:\n              | install Docker's compose plugin\n" +
		"              warning: kernel settings: /etc/sysctl.d/90-devopsy-net.conf differs from what devopsy writes\n" +
		"              warning: mounts drop-in: /etc/systemd/system/docker.service.d/devopsy-mounts.conf differs from what devopsy writes\n" +
		"              warning: metadata firewall: containers reach the cloud's metadata services"
	if !strings.Contains(out, want) || strings.Count(out, "$ devopsy @vm1: --server-setup") != 1 ||
		!strings.Contains(out[strings.Index(out, "metadata firewall"):], "\n              | to fix it:\n              | run the server's setup:\n              | $ devopsy @vm1: --server-setup\n") {
		t.Errorf("the setup's one fix, once:\n%s", out)
	}
	if len(warnings) != 5 || slices.ContainsFunc(warnings, func(w said) bool { return len(w.fixes) != 1 }) {
		t.Errorf("each warning with its own fix: %+v", warnings)
	}

	// Docker yet to take daemon.json: the restart it needs and the parts it takes, then what
	// does it. With no reboot asked for it waits for whoever restarts Docker, a warning; with
	// the reboot the setup asked for, the reboot does it and nothing is lost by waiting, a line
	// beside the reboot's own warning. --server-setup restarts it sooner either way, a hint.
	for _, reboot := range []bool{false, true} {
		info = healthy()
		info.Setup = setUp("")
		info.Setup.Pending, info.Setup.PendingParts, info.Setup.Reboot = true, []string{"live-restore"}, reboot
		info.RebootRequired, info.RebootPackages = reboot, []string{"devopsy"}
		out, warnings = serverInfoSays(info, "vm1", "vm1:", "0.53.0", now)
		detail, warned := "it waits for Docker's next restart, whoever makes it", 1
		if reboot {
			detail = "nothing is lost by waiting: the reboot the server needs (/run/reboot-required) does it"
		}
		// A warning's detail after a bar, a note's a line of its row.
		want := "warning: Docker: needs a restart to take daemon.json (live-restore)\n              | " + detail + "\n              | to restart Docker sooner:\n              | $ devopsy @vm1: --server-setup\n"
		if reboot {
			want = "Docker: needs a restart to take daemon.json (live-restore)\n              " + detail + "\n              | to restart Docker sooner:\n              | $ devopsy @vm1: --server-setup\n"
		}
		n := 0
		for _, w := range warnings {
			if !w.note {
				n++
			}
		}
		if !strings.Contains(out, want) || n != warned || reboot != strings.Contains(out, "W0004: the server needs a reboot\n              | /run/reboot-required, for devopsy\n") {
			t.Errorf("pending, reboot %v: %d warnings %+v\n%s", reboot, n, warnings, out)
		}
	}

	// A kernel without AppArmor is said, not warned: nothing to install.
	info = healthy()
	info.Docker.Security, info.AppArmor, info.AppArmorParser = []string{"seccomp"}, false, false
	out, warnings = serverInfoSays(info, "vm1", "vm1:", "0.53.0", now)
	if len(warnings) != 0 || !strings.Contains(out, "security: seccomp (no AppArmor in this kernel)") {
		t.Errorf("no AppArmor in the kernel: %+v\n%s", warnings, out)
	}

	// Without flock every lock reads held: no environment is busy, its
	// mark warned (review).
	info = healthy()
	info.Missing = []string{"flock"}
	info.Environments[1].Status += "busy\npartial\t" + remote.IncompleteLine("2026-10-27 11:00:00", "db", remote.IncompleteImport, "the import was cut", "")
	out, warnings = serverInfoSays(info, "vm1", "vm1:", "0.53.0", now)
	if len(warnings) != 2 || !strings.Contains(warnings[1].msg, "the import of db did not complete") || strings.Contains(out, "an operation running") {
		t.Errorf("no flock: %+v\n%s", warnings, out)
	}

	// Every problem of an environment is warned, as --status says each,
	// a warning of its own (its message tagged, as devopsy's own lines
	// are), each with the --status that shows them, said once after the
	// last.
	info = healthy()
	info.Environments = append(info.Environments, remote.Environment{Path: "shop/dev", Status: "none\t20261027110000\npartial\t" + remote.IncompleteLine("2026-10-27 11:00:00", "vm1:prod", remote.IncompleteCopy, "the copy was cut", "")})
	out, warnings = serverInfoSays(info, "vm1", "vm1:", "0.53.0", now)
	if len(warnings) != 2 || strings.Contains(warnings[0].msg+warnings[1].msg, "\n") || len(warnings[0].fixes) != 1 || len(warnings[1].fixes) != 1 ||
		strings.Count(out, "warning: ") != 2 || strings.Count(out, "$ devopsy @vm1:dev --status") != 1 {
		t.Errorf("two problems of shop/dev, a warning each with its fix said once: %+v\n%s", warnings, out)
	}
}

// saysWords says whether out, a report a section of which wraps its prose, holds want's
// words in a row, whatever the spaces, line breaks and bars between them.
func saysWords(out, want string) bool {
	return strings.Contains(strings.Join(strings.Fields(unbarred(out)), " "), strings.Join(strings.Fields(want), " "))
}

// unbarred is out without the bar (report.BarMark) a line starts with after its spaces: a
// warning's detail, wrapped, goes on after one.
func unbarred(out string) string {
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		if rest, ok := strings.CutPrefix(strings.TrimLeft(l, " "), report.BarMark); ok {
			lines[i] = rest
		}
	}
	return strings.Join(lines, "\n")
}

// said is a warning --server-info shows, or a note (said with its
// fixes, never warned).
type said struct {
	msg   string
	fixes []report.Remedy
	note  bool
}

// serverInfoSays is serverInfoReport's entries as --server-info shows
// them, uncolored, and its warnings and notes, each its lines.
func serverInfoSays(info remote.ServerInfo, host, ref, local string, now time.Time) (string, []said) {
	es := serverInfoReport(info, host, ref, local, now)
	var b strings.Builder
	// Unwrapped: what wraps is the formatter's to test (TestEntryTableSections), a line's
	// words this one's.
	tab := newEntryTable(&b, style{})
	tab.width = 1 << 20
	tab.print(es)
	var ws []said
	for _, e := range es {
		if e.Level == remote.StatusWarning || len(e.Remedies) > 0 {
			ws = append(ws, said{strings.Join(e.Lines, "\n"), e.Remedies, e.Level != remote.StatusWarning})
		}
	}
	return b.String(), ws
}

// fixText is fixes as one text, the commands after their words.
func fixText(fixes []report.Remedy) string {
	var b strings.Builder
	for _, f := range fixes {
		b.WriteString(f.Text + "\n")
		for _, c := range f.Cmds {
			b.WriteString("$ " + c + "\n")
		}
	}
	return b.String()
}

// firstWrite as a command's stdout, the way a session's facts reach it:
// exec.Cmd copies into it with io.Copy, which prefers a ReadFrom to Write.
func TestFirstWriteAsCommandStdout(t *testing.T) {
	t.Parallel()
	out := &firstWrite{}
	before := time.Now()
	cmd := exec.Command("echo", "hello")
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if out.at.Before(before) || out.at.After(time.Now()) {
		t.Errorf("first write at %v, want since %v", out.at, before)
	}
	if got := out.buf.Bytes(); string(got) != "hello\n" {
		t.Errorf("output %q", got)
	}
}

// --server-info end to end against the fake ssh: the server's facts
// read there, its environments and their state, a role, the warnings
// and exit 3, as text and as JSON.
func TestServerInfo(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	// A first release that failed.
	write(t, filepath.Join(s.root, "shop", "dev", "releases", "19990101000000", remote.FailedFile), "", 0o644)
	// An instance's environment, and what is no environment.
	if err := os.MkdirAll(filepath.Join(s.root, "shop", "eu", "prod", "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.root, "shop", "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	// What a --destroy cut off while removing an environment left (review): no environment,
	// said as what a --destroy run again resumes. Its pid is none a system gives.
	if err := os.MkdirAll(filepath.Join(s.root, "shop", "old.rm.999999999", "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "bin")
	// Ubuntu 26.04's tail is uutils', which the scripts use as GNU's: no
	// tool missing (review).
	write(t, filepath.Join(bin, "tail"), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'tail (uutils coreutils) 0.2.2'; exit 0; fi\nexec /usr/bin/tail \"$@\"\n", 0o755)
	write(t, filepath.Join(bin, "timedatectl"), "#!/bin/sh\nprintf 'NTP=yes\\nNTPSynchronized=no\\n'\n", 0o755)
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
case "$1 $2" in
  "info --format") echo '{"ServerVersion":"29.9.1","Driver":"overlayfs","DriverStatus":[["driver-type","io.containerd.snapshotter.v1"]],"DockerRootDir":"/var/lib/docker","SecurityOptions":["name=apparmor"],"CgroupVersion":"2","LoggingDriver":"local"}'; exit 0 ;;
  "compose version") echo 5.5.0; exit 0 ;;
  "ps -aq") echo c1; echo c2; echo gone; exit 0 ;;
  # A container gone since ps: inspect prints the others, then fails
  # (review: every container was dropped then).
  "inspect --format") echo 'running 0 - sha256:t2 "0001-01-01T00:00:00Z" {"com.docker.compose.project":"traefik-prod","com.docker.compose.service":"traefik","devopsy.role":"proxy","devopsy.export.BASE_DOMAIN":"vm1.example.com"}'
    echo 'restarting 0 - sha256:t2 "0001-01-01T00:00:00Z" {"com.docker.compose.project":"shop-prod","com.docker.compose.service":"db"}'
    # A release's container of an environment removed by hand: compose worked in the root.
    echo 'exited 0 - sha256:t2 "2026-01-01T00:00:00Z" {"com.docker.compose.project":"shop-gone","com.docker.compose.service":"web","com.docker.compose.project.working_dir":"`+s.root+`/shop/gone/releases/1/code"}'
    echo 'Error response from daemon: No such container: gone' >&2; exit 1 ;;
  # Counted, --server-info sizes nothing of Docker's but its images.
  "system df"|"buildx ls") echo "docker $*: not for --server-info" >&2; exit 9 ;;
  "image ls") echo 'sha256:t1 busybox:1.37 4.26MB'; exit 0 ;;
  "volume ls") exit 0 ;;
esac
exec "$(dirname "$DOCKER_LOG")/bin/docker" "$@"
`, 0o755)
	// The host's own files are a host root of the test's: no systemd, nothing set up.
	host := t.TempDir()
	out, code := s.run([]string{"PATH=" + bin + ":" + filepath.Join(filepath.Dir(s.root), "bin") + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}, "@devopsy@one:", "--server-info")
	for _, want := range []string{
		"@devopsy@one:\n",
		"  releases    " + s.root,
		"containerd: /var/lib/containerd",
		"  docker      29.9.1, compose 5.5.0, buildx 0.38.2, containerd image store (overlayfs), cgroup v2",
		"  disks       /  ",
		"  roles       traefik-prod: proxy, exports: BASE_DOMAIN=vm1.example.com\n",
		"  shop        project uid ",
		"\n  ├─ dev      not released yet\n  │           warning: nothing live: 19990101000000 failed\n  │           | in shop's checkout:\n  │           | $ devopsy @devopsy@one:dev --status\n",
		// An instance's environments under its name, a level down.
		"\n  ├─ eu\n  │  └─ prod  not released yet\n",
		"\n  └─ prod     released just now by ",
		"\n              warning: db restarting\n",
		// The server's clock, taken last and compared on arrival.
		"clock: not synchronized, ",
		"$ timedatectl timesync-status",
		// The setup as --server-setup judges it, with its fixes: no systemd here refuses every
		// step, so --server-setup is offered only past that refusal, once after the last line
		// it fixes. A server never set up says the first setup records the login it runs as, its
		// warnings after that fact.
		"  setup       no deploy user recorded yet: the first --server-setup records the login it runs as",
		"\n\n              warning: never set up by devopsy: --upgrade applies nothing here\n",
		"(its instance's credentials)\n              | to fix it:\n              | fix what refuses every step of the setup first, then run --server-setup\n",
		"              warning: Docker: systemd is not this host's init",
		"              warning: daemon.json: logs: none, devopsy's",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in (%d):\n%s", want, code, out)
		}
	}
	// The environment's uid after its containers: on the same line, or wrapped to the next one
	// past a long name of the operator's host in "released ... by" (a CI runner's), at the
	// values' column, past the tree's guides.
	if !regexp.MustCompile(`0 of 1 running(  |\n[ │]+)uid `).MatchString(out) {
		t.Errorf("no uid after prod's containers in (%d):\n%s", code, out)
	}
	for _, want := range []string{
		"\nleftovers\n",
		"  images      busybox:1.37  4.3 MB\n              no release holds it, nor any container uses it\n              | remove it once nothing needs it, on the server:\n              | $ devopsy @devopsy@one: --shell-host\n              | $ docker rmi busybox:1.37",
		"\n  ├─ gone     gone, no environment and no uid claim on the server, and left: containers web (exited)\n",
		"\n  ├─ old      a --destroy cut off while it removed it left old.rm.999999999, 0 B\n  │           | in shop's checkout, run the destroy again, which finishes it:\n  │           | $ devopsy @devopsy@one:old --destroy",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in (%d):\n%s", want, code, out)
		}
	}
	if code != serverInfoWarned || strings.Contains(out, "shop/notes") || strings.Contains(out, "old.rm.999999999  ") || strings.Contains(out, "has no tail") {
		t.Errorf("exit %d:\n%s", code, out)
	}
	// The fake ssh shares this clock: no first byte seen reads as days off.
	if strings.Contains(out, "days ahead") {
		t.Errorf("clock offset:\n%s", out)
	}
	// It left nothing of its own in the release root.
	if m, _ := filepath.Glob(filepath.Join(s.root, ".devopsy-reflink.*")); len(m) > 0 {
		t.Errorf("left %v", m)
	}
	// --json: the facts and what it shows of them, each warning with its
	// fixes, alone on the output (nothing said around it) and exit 3.
	out, code = s.run([]string{"PATH=" + bin + ":" + filepath.Join(filepath.Dir(s.root), "bin") + ":/usr/bin:/bin"}, "@devopsy@one:", "--server-info", "--json")
	var r serverReport
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("--json (%d): %v:\n%s", code, err, out)
	}
	var fixes []string
	for _, e := range r.Entries {
		// An environment's warning in JSON: its section, its project, its key and the cells of its row.
		if e.Level == remote.StatusWarning && e.Section == "projects" && e.Group == "shop" && e.Key == "dev" {
			for _, f := range e.Remedies {
				fixes = append(fixes, f.Cmds...)
			}
		}
	}
	if code != serverInfoWarned || !r.Attention || r.Server != "devopsy@one:" || r.Facts.Root != s.root || len(r.Facts.Environments) == 0 ||
		r.Facts.GC == nil || len(r.Facts.Images) != 1 || len(r.Facts.Removing) != 1 ||
		!slices.Contains(fixes, "devopsy @devopsy@one:dev --status") ||
		!slices.ContainsFunc(r.Entries, func(e remote.StatusEntry) bool {
			return e.Group == "shop" && e.Key == "prod" && len(e.Cells) == 4 && e.Cells[1] == "0 of 1 running"
		}) {
		t.Errorf("--json (%d): %+v", code, r)
	}

	// Without a target, the Linux server it runs on, the same facts read
	// in process; refused elsewhere (macOS: CI runs both).
	out, code = s.run([]string{"PATH=" + bin + ":" + filepath.Join(filepath.Dir(s.root), "bin") + ":/usr/bin:/bin"}, "--server-info")
	if runtime.GOOS != "linux" {
		if code != 1 || !strings.Contains(out, "reads the Linux server it runs on, and this is "+runtime.GOOS) || !strings.Contains(out, "name the server before it (@vm1:, say)") || strings.Contains(out, "this machine (") {
			t.Errorf("not on Linux: exit %d:\n%s", code, out)
		}
		return
	}
	for _, want := range []string{
		"this machine (",
		"  releases    " + s.root,
		"  roles       traefik-prod: proxy, exports: BASE_DOMAIN=vm1.example.com\n",
		"\n  ├─ dev      not released yet\n  │           warning: nothing live: 19990101000000 failed\n",
		"$ cd " + filepath.Join(s.root, "shop", "dev", "current") + " && devopsy --status",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("local: no %q in (%d):\n%s", want, code, out)
		}
	}
	if code != serverInfoWarned {
		t.Errorf("local: exit %d:\n%s", code, out)
	}
}

// Environments are found as the scripts reach them, through links too:
// a project or an environment moved to another disk and linked back
// (review).
func TestServerInfoEnvironments(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	root, elsewhere := filepath.Join(tmp, "root"), filepath.Join(tmp, "data")
	for _, d := range []string{
		filepath.Join(elsewhere, "shop", "prod", "releases"),
		filepath.Join(elsewhere, "blog-prod", "releases"),
		filepath.Join(root, "blog"),
		filepath.Join(root, "app", "prod", "releases"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(elsewhere, "shop"), filepath.Join(root, "shop")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(elsewhere, "blog-prod"), filepath.Join(root, "blog", "prod")); err != nil {
		t.Fatal(err)
	}
	paths := func(envs []remote.Environment, err error) []string {
		if err != nil {
			t.Error(err)
		}
		var got []string
		for _, e := range envs {
			got = append(got, e.Path)
		}
		return got
	}
	if got := paths(environments(root, nil, nil, ownedByMe)); !slices.Equal(got, []string{"app/prod", "blog/prod", "shop/prod"}) {
		t.Errorf("environments: %v", got)
	}
	// A root not made yet (a server before its first release) holds none.
	if got := paths(environments(filepath.Join(tmp, "none"), nil, nil, ownedByMe)); len(got) != 0 {
		t.Errorf("no root: %v", got)
	}
	// A directory it cannot read is unknown, never none: what it read comes with the error,
	// which --server-info says. Root reads it all the same.
	if os.Getuid() != 0 {
		blog := filepath.Join(root, "blog")
		if err := os.Chmod(blog, 0); err != nil {
			t.Fatal(err)
		}
		envs, err := environments(root, nil, nil, ownedByMe)
		if err := os.Chmod(blog, 0o755); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range envs {
			got = append(got, e.Path)
		}
		if err == nil || !strings.Contains(err.Error(), blog) || !slices.Equal(got, []string{"app/prod", "shop/prod"}) {
			t.Errorf("an unreadable project: %v, %v", got, err)
		}
	}
	// A link to no directory that a uid claim names an environment under (a project's or an
	// environment's disk not mounted) is unknown, never none: an environment there would read
	// as gone, and --server-info would offer to remove what is left of it, its uid claim's file
	// included. What it read comes with the error. One no claim names is a stray link, skipped:
	// the root's top level is by default the deploy user's home.
	for _, l := range []string{filepath.Join(root, "wiki"), filepath.Join(root, "app", "stage")} {
		if err := os.Symlink(filepath.Join(elsewhere, "gone"), l); err != nil {
			t.Fatal(err)
		}
	}
	if got := paths(environments(root, nil, nil, ownedByMe)); !slices.Equal(got, []string{"app/prod", "blog/prod", "shop/prod"}) {
		t.Errorf("stray links to no directory: %v", got)
	}
	for _, c := range []struct {
		claim uids.Owner
		link  string
	}{{uids.Owner{Project: "wiki", Env: "prod"}, filepath.Join(root, "wiki")}, {uids.Owner{Project: "app", Env: "stage"}, filepath.Join(root, "app", "stage")}} {
		claims := uids.StoreAt(root)
		if _, err := claims.Lookup(c.claim); err != nil {
			t.Fatal(err)
		}
		if envs, err := environments(root, nil, nil, ownedByMe); err == nil || !strings.Contains(err.Error(), c.link+" links to no directory") || len(envs) != 3 {
			t.Errorf("a link to no directory a claim names: %v, %v", envs, err)
		}
		if err := os.Remove(filepath.Join(claims.Dir, c.claim.String())); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(c.link); err != nil {
			t.Fatal(err)
		}
	}
	// A project user's tree is never the deploy user's to read, a link there least of all:
	// its environments come from what that user reads (--door-read), and nothing of the
	// deploy user's is walked through a link the project user put there.
	secret := filepath.Join(t.TempDir(), "deploy-only")
	if err := os.MkdirAll(filepath.Join(secret, "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(root, "app", "stolen")); err != nil {
		t.Fatal(err)
	}
	asked := ""
	var got []string
	envs, _ := environments(root, map[string]string{filepath.Join(root, "app"): "devopsy-app"}, func(user, tree string) []remote.Environment {
		asked = user + " " + tree
		return []remote.Environment{{Path: "app/prod", Status: "as its user\n"}}
	}, ownedByMe)
	for _, e := range envs {
		got = append(got, e.Path+"="+e.Status)
	}
	if asked != "devopsy-app "+filepath.Join(root, "app") || !slices.Contains(got, "app/prod=as its user\n") || slices.ContainsFunc(got, func(g string) bool { return strings.HasPrefix(g, "app/stolen") }) {
		t.Errorf("a project user's tree (asked %q): %v", asked, got)
	}
	// A project user's tree outside the release root, in its own home by default, is read too.
	tree := filepath.Join(t.TempDir(), "devopsy-shop", "shop")
	got = paths(environments(root, map[string]string{tree: "devopsy-shop"}, func(user, tree string) []remote.Environment {
		return []remote.Environment{{Path: "shop/prod", Status: "as " + user + "\n"}}
	}, ownedByMe))
	if !slices.Contains(got, "app/prod") || !slices.Contains(got, "shop/prod") {
		t.Errorf("a project user's tree in its own home: %v", got)
	}
}

// A project user's report is its project's: another directory in its tree, and a claim of
// another project, are none of its environments, since the door releases nothing else for it.
// A claim that does not read stays, said as any is.
func TestServerInfoOwnView(t *testing.T) {
	t.Parallel()
	info := remote.ServerInfo{
		Environments: []remote.Environment{{Path: "shop/prod"}, {Path: "shop/eu/prod"}, {Path: "blog/prod"}},
		UIDs: []remote.UIDClaim{
			{Owner: "env:shop:prod", UID: 1}, {Owner: "project:shop:eu", UID: 2}, {Owner: "project:blog", UID: 3},
			{Name: "x", Bad: "not a claim"},
		},
	}
	ownView(&info, "devopsy-shop")
	var paths, owners []string
	for _, e := range info.Environments {
		paths = append(paths, e.Path)
	}
	for _, c := range info.UIDs {
		owners = append(owners, cmp.Or(c.Owner, c.Name))
	}
	if info.ProjectUser != "devopsy-shop" || !slices.Equal(paths, []string{"shop/prod", "shop/eu/prod"}) || !slices.Equal(owners, []string{"env:shop:prod", "project:shop:eu", "x"}) {
		t.Errorf("own view: %q, %q, %q", info.ProjectUser, paths, owners)
	}
}

// What a project user's read answers for its tree is that user's to write: only an
// environment of its project, under names devopsy gives, is listed, since an admin's
// --server-info offers a command with it.
func TestEnvPathIn(t *testing.T) {
	t.Parallel()
	for path, ok := range map[string]bool{
		"shop/prod": true, "shop/eu/prod": true, "shop/stage-2": true, "shop/Stage-2": false, "shop/stage.2": false,
		"blog/prod": false, "shop": false, "shop/a/b/c": false, "shop/prod$(touch x)": false,
		"shop/prod;id": false, "shop/it's": false, "shop/../blog": false, "shop/EU/prod": false, "shop/-x": false,
	} {
		if envPathIn("shop", path) != ok {
			t.Errorf("%q: %v", path, !ok)
		}
	}
}

// --server-info's help and docs/servers.md name every container trouble
// it warns about (containerTrouble), dead and exited on an error too.
func TestServerInfoDocsNameContainerTroubles(t *testing.T) {
	t.Parallel()
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "servers.md"))
	if err != nil {
		t.Fatal(err)
	}
	for where, text := range map[string]string{
		"--server-info's help": cli.RemoteCommandHelp["--server-info"],
		"docs/servers.md":      string(doc),
	} {
		text = strings.Join(strings.Fields(text), " ")
		for _, trouble := range []string{containerTrouble("dead", "", 0), "exited"} {
			if !strings.Contains(text, trouble) {
				t.Errorf("%s does not say a container %s warns", where, trouble)
			}
		}
	}
}

// The command a hint offers to copy for an environment on this machine quotes its path when
// a shell would read any of it: the path is a project user's to name, and a copy must run
// cd and --status, nothing it adds.
func TestStatusHintQuotesItsPath(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]string{
		"shop/prod":          "cd /srv/shop/prod/current && devopsy --status",
		"shop/prod;rm -rf ~": "cd '/srv/shop/prod;rm -rf ~/current' && devopsy --status",
		"shop/it's":          `cd '/srv/shop/it'\''s/current' && devopsy --status`,
	} {
		if got := statusHint("", "/srv", remote.Environment{Path: path}).Cmds; len(got) != 1 || got[0] != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
	// On a server, the address it offers quotes the environment the same way.
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	for _, env := range []string{"prod$(touch ran)", "prod;touch ran", "it's"} {
		cmds := statusHint("vm1", "/srv", remote.Environment{Path: "shop/" + env}).Cmds
		if len(cmds) != 1 {
			t.Fatalf("%q: commands %q", env, cmds)
		}
		// The command as a shell reads it, devopsy printing its arguments.
		sh := exec.Command("sh", "-c", `devopsy() { printf '%s\n' "$@"; }`+"\n"+cmds[0])
		sh.Dir = dir
		out, err := sh.CombinedOutput()
		if want := "@vm1:" + env + "\n--status\n"; err != nil || string(out) != want || fileExists(marker) {
			t.Errorf("%q: the offered command %q gives a shell %q (%v, ran what the name holds: %v), want %q", env, cmds[0], out, err, fileExists(marker), want)
		}
		os.Remove(marker)
	}
}

// --server-info offers a project user's environment's --status as that user, from the
// project's checkout, never `cd <tree> && devopsy --status` for whoever reads it on the
// server, the deploy user: devopsy there would load that user's project and run its programs
// (the env capability, a status capability) with the deploy user's Docker socket, and whether
// the warning shows is that user's to choose, its state lines being its own read's answer.
// The environment's user is the deploy user's devopsy's to set, never the read's.
func TestServerInfoOffersNoStatusInAProjectUsersTree(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	tree := filepath.Join(root, "shop")
	info := remote.ServerInfo{Version: "0.53.0", Root: root}
	// As serverFacts lists them: the tree read as its user, who answers a first release
	// that failed, which --server-info warns of.
	envs, err := environments(root, map[string]string{tree: "devopsy-shop"}, func(user, tree string) []remote.Environment {
		return []remote.Environment{{Path: "shop/prod", Status: "none\t20261027110000\n", User: ""}}
	}, ownedByMe)
	if err != nil {
		t.Fatal(err)
	}
	info.Environments = envs
	_, warnings := serverInfoSays(info, "", "", "0.53.0", time.Now())
	warned := false
	for _, w := range warnings {
		// The environment's warning, under its row: the one offering its --status.
		if !strings.Contains(fixText(w.fixes), "--status") {
			continue
		}
		warned = true
		for _, f := range w.fixes {
			for _, c := range f.Cmds {
				if strings.HasPrefix(c, "cd "+filepath.Join(tree, "prod", "current")+" ") && strings.Contains(c, "devopsy") {
					t.Errorf("offered to whoever reads --server-info on the server, the deploy user: %s", c)
				}
				if c != "devopsy @devopsy-shop@{host}:prod --status" {
					t.Errorf("offered for a project user's environment: %s", c)
				}
			}
		}
	}
	if !warned {
		t.Fatalf("the control: no warning of shop/prod: %+v", warnings)
	}
}

// Asked of a server, the address offered names the project user on that server.
func TestStatusHintNamesTheProjectUser(t *testing.T) {
	t.Parallel()
	for host, want := range map[string]string{"devopsy@vm1": "devopsy @devopsy-shop@vm1:prod --status", "vm1": "devopsy @devopsy-shop@vm1:prod --status"} {
		if got := statusHint(host, "/srv", remote.Environment{Path: "shop/prod", User: "devopsy-shop"}).Cmds; len(got) != 1 || got[0] != want {
			t.Errorf("%s: %q, want %q", host, got, want)
		}
	}
}

// --server-info gives up on a project user's read of its tree that does not answer in time
// (treeEnvironments, doorAnswer), its environments left out and the rest of the server's facts
// still coming: that read runs as the project user, on files it writes, and a FIFO where an
// environment's state file goes blocks it on its open. The read's own bound is a second
// here; the test's, the behavior's, ten.
//
// Not parallel: it sets PATH, for a sudo that never answers.
func TestServerInfoWaitsForNoProjectUsersRead(t *testing.T) {
	bin := t.TempDir()
	pid := filepath.Join(bin, "pid")
	if err := testfile.Write(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\n"+testfile.Waits+"echo $$ >"+pid+"\nwaitEnd "+bin+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	tree := filepath.Join(t.TempDir(), "shop")
	done, ended := make(chan []remote.Environment, 1), make(chan struct{})
	go func() { done <- treeEnvironments("devopsy-shop", tree, time.Second); close(ended) }()
	// The read that never answers goes with the test, whatever came of it.
	t.Cleanup(func() {
		data, _ := os.ReadFile(pid)
		if p, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
			_ = syscall.Kill(p, syscall.SIGKILL)
		}
		select {
		case <-ended:
		case <-time.After(startWait):
		}
	})
	select {
	case envs := <-done:
		if len(envs) != 0 {
			t.Errorf("a read that never answered gave environments: %v", envs)
		}
	case <-time.After(10 * time.Second):
		t.Error("--server-info still waits for a project user's read that never answers")
	}
}

// Once --project-users remove took a project user's entry, the deploy user still never walks
// that user's tree in the release root, which remove keeps: whose a directory is comes from
// its owner (owned), never from the door's list alone. Else remote.EnvStatus would read its
// files with no bound (a FIFO where a release's record goes), follow its links, and statusHint
// offer `cd <tree>/<environment>/current && devopsy --status`, devopsy running what that user
// wrote. The tree here is the test's own user's, so owned names it another's.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv), where the door's entries are.
func TestServerInfoReadsNoTreeOfARemovedProjectUser(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DEVOPSY_HOME", home)
	root := t.TempDir()
	tree := filepath.Join(root, "shop")
	if err := os.MkdirAll(filepath.Join(tree, "prod", "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(home, "config.yaml"), "door:\n  space: "+t.TempDir()+"\n", 0o600)
	entry := filepath.Join(remote.DoorDir(), "users", "devopsy-shop.yaml")
	write(t, entry, "project: shop\ntree: "+tree+"\n", 0o600)
	// walk is --server-info's list: how many trees it asked their user for, and the
	// environments the deploy user read itself.
	walk := func() (asked int, own []string) {
		owned := func(p string) bool { return p != tree }
		envs, err := environments(root, doorTrees(root), func(string, string) []remote.Environment { asked++; return nil }, owned)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range envs {
			if e.User == "" {
				own = append(own, e.Path)
			}
		}
		return asked, own
	}
	// The control: with its entry, the tree is read as its user alone.
	if asked, own := walk(); asked != 1 || len(own) != 0 {
		t.Fatalf("with its entry: %d trees asked of their user, the deploy user read %v", asked, own)
	}
	d, err := remote.ServerDoor()
	if err != nil {
		t.Fatal(err)
	}
	if code := removeProjectUser(d, "shop", "devopsy-shop", entry, func(string) error { return nil }); code != 0 {
		t.Fatalf("remove: exit %d", code)
	}
	if _, own := walk(); len(own) != 0 {
		t.Errorf("after --project-users remove, the deploy user reads the tree its Unix user still owns: %v", own)
	}
}

// setUp is a server's setup as devopsy left it, every item devopsy's, the release root's
// action rootAction.
func setUp(rootAction string) *setup.Facts {
	f := &setup.Facts{Root: "/home/devopsy", RootAction: rootAction, Record: "/home/devopsy/.config/devopsy/server.yaml",
		Files: []setup.FileFact{{Item: setup.ItemSysctls, Path: setup.SysctlFile, InSync: true}, {Item: setup.ItemMounts, Path: setup.MountsDropIn, InSync: true},
			{Item: setup.ItemDeployUser, Path: setup.DeployUserFile, InSync: true}}}
	for _, p := range setup.Parts {
		f.Parts = append(f.Parts, setup.PartFact{Name: p.Name, State: setup.InSync, Observed: p.Want, Want: p.Want})
	}
	for _, c := range setup.Sysctls {
		f.Sysctls = append(f.Sysctls, setup.SysctlFact{Key: c.Key, Live: c.Min, Min: c.Min})
	}
	return f
}

// A tool the server lacks is said once, as --server-info says every tool it needs: the
// setup's facts carry the required ones' refusal too, which says nothing more.
func TestServerInfoSaysAMissingToolOnce(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	info := remote.ServerInfo{Version: "0.53.0", Root: "/home/devopsy", NTP: "yes", Missing: []string{"tar"}}
	info.Setup = setUp("")
	if r := toolsRefusalOf([]string{"tar"}); r != nil {
		info.Setup.Refusals = []setup.Refusal{*r}
	}
	_, warnings := serverInfoSays(info, "vm1", "vm1:", "0.53.0", now)
	var tar []string
	for _, w := range warnings {
		if !w.note && strings.Contains(w.msg, "tar") {
			tar = append(tar, w.msg)
		}
	}
	if len(tar) != 1 {
		t.Errorf("a missing tar warned %d times: %q", len(tar), tar)
	}
}

// A disk's mount is the highest directory above a path on it still on its filesystem, its
// links resolved first: a disk's row leads with it.
func TestMountPoint(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	devOf := func(p string) uint64 {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return uint64(fi.Sys().(*syscall.Stat_t).Dev)
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{dir, link} {
		m := mountPoint(p, devOf(p))
		if m == "" || !strings.HasPrefix(real+"/", strings.TrimSuffix(m, "/")+"/") || devOf(m) != devOf(p) || (m != "/" && devOf(filepath.Dir(m)) == devOf(p)) {
			t.Errorf("%s: mount %q", p, m)
		}
	}
	if m := mountPoint("/", devOf("/")); m != "/" {
		t.Errorf("/: %q", m)
	}
}

// releasedAt is a server with environments at paths, each released, and
// claims for owners, uid 100 on.
func releasedAt(paths []string, owners ...string) remote.ServerInfo {
	info := remote.ServerInfo{Version: "0.53.0", Root: "/home/devopsy", Keep: 5, MaxKeep: 5, SnapshotMaxKeep: 5, UIDsDir: "/home/devopsy/.config/devopsy/uids"}
	for _, p := range paths {
		info.Environments = append(info.Environments, remote.Environment{Path: p,
			Status: "release\t20261027115000\t{\"mode\":\"build\",\"time\":\"2026-10-27T11:50:00Z\",\"by\":\"ana\"}\nkept\t1\nsynced\t\n"})
	}
	for i, o := range owners {
		info.UIDs = append(info.UIDs, remote.UIDClaim{Owner: o, UID: uint32(100 + i), Name: strings.ReplaceAll(o, ":", "_")})
	}
	return info
}

// childAt is where in out the line of a project's environment or instance named name starts,
// right under its project (a node of its tree), -1 for none.
func childAt(out, name string) int {
	if loc := regexp.MustCompile(`\n  [├└]─ ` + regexp.QuoteMeta(name) + ` `).FindStringIndex(out); loc != nil {
		return loc[0]
	}
	return -1
}

// reportAt is info's report as print lays it out, at its real width.
func reportAt(info remote.ServerInfo) string {
	es := serverInfoReport(info, "vm1", "vm1:", "0.53.0", time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC))
	var b bytes.Buffer
	newEntryTable(&b, style{}).print(es)
	return b.String()
}

// An environment named as its project (shop/shop) is a row of its own under the project,
// with or without a project uid claim on the heading: a heading is marked, never taken from a
// key that is the project's name.
func TestServerInfoEnvironmentNamedAsItsProject(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	info := remote.ServerInfo{Environments: []remote.Environment{{Path: "shop/prod"}, {Path: "shop/shop"}}}
	for name, claims := range map[string][]remote.UIDClaim{
		"no project claim": nil,
		"a project claim":  {{Owner: "project:shop", UID: 1000001}},
	} {
		info.UIDs = claims
		out, _ := serverInfoSays(info, "vm1", "vm1:", "0.1.0", now)
		_, projects, _ := strings.Cut(out, "\nprojects\n")
		rows := 0
		for _, l := range strings.Split(projects, "\n") {
			if childAt("\n"+l, "shop") == 0 {
				rows++
			}
		}
		if rows != 1 {
			t.Errorf("%s: shop/shop has no row of its own under shop:\n%s", name, projects)
		}
	}
}

// A disk that did not read is named by its paths, once, with no mount it never read.
func TestDiskUnreadNamesItsPathOnce(t *testing.T) {
	t.Parallel()
	u := judgeDisk(remote.Disk{Paths: []string{"releases=/srv"}, Error: "stat /srv: permission denied"}, "", "vm1:")
	if u.line != "releases /srv: stat /srv: permission denied" {
		t.Errorf("a disk unread: %q", u.line)
	}
}

// A full disk that holds nothing devopsy removes (no Docker data, no snapshots) says to see
// what fills it: through a shell on the server from the operator's machine, and with no
// command on the server itself (ref ""), whose reader is in a shell there already, as every
// command run on the server is offered (onServerRemedy).
func TestFullDiskOpensAShellOnlyFromTheOperator(t *testing.T) {
	t.Parallel()
	full := remote.Disk{Paths: []string{"/=/"}, Mount: "/", Type: "ext4", Size: 100e9, Used: 97e9, Free: 3e9}
	if u := judgeDisk(full, "", "vm1:"); len(u.fixes) != 1 || !slices.Equal(u.fixes[0].Cmds, []string{"devopsy @vm1: --shell-host"}) {
		t.Errorf("from the operator's machine: %+v", u.fixes)
	}
	if u := judgeDisk(full, "", ""); u.warn == "" || len(u.fixes) != 1 || len(u.fixes[0].Cmds) != 0 {
		t.Errorf("on the server itself, a shell on it offered: %+v", u.fixes)
	}
}

// A project's rows go by name, what is left of a gone environment (its claim alone here)
// among the live ones.
func TestServerInfoProjectRowsByName(t *testing.T) {
	t.Parallel()
	out := reportAt(releasedAt([]string{"shop/a", "shop/z"}, "project:shop", "env:shop:a", "env:shop:m", "env:shop:z"))
	a, m, z := childAt(out, "a"), childAt(out, "m"), childAt(out, "z")
	if a < 0 || m < 0 || z < 0 || !(a < m && m < z) {
		t.Errorf("rows not in order a, m, z:\n%s", out)
	}
}

// Projects and environments sort as people count: ignoring case, the digits in a name by
// their number (pr-7 before pr-24), in one order for both.
func TestNamesSortNaturally(t *testing.T) {
	t.Parallel()
	names := []string{"prod", "pr-24", "Pr-10", "pr-7", "pr-007b", "a2", "a10", "a"}
	slices.SortFunc(names, byName)
	if want := []string{"a", "a2", "a10", "pr-7", "pr-007b", "Pr-10", "pr-24", "prod"}; !slices.Equal(names, want) {
		t.Errorf("sorted: %v, want %v", names, want)
	}
	out := reportAt(releasedAt([]string{"shop/pr-24", "shop/pr-7", "app10/prod", "app9/prod"}))
	if a, b, c, d := strings.Index(out, "\n  app9"), strings.Index(out, "\n  app10"), childAt(out, "pr-7"), childAt(out, "pr-24"); !(a >= 0 && a < b && c >= 0 && c < d) {
		t.Errorf("projects and rows not in their number's order:\n%s", out)
	}
}

// A project uid claim left is removed as any claim is, through --shell-host on the server.
func TestServerInfoProjectClaimLeftIsRemovedOnTheServer(t *testing.T) {
	t.Parallel()
	// blog's project claim is left: no environment of it holds a claim.
	info := releasedAt([]string{"shop/prod"}, "project:shop", "env:shop:prod", "project:blog")
	es := serverInfoReport(info, "vm1", "vm1:", "0.53.0", time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC))
	found := false
	for _, e := range es {
		if e.Group != "blog" || !strings.Contains(strings.Join(e.Lines, " "), "uid claim") {
			continue
		}
		found = true
		cmds := fixText(e.Remedies)
		if !strings.Contains(cmds, "$ devopsy @vm1: --shell-host\n$ rm ") {
			t.Errorf("project:blog's claim left offers its rm without --shell-host, as an environment's claim does not:\n%s", cmds)
		}
	}
	if !found {
		t.Fatalf("no line of project:blog's claim left in:\n%+v", es)
	}
}

// projectUserInfo is info as a project user's own --server-info reads it (serverFacts): its
// docker the door's, no claims directory of its own, its claims the door's answer, each named
// by its owner (parseUIDClaims).
func projectUserInfo(paths []string, owners ...string) remote.ServerInfo {
	info := releasedAt(paths)
	info.ProjectUser, info.UIDsDir, info.Docker.Door = "devopsy-shop", "", true
	for i, o := range owners {
		info.UIDs = append(info.UIDs, remote.UIDClaim{Owner: o, UID: uint32(100 + i), Name: o})
	}
	return info
}

// A project user's report says its uids as the admin's does, and every claim left, but offers
// no claim's removal: the claims directory is the deploy user's, closed to it.
func TestServerInfoProjectUserClaims(t *testing.T) {
	t.Parallel()
	// eu/prod is live; eu/staging is gone with its claim left, and shop's own project claim
	// is left too, no environment of shop's own holding one.
	info := projectUserInfo([]string{"shop/eu/prod"}, "project:shop:eu", "env:shop:eu:prod", "env:shop:eu:staging", "project:shop")
	out := reportAt(info)
	if !strings.Contains(out, "project uid 100") || !strings.Contains(out, "uid 101") {
		t.Errorf("a project user's report misses its instance's project uid or its environment's uid:\n%s", out)
	}
	es := serverInfoReport(info, "vm1", "devopsy-shop@vm1:", "0.53.0", time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC))
	for _, uid := range []string{"102", "103"} {
		said := false
		for _, e := range es {
			said = said || strings.Contains(strings.Join(e.Lines, " "), "uid claim "+uid+" is left")
		}
		if !said {
			t.Errorf("the claim of uid %s left is not said:\n%s", uid, out)
		}
	}
	for _, e := range es {
		if cmds := fixText(e.Remedies); strings.Contains(cmds, "$ rm ") {
			t.Errorf("a project user is offered a claim's removal: %v\n%s", e.Lines, cmds)
		}
	}
}

// The door not answering a project user's claims is a warning of the claims unread, with no
// removal offered and no uid shown as if none were claimed.
func TestServerInfoProjectUserClaimsUnread(t *testing.T) {
	t.Parallel()
	info := projectUserInfo([]string{"shop/prod"})
	info.UIDs = []remote.UIDClaim{{Bad: "the door gave none: exit status 2"}}
	warned := false
	for _, e := range serverInfoReport(info, "vm1", "devopsy-shop@vm1:", "0.53.0", time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)) {
		if e.Key != "uids" {
			continue
		}
		warned = e.Level == remote.StatusWarning && strings.Contains(e.Lines[0], "the door gave none")
		if len(e.Remedies) > 0 {
			t.Errorf("claims the door did not answer offer %s", fixText(e.Remedies))
		}
	}
	if !warned {
		t.Error("claims the door did not answer are no warning")
	}
}

// Every uid claim is said somewhere: one whose environment has no row and that is not judged
// left (a project user's tree that answered nothing, an environment that did not read) is a
// row of its project.
func TestServerInfoEveryClaimIsSaid(t *testing.T) {
	t.Parallel()
	door := releasedAt([]string{"shop/prod"}, "env:shop:prod", "env:web:prod")
	door.DoorProjects = []string{"web"}
	unread := releasedAt([]string{"shop/prod"}, "env:shop:prod", "env:blog:prod")
	unread.EnvironmentsUnread = "open /home/devopsy/blog: permission denied"
	for name, info := range map[string]remote.ServerInfo{"a project user's tree unanswered": door, "an environment unread": unread} {
		if out := reportAt(info); !strings.Contains(out, "uid 101") && !strings.Contains(out, " 101 ") {
			t.Errorf("%s: the claim of uid 101 is said nowhere:\n%s", name, out)
		}
	}
}

// The warning for one proxy without the other reads the proxy the server's own daemon's
// containers get, config.json's proxies.default: an entry for another daemon (a tcp:// one the
// deploy user builds on) gives this server's containers nothing.
func TestServerInfoProxyWarningReadsThisDaemonsEntry(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	other := []remote.ClientProxy{{For: "tcp://build.example.com:2376", File: "/home/devopsy/.docker/config.json", Proxy: "http://proxy.example.com:3128", NoProxy: "localhost,127.0.0.1,::1"}}
	warned := func(daemon, words string) bool {
		info := healthyServerInfo()
		info.Docker.Proxy, info.Docker.ClientProxies = daemon, other
		_, ws := serverInfoSays(info, "vm1", "vm1:", "0.53.0", now)
		for _, w := range ws {
			if !w.note && strings.Contains(w.msg, words) {
				return true
			}
		}
		return false
	}
	if warned("", "Docker's daemon none") {
		t.Error("a proxy for another daemon alone, and no proxy on this server: warned that its daemon has none")
	}
	if !warned("http://proxy.example.com:3128", "containers get none") {
		t.Error("a proxied daemon whose containers get a proxy only on another daemon: no warning that they get none")
	}
}

// docs/servers.md names every field --server-info's --json entries carry
// beyond the level, key, lines and fixes it says in words: a script
// reading them meets none the docs leave out.
func TestServerInfoDocsNameEveryEntryField(t *testing.T) {
	t.Parallel()
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "servers.md"))
	if err != nil {
		t.Fatal(err)
	}
	// What every entry has, which the docs say in words (its level, key,
	// lines and fixes).
	plain := map[string]bool{"level": true, "key": true, "lines": true, "remedies": true}
	ty := reflect.TypeOf(remote.StatusEntry{})
	for i := range ty.NumField() {
		name, _, _ := strings.Cut(ty.Field(i).Tag.Get("json"), ",")
		if !plain[name] && !strings.Contains(string(doc), "`"+name+"`") {
			t.Errorf("docs/servers.md names no `%s`, a field of --server-info --json's entries", name)
		}
	}
}

// A child environment is a branch of its parent's row when its parent is here: the
// environment of its project and instance released for the address the child's release names
// as its parent's, or, when its last sync was from that parent, the environment of that
// address's part on this server as the sync found it, however the server was spelled. A
// parent elsewhere, a sync that found it on another server, another project's environment of
// that address and a loop nest nothing, the parent said in words.
func TestServerInfoChildrenUnderParents(t *testing.T) {
	t.Parallel()
	st := func(target, parent, synced string) string {
		s := "release\t20261027115000\t{\"mode\":\"build\",\"time\":\"2026-10-27T11:50:00Z\",\"by\":\"ana\"}\nkept\t1\nsynced\t\ntarget\t" + target + "\n"
		if parent != "" {
			s += "parent\t" + parent + "\n"
		}
		if synced != "" {
			s += "synced-from\t" + synced + "\n"
		}
		return s
	}
	info := releasedAt(nil)
	info.Environments = []remote.Environment{
		{Path: "shop/prod", Status: st("vm1:prod", "", "")},
		{Path: "shop/stage", Status: st("vm1:stage", "vm1:prod", "")},
		{Path: "shop/pr-7", Status: st("vm1:pr-7", "vm1:stage", "")},
		{Path: "shop/qa", Status: st("vm1.example.com:qa", "vm1.example.com:prod", "vm1.example.com:prod\tsame")},
		{Path: "shop/demo", Status: st("vm1:demo", "vm1:prod", "vm1:prod\tother")},
		{Path: "shop/dev", Status: st("vm1:dev", "vm2:prod", "")},
		{Path: "shop/x", Status: st("vm1:x", "vm1:y", "")},
		{Path: "shop/y", Status: st("vm1:y", "vm1:x", "")},
		{Path: "shop/eu/prod", Status: st("vm1:eu/prod", "", "")},
		{Path: "shop/eu/stage", Status: st("vm1:eu/stage", "vm1:eu/prod", "")},
		{Path: "blog/prod", Status: st("vm1:prod", "", "")},
		{Path: "blog/stage", Status: st("vm1:stage", "vm1:prod", "")},
	}
	out := reportAt(info)
	want := `
projects
--------

  blog
  └─ prod         released 10 min ago by ana
     └─ stage     released 10 min ago by ana

  shop
  ├─ demo         released 10 min ago by ana
  │               parent @vm1:prod
  ├─ dev          released 10 min ago by ana
  │               parent @vm2:prod
  ├─ eu
  │  └─ prod      released 10 min ago by ana
  │     └─ stage  released 10 min ago by ana
  ├─ prod         released 10 min ago by ana
  │  ├─ qa        released 10 min ago by ana
  │  └─ stage     released 10 min ago by ana
  │     └─ pr-7   released 10 min ago by ana
  ├─ x            released 10 min ago by ana
  │               parent @vm1:y
  └─ y            released 10 min ago by ana
                  parent @vm1:x
`
	if i := strings.Index(out, "\nprojects\n"); i < 0 || out[i:] != want {
		t.Errorf("got:%s\nwant:%s", out[max(i, 0):], want)
	}
}

// An environment's state lines give its release's address and its parent's from devopsy's own
// lines of devopsy-target.env, above the imports, as every other reader of a release's place
// does (remote.PlaceIn), and each only as an address: a line an import brought under one of
// those names is none of them (a release of no child writes no DEVOPSY_PARENT_TARGET, so an
// import of that name lands), and a config's env may set either to any words. So
// --server-info lists as a child only an environment whose release devopsy made for a parent.
func TestStatusReadsAReleasesPlaceAboveItsImports(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	released := func(env, own, imports string) {
		base := filepath.Join(root, "shop", env)
		rel := filepath.Join(base, "releases", "20261214101500")
		if err := os.MkdirAll(filepath.Join(rel, remote.CodeDir, cli.ProjectDirName), 0o755); err != nil {
			t.Fatal(err)
		}
		own = "COMPOSE_PROJECT_NAME='shop-" + env + "'\nDEVOPSY_PROJECT='shop'\nDEVOPSY_INSTANCE=''\nDEVOPSY_ENVIRONMENT='" + env + "'\nDEVOPSY_TARGET='vm1:" + env + "'\n" + own
		if imports != "" {
			own += remote.ImportedMarker + "\n" + imports
		}
		write(t, filepath.Join(rel, remote.TargetEnvFile), own, 0o644)
		if err := os.Symlink(filepath.Join("releases", "20261214101500", remote.CodeDir), filepath.Join(base, "current")); err != nil {
			t.Fatal(err)
		}
	}
	released("prod", "", "")
	// What a label devopsy.import.DEVOPSY_PARENT_TARGET brings.
	released("stage", "", "DEVOPSY_PARENT_TARGET='vm1:prod'\n")
	// What a config's env sets, words that are no address.
	released("dev", "DEVOPSY_PARENT_TARGET='vm1:prod --destroy'\n", "")
	// The control: a child's own line is read.
	released("pr-7", "DEVOPSY_PARENT_TARGET='vm1:prod'\n", "")

	envs, err := projectEnvironments(root, filepath.Join(root, "shop"))
	if err != nil || len(envs) != 4 {
		t.Fatalf("the environments of shop: %v, %+v", err, envs)
	}
	for _, e := range envs {
		h, env := parseStatus(e.Status), filepath.Base(e.Path)
		if want := "vm1:" + env; h.target != want {
			t.Errorf("%s: its release's address read as %q, want its own line's, %q:\n%s", e.Path, h.target, want, e.Status)
		}
		if want := map[string]string{"pr-7": "vm1:prod"}[env]; h.parent != want {
			t.Errorf("%s: its parent read as %q, want %q:\n%s", e.Path, h.parent, want, e.Status)
		}
	}
	if up := envParents(envs); len(up) != 1 || up["shop/pr-7"] != "prod" {
		t.Errorf("--server-info nests %v, want pr-7 alone under prod: the others have no line of devopsy's naming a parent's address", up)
	}
}

// --server-info offers the setup as the fix for an sshd behind the door's drop-in only where
// the setup reloads it, on a host whose init is systemd: on another, that command reloads
// nothing, and the warning it was offered for stays, run after run.
func TestServerInfoOffersNoReloadTheSetupCannotDo(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	old := listeningSSHD(t, host, bin)
	noSystemd(t, host, bin)
	if out, _ := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes"); !fileExists(filepath.Join(host, remote.DoorSSHDropIn)) {
		t.Fatalf("a first setup with no systemd put no drop-in:\n%s", out)
	}
	// The rest set up by hand, as the project-users topic says for such a host: the space named
	// in the deploy user's config, which the setup refuses to add there.
	if err := os.MkdirAll(space, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, configFile(s), readString(configFile(s))+"\ndoor:\n  space: "+space+"\n", 0o644)
	old()
	info, _ := s.run(nil, "@devopsy@one:", "--server-info")
	// The control: --server-info sees the sshd behind the drop-in.
	i := strings.Index(info, remote.SSHDBehindMsg)
	if i < 0 {
		t.Fatalf("the control, --server-info with sshd behind the drop-in:\n%s", info)
	}
	// That warning's own entry, up to the blank line after it.
	entry, _, _ := strings.Cut(info[i:], "\n\n")
	if !strings.Contains(entry, "$ devopsy @devopsy@one: --project-users setup") {
		return
	}
	// The fix offered, run as offered.
	fixed, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if sshdReloads(host) == 0 {
		t.Errorf("--server-info offers the setup to reload an sshd behind the drop-in, which on a host with no systemd reloads nothing:\n%s\nthe setup (%d):\n%s", entry, code, fixed)
	}
}

// piecesReadRun is the docker call of the door's pieces' read (remote.DoorPiecesRead) in a
// fake docker's log, its first line alone, the rest being its script: "" when the log has none.
func piecesReadRun(docker string) string {
	// The read's own words, which the pieces' run (remote.DoorPiecesScript) does not hold.
	i := strings.Index(docker, "echo "+remote.DoorSSHDNone+"\n")
	if i < 0 {
		return ""
	}
	j := strings.LastIndex(docker[:i], " chroot /host ")
	if j < 0 {
		return ""
	}
	return docker[strings.LastIndex(docker[:j], "\n")+1 : j]
}

// Only the setup's read of the door's pieces holds SYS_ADMIN and has sshd check devopsy's
// drop-in in a mount namespace: --server-info reads the pieces as root without either, since it
// decides nothing by the check (a root run gets what it needs and nothing more, hostRun), and
// --project-users add's read is the same call.
func TestServerInfoReadsThePiecesWithNoCheckOfTheDropIn(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes"); code != 0 {
		t.Fatalf("the setup (%d):\n%s", code, out)
	}
	// The drop-in edited by hand: its text differs, which the setup's read has sshd check.
	drop := filepath.Join(host, remote.DoorSSHDropIn)
	write(t, drop, readString(drop)+"# edited\n", 0o644)
	// Each mount namespace made is counted on the host.
	unshared := filepath.Join(host, "unshared")
	replaceFake(t, filepath.Join(bin, "unshare"), "#!/bin/sh\necho unshare >>"+remote.Quote(unshared)+"\n"+strings.TrimPrefix(readString(filepath.Join(bin, "unshare")), "#!/bin/sh\n"))
	// The control: the setup's facts read the pieces with SYS_ADMIN, and the check runs.
	s.logs()
	f := doorFactsOf(t, s)
	docker, _ := s.logs()
	if run := piecesReadRun(docker); !f.DropInTakes || !strings.Contains(run, " --cap-add SYS_ADMIN ") || readString(unshared) == "" {
		t.Fatalf("the control, the setup's facts over an edited drop-in (takes %v, namespaces made %q):\n%s", f.DropInTakes, readString(unshared), run)
	}
	replaceFake(t, unshared, "")
	out, code := s.run(nil, "@devopsy@one:", "--server-info")
	docker, _ = s.logs()
	run := piecesReadRun(docker)
	// The control: the pieces read as root, and said to differ.
	if run == "" || !strings.Contains(out, "the door's pieces on the host differ from this devopsy's") {
		t.Fatalf("the control, the pieces read and said to differ (%d):\n%s\n%s", code, out, run)
	}
	if strings.Contains(run, " --cap-add SYS_ADMIN ") {
		t.Errorf("--server-info's read of the door's pieces holds SYS_ADMIN, for a check whose verdict it drops:\n%s", run)
	}
	if readString(unshared) != "" {
		t.Errorf("--server-info's read of the door's pieces made a mount namespace and had sshd check devopsy's drop-in, for a verdict it drops:\n%s", out)
	}
}
