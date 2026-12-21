package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/howto"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/testfile"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// setupServer is newSyncSetup's server with a host root (remote.HostRootEnv) for
// --server-setup: systemd, Docker as this host's docker.service (docker-info.json), the live
// buffers low, and fakes of systemctl (a restart takes docker-info.after, a new
// InvocationID; devopsy-firewall.service's start runs the loader, its result kept in fwresult
// until the unit runs again, as systemd keeps it; a mount unit's file is what fragment.<unit>
// says, none for a unit no test names), dockerd, sysctl, iptables and flock.
func setupServer(t *testing.T) (*syncSetup, string) {
	t.Helper()
	s := newSyncSetup(t)
	// A fresh server: no release root yet.
	if err := os.Remove(s.root); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Dir(s.root)
	host, bin := filepath.Join(tmp, "host"), filepath.Join(tmp, "bin")
	name, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(host, "run", "systemd", "system", ".keep"), "", 0o644)
	// Every host has a /tmp, where the drop-in's check mounts its copy.
	if err := os.MkdirAll(filepath.Join(host, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(host, "invocation"), "inv1\n", 0o644)
	// The kernel's defaults, each below devopsy's.
	for _, c := range setup.Sysctls {
		live := "212992\n"
		if c.Min == 1 {
			live = "0\n"
		}
		write(t, filepath.Join(host, setup.SysctlPath(c.Key)), live, 0o644)
	}
	write(t, filepath.Join(host, "docker-info.json"), `{"Name":"`+name+`","LoggingDriver":"json-file","LiveRestoreEnabled":false,"DockerRootDir":"/var/lib/docker","SecurityOptions":["name=seccomp"]}`, 0o644)
	write(t, filepath.Join(host, "docker-info.after"), `{"Name":"`+name+`","LoggingDriver":"local","LiveRestoreEnabled":true,"DockerRootDir":"/var/lib/docker","DefaultAddressPools":[{"Base":"172.16.0.0/12","Size":24},{"Base":"192.168.0.0/16","Size":24}]}`, 0o644)
	write(t, filepath.Join(bin, "systemctl"), `#!/bin/sh
h=$DEVOPSY_INTERNAL_HOST_ROOT
echo "systemctl $*" >>"$h/systemctl.log"
case "$*" in
  "show -p ActiveState --value docker.service") cat "$h/active-state" 2>/dev/null || echo active ;;
  "show -p InvocationID --value docker.service") cat "$h/invocation" ;;
  # docker.service's cgroup, there under the host root's cgroups (remote.FirewallCgroupRootEnv).
  "show -p ControlGroup --value docker.service") echo /system.slice/docker.service ;;
  # The unit's state while a restart is waited for, as a test writes it (state, result).
  "show -p ActiveState,Result,InvocationID docker.service")
    echo "ActiveState=$(cat "$h/state" 2>/dev/null || echo active)"
    echo "Result=$(cat "$h/result" 2>/dev/null || echo success)"
    echo "InvocationID=$(cat "$h/invocation")" ;;
  # The unit's command, as a test writes it in execstart.
  "show -p ExecStart --value docker.service") [ ! -f "$h/execstart" ] || cat "$h/execstart" ;;
  # FAKE_RESTART_STUCK: a restart queued that never comes; FAKE_RESTART_DOWN: one that takes
  # Docker down for good; FAKE_RESTART_FAILS: one whose start systemd refuses, the unit failed
  # with that result.
  "restart --no-block docker.service")
    [ -z "${FAKE_RESTART_FAILS:-}" ] || { : >"$h/docker-down"; echo failed >"$h/state"; echo "$FAKE_RESTART_FAILS" >"$h/result"; exit 0; }
    [ -z "${FAKE_RESTART_DOWN:-}" ] || : >"$h/docker-down"
    [ -n "${FAKE_RESTART_STUCK:-}${FAKE_RESTART_DOWN:-}" ] || { echo inv2 >"$h/invocation"; cp "$h/docker-info.after" "$h/docker-info.json"; } ;;
`+firewallUnitFake+shutdownUnitsFake+`
  # A mount unit enabled and started: linked, and its Where= mounted with its options in the
  # host root's proc/mounts.
  "enable --quiet --now "*.mount)
    f="$h/etc/systemd/system/$4"
    mkdir -p "$h/etc/systemd/system/local-fs.target.wants" "$h/proc"
    ln -sfn "/etc/systemd/system/$4" "$h/etc/systemd/system/local-fs.target.wants/$4"
    echo "/dev/vda1 $(sed -n 's/^Where=//p' "$f") ext4 rw,$(sed -n 's/^Options=bind,//p' "$f"),relatime 0 0" >>"$h/proc/mounts" ;;
  "enable --quiet devopsy-proc.service")
    mkdir -p "$h/etc/systemd/system/sysinit.target.wants"
    ln -sfn /etc/systemd/system/devopsy-proc.service "$h/etc/systemd/system/sysinit.target.wants/devopsy-proc.service" ;;
  # /proc remounted as its unit says, every other proc line on /proc dropped.
  "restart devopsy-proc.service")
    g=$(sed -n 's/.*gid=\([0-9]*\).*/\1/p' "$h/etc/systemd/system/devopsy-proc.service")
    mkdir -p "$h/proc"
    { grep -v ' /proc proc ' "$h/proc/mounts" 2>/dev/null || :; echo "proc /proc proc rw,nosuid,nodev,noexec,relatime,gid=$g,hidepid=invisible 0 0"; } >"$h/proc/mounts.new"
    mv "$h/proc/mounts.new" "$h/proc/mounts" ;;
  # polkit there when the host root says so.
  "show -p LoadState --value polkit.service") cat "$h/polkit" 2>/dev/null || echo not-found ;;
  # A mount unit's file as a test writes it in fragment.<unit> (fails: systemctl answers
  # nothing), else none, as systemd answers for a unit it has no file of.
  "show -p FragmentPath --value "*.mount)
    f="$h/fragment.$5"
    [ "$(cat "$f" 2>/dev/null)" != fails ] || exit 1
    [ ! -f "$f" ] || cat "$f" ;;
esac
`, 0o755)
	write(t, filepath.Join(bin, "dockerd"), "#!/bin/sh\necho 'configuration OK'\n", 0o755)
	// iptables as the firewall's run uses it, its state in the host root: fw.<cmd>.chain what
	// a restore loaded, fw.<cmd>.jumps the rules inserted in the built-in chains, as
	// "<table> <chain> <rule>"; each call logged in iptables.log, its wait for xtables' lock
	// aside.
	for _, c := range []string{"iptables", "ip6tables"} {
		write(t, filepath.Join(bin, c), `#!/bin/sh
[ "$1" != -w ] || shift 2
s=$DEVOPSY_INTERNAL_HOST_ROOT/fw.$(basename "$0")
echo "$(basename "$0") $*" >>"$DEVOPSY_INTERNAL_HOST_ROOT/iptables.log"
touch "$s.jumps"
t=$2 op=$3 c=${4:-}
shift $(($# < 4 ? $# : 4))
case $op in
  -I) shift; r="$t $c $*"; { echo "$r"; grep -vxF "$r" "$s.jumps"; } >"$s.new" || :; mv "$s.new" "$s.jumps" ;;
  -D) r="$t $c $*"; grep -qxF "$r" "$s.jumps" || exit 1; grep -vxF "$r" "$s.jumps" >"$s.new" || :; mv "$s.new" "$s.jumps" ;;
  -S)
    rules() { [ ! -e "$s.chain" ] || awk -v t="$t" -v c="${1:-}" '/^\*/ { in_t = substr($0, 2) == t } in_t && /^-A / && (c == "" || $2 == c)' "$s.chain"; }
    # A cgroup's path printed quoted, as iptables -S prints it.
    jumps() { awk -v t="$t" -v c="${1:-}" '$1 == t && (c == "" || $2 == c) { $1 = "-A"; print }' "$s.jumps" | sed 's/--path \([^ ]*\)/--path "\1"/'; }
    case ${c:-} in
      PREROUTING|OUTPUT) echo "-P $c ACCEPT"; jumps "$c" ;;
      "") echo "-P PREROUTING ACCEPT"; jumps; rules ;;
      *) grep -q "^:$c " "$s.chain" 2>/dev/null || exit 1; rules "$c" ;;
    esac ;;
  -F) ;;
  -X) rm -f "$s.chain" ;;
esac
`, 0o755)
		write(t, filepath.Join(bin, c+"-restore"), "#!/bin/sh\ncat >\"$DEVOPSY_INTERNAL_HOST_ROOT/fw.$(basename \"$0\" -restore).chain\"\n", 0o755)
	}
	// The activity log's tools (activityFakes), and the host's chown where the tests' PATH
	// misses it (macOS keeps it in /usr/sbin).
	for name, text := range activityFakes {
		write(t, filepath.Join(bin, name), text, 0o755)
	}
	if !fileExists("/usr/bin/chown") && !fileExists("/bin/chown") {
		if err := os.Symlink("/usr/sbin/chown", filepath.Join(bin, "chown")); err != nil {
			t.Fatal(err)
		}
	}
	// The door's groups, in the host root's etc/group, by name or number, groupadd's in the
	// range no login has; usermod -aG adds a member there.
	write(t, filepath.Join(bin, "getent"), "#!/bin/sh\nawk -F: -v k=\"$2\" '$1 == k || $3 == k { print; f = 1 } END { exit !f }' \"$DEVOPSY_INTERNAL_HOST_ROOT/etc/group\" 2>/dev/null\n", 0o755)
	write(t, filepath.Join(bin, "usermod"), "#!/bin/sh\nf=$DEVOPSY_INTERNAL_HOST_ROOT/etc/group\nawk -F: -v OFS=: -v g=\"$2\" -v u=\"$3\" '$1 == g { $4 = ($4 == \"\" ? u : $4 \",\" u) } { print }' \"$f\" >\"$f.new\" && mv \"$f.new\" \"$f\"\n", 0o755)
	write(t, filepath.Join(bin, "groupadd"), "#!/bin/sh\nmkdir -p \"$DEVOPSY_INTERNAL_HOST_ROOT/etc\"\ntouch \"$DEVOPSY_INTERNAL_HOST_ROOT/etc/group\"\necho \"$2:x:$((61000 + $(wc -l <\"$DEVOPSY_INTERNAL_HOST_ROOT/etc/group\" 2>/dev/null || echo 0) + 1)):\" >>\"$DEVOPSY_INTERNAL_HOST_ROOT/etc/group\"\n", 0o755)
	if err := testfile.Flock(bin); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(bin, "sysctl"), "#!/bin/sh\nk=${2%%=*}\necho \"${2#*=}\" >\"$DEVOPSY_INTERNAL_HOST_ROOT/proc/sys/$(echo \"$k\" | tr . /)\"\n", 0o755)
	write(t, filepath.Join(host, "sys", "fs", "cgroup", "system.slice", "docker.service", ".keep"), "", 0o644)
	s.env = append(s.env, remote.HostRootEnv+"="+host, remote.FirewallMarkEnv+"="+filepath.Join(host, remote.FirewallMark), remote.FirewallCgroupRootEnv+"="+filepath.Join(host, "sys", "fs", "cgroup"))
	return s, host
}

// shutdownUnitsFake is the case arms of a fake systemctl for the ordered shutdown's units: the
// stop's active once started (shutdown-state), the start's state as a test writes it in
// boot-state, each start of it asked logged in boot-started.
const shutdownUnitsFake = `  "is-active --quiet devopsy-shutdown.service") [ "$(cat "$h/shutdown-state" 2>/dev/null)" = active ] ;;
  "start devopsy-shutdown.service") echo active >"$h/shutdown-state" ;;
  "show -p ActiveState --value devopsy-shutdown.service") cat "$h/shutdown-state" 2>/dev/null || echo inactive ;;
  "show -p ActiveState --value devopsy-boot.service") cat "$h/boot-state" 2>/dev/null || echo inactive ;;
  "start --no-block devopsy-boot.service") echo start >>"$h/boot-started" ;;
`

// firewallUnitFake is the case arms of a fake systemctl for devopsy-firewall.service: its
// start runs the loader, as systemd's start of a oneshot does, and its
// result stays in fwresult until it runs again.
var firewallUnitFake = `  "show -p Result --value devopsy-firewall.service") cat "$h/fwresult" 2>/dev/null || echo success ;;
  "start devopsy-firewall.service")
    if FAKE_BY_UNIT=1 "$h` + remote.FirewallScript + `"; then echo success >"$h/fwresult"; else echo exit-code >"$h/fwresult"; exit 1; fi ;;
`

// The record as it is, by part.
func readRecordOf(t *testing.T, s *syncSetup) map[string]setup.Entry {
	t.Helper()
	r, exists, err := setup.ReadRecord(filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile))
	if err != nil || !exists {
		t.Fatalf("the record: %v, %v", exists, err)
	}
	return r.Daemon
}

// --server-setup --yes on a fresh server, in two sessions: the deploy user recorded, the
// release root made, every part of daemon.json put and recorded, the kernel settings' file and live
// values, the mounts drop-in, and Docker restarted with no container running, confirmed by its
// InvocationID and docker info. A second run changes nothing and opens no second session.
func TestServerSetupYes(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	me := currentLogin().name
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	for _, want := range []string{"release root", me + " is now this server's deploy user (" + setup.DeployUserFile + ")", "made the release root " + s.root, "wrote " + setup.DaemonFile + ": logs, live-restore, default-address-pools",
		"wrote " + setup.SysctlFile, "raised net.core.rmem_max to 7500000", "raised net.ipv4.ip_nonlocal_bind to 1", "wrote " + setup.MountsDropIn, "this server is set up by devopsy now"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q (%d):\n%s", want, code, out)
		}
	}
	// Set up is said once the setup is done, Docker's restart included.
	if strings.Index(out, "this server is set up by devopsy now") < strings.Index(out, "Docker restarted") {
		t.Errorf("set up said before Docker's restart:\n%s", out)
	}
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := readString(filepath.Join(host, setup.DeployUserFile)); got != setup.DeployUserText(me) {
		t.Errorf("the deploy user's record: %q", got)
	}
	d, err := setup.ParseDaemon([]byte(readString(filepath.Join(host, setup.DaemonFile))))
	if err != nil {
		t.Fatal(err)
	}
	rec := readRecordOf(t, s)
	for _, p := range setup.Parts {
		if d.Observed(p) != p.Want || rec[p.Name] != (setup.Entry{Applied: p.Want}) {
			t.Errorf("%s: %s, recorded %+v", p.Name, d.Observed(p), rec[p.Name])
		}
	}
	if l := readString(filepath.Join(host, "systemctl.log")); !strings.Contains(l, "systemctl daemon-reload\nsystemctl restart --no-block docker.service\n") {
		t.Errorf("no restart:\n%s", l)
	}
	// The marker, written before the restart was asked, holds the old id: no longer pending,
	// and no reboot asked for.
	if m := strings.Fields(readString(filepath.Join(host, setup.RestartMarker))); len(m) != 2 || m[0] != "inv1" || fileExists(filepath.Join(host, remote.RebootRequired)) {
		t.Error("the marker (the old id and this run's token), or a reboot asked, after a restart confirmed")
	}
	s.logs()
	out, code = s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if _, sessions := s.logs(); code != 0 || !strings.Contains(out, "nothing to change") || strings.Count(sessions, "\n") != 1 {
		t.Errorf("a second run (%d):\n%s\nsessions:\n%s", code, out, sessions)
	}
}

// The setup's plan, read before the question, names the login it would record as the deploy
// user: one that does not know which login @<server>: reached learns it before confirming.
func TestServerSetupPlanNamesTheUserItRecords(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	me := currentLogin().name
	out, _ := s.run(nil, "@devopsy@one:", "--server-setup")
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, setup.ItemDeployUser+" ") {
			if !strings.Contains(l, me) {
				t.Errorf("the plan's deploy user line names no user (%s): %q\n%s", me, l, out)
			}
			return
		}
	}
	t.Errorf("no deploy user line in the plan:\n%s", out)
}

// --upgrade's apply refuses to record its login where the server shows another deploy user, as
// --server-setup does, as a warning: the same two ways out from a bare record, nothing applied,
// and the upgrade itself exits 0.
func TestServerSetupApplyUpgradeRefusesWhereAnotherIsSetUp(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	me := currentLogin().name
	write(t, filepath.Join(host, "etc", "group"), "docker:x:990:"+me+",ops\n", 0o644)
	write(t, filepath.Join(host, "etc", "passwd"), loginLine(me)+"ops:x:61001:61001::/home/ops:/bin/sh\n", 0o644)
	write(t, filepath.Join(host, "home", "ops", ".config", "devopsy", setup.RecordFile), "{}\n", 0o600)
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || !strings.Contains(out, "devopsy: warning: deploy user: ops is set up on this server too") || !strings.Contains(out, "$ sudo rm /home/ops/.config/devopsy/server.yaml\n") ||
		fileExists(filepath.Join(host, setup.DeployUserFile)) || fileExists(filepath.Join(host, setup.SysctlFile)) {
		t.Errorf("--upgrade where another is set up (%d):\n%s", code, out)
	}
}

// On a server with no record that shows another deploy user (a docker member with devopsy's
// setup record alone), the setup refuses in its plan, before anything: who, and two numbered
// ways out, running it as that user or removing its bare record as root; nothing put, no
// record of either kind written.
func TestServerSetupRefusesWhereAnotherIsSetUp(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	me := currentLogin().name
	write(t, filepath.Join(host, "etc", "group"), "docker:x:990:"+me+",ops\n", 0o644)
	write(t, filepath.Join(host, "etc", "passwd"), loginLine(me)+"ops:x:61001:61001::/home/ops:/bin/sh\n", 0o644)
	write(t, filepath.Join(host, "home", "ops", ".config", "devopsy", setup.RecordFile), "{}\n", 0o600)
	out, code := s.run(nil, "@admin@one:", "--server-setup", "--yes")
	if code != 1 || !strings.Contains(out, "devopsy: error: deploy user: ops is set up on this server too (its setup record /home/ops/.config/devopsy/server.yaml): recording "+me+" as the deploy user would lock ops out") ||
		!strings.Contains(out, "devopsy: | 1. run it as ops:\ndevopsy: |    $ devopsy @ops@one: --server-setup\n") ||
		!strings.Contains(out, "devopsy: | 2. if ops was set up by mistake and holds no environments, remove its setup record as root:\ndevopsy: |    $ sudo rm /home/ops/.config/devopsy/server.yaml\n") ||
		fileExists(filepath.Join(host, setup.DeployUserFile)) || fileExists(filepath.Join(host, setup.SysctlFile)) || fileExists(filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile)) {
		t.Errorf("another deploy user set up (%d):\n%s", code, out)
	}
}

// A home the login cannot read (mode 700, as Debian makes them) is asked as root in the plan,
// the util image built for it: where that build fails, the setup refuses before the question,
// saying what it could not read, and never offers to record the login on a home it could not
// see; nothing put, no record written.
func TestServerSetupPlanRefusesWhereRootCannotRead(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root reads every home")
	}
	s, host := setupServer(t)
	me := currentLogin().name
	write(t, filepath.Join(host, "etc", "group"), "docker:x:990:"+me+",ops\n", 0o644)
	write(t, filepath.Join(host, "etc", "passwd"), loginLine(me)+"ops:x:61001:61001::/home/ops:/bin/sh\n", 0o644)
	write(t, filepath.Join(host, "home", "ops", ".devopsy-uids", "env:shop:prod"), "x\n", 0o644)
	ops := filepath.Join(host, "home", "ops")
	if err := os.Chmod(ops, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ops, 0o755) })
	out, code := s.run([]string{"FAKE_UTIL_MISSING=1", "FAIL_UTIL_BUILD=1"}, "@admin@one:", "--server-setup", "--yes")
	if code != 1 || !strings.Contains(out, "devopsy: error: deploy user: devopsy cannot tell whether ops is already this server's deploy user: its home cannot be read as "+me+", nor as root (") ||
		!strings.Contains(out, "devopsy: building devopsy's util image, to read the other docker users' homes as root\n") ||
		strings.Contains(out, "would record") || fileExists(filepath.Join(host, setup.DeployUserFile)) || fileExists(filepath.Join(host, setup.SysctlFile)) {
		t.Errorf("a home unread, the util image not built (%d):\n%s", code, out)
	}
}

// A server whose record names another deploy user refuses the setup in its first session's
// prelude, W0009 with the command itself to run again as the deploy user on the host as typed,
// before anything: no file put, no release root made, no second session.
func TestServerSetupRefusesAnotherDeployUser(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root is never checked")
	}
	s, host := setupServer(t)
	write(t, filepath.Join(host, setup.DeployUserFile), setup.DeployUserText("someone-else"), 0o644)
	s.logs()
	out, code := s.run(nil, "@admin@one:", "--server-setup", "--yes")
	if _, sessions := s.logs(); code == 0 || !strings.Contains(out, "devopsy: error: "+report.NotDeployUser.Msg()+"\n") || !strings.Contains(out, "$ devopsy @someone-else@one: --server-setup --yes\n") ||
		!strings.Contains(out, "$ "+howto.Command(howto.DeployUser)+"\n") || strings.Count(sessions, "\n") != 1 ||
		fileExists(filepath.Join(host, setup.SysctlFile)) || fileExists(s.root) || readString(filepath.Join(host, setup.DeployUserFile)) != setup.DeployUserText("someone-else") {
		t.Errorf("another deploy user (%d):\n%s\nsessions:\n%s", code, out, sessions)
	}
}

// A tool the server needs that refuses nothing (a sync's mkfifo) is warned of, never refused:
// the setup applies, their one fix, the tools topic, after the last. The door's (setfacl) are
// warned of only on a server with project users, and said not at all without one:
// --project-users add refuses without them.
func TestServerSetupWarnsOfToolsMissing(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	path := "PATH=" + pathWithout(t, bin, "setfacl", "mkfifo")
	out, code := s.run([]string{path}, "@devopsy@one:", "--server-setup", "--yes")
	// mkfifo is the last of serverTools missing here: the fix follows it, and only it.
	last := "devopsy: warning: the server has no mkfifo: no sync runs\n" +
		"devopsy: | to fix it:\ndevopsy: | install what is missing with the system's packages; this prints the steps:\ndevopsy: | $ " + howto.Command(howto.Tools) + "\n"
	if code != 0 || !strings.Contains(out, last) || strings.Contains(out, "setfacl") ||
		strings.Count(out, howto.Command(howto.Tools)) != 1 || !strings.Contains(out, "this server is set up by devopsy now") {
		t.Errorf("tools missing (%d):\n%s", code, out)
	}
	// With tar missing too, its refusal and the warnings share the fix: the tools topic is
	// offered once, after the last of them.
	out, code = s.run([]string{"PATH=" + pathWithout(t, bin, "tar", "mkfifo")}, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || !strings.Contains(out, "devopsy: error: tools: no tar in PATH, which every release needs\n") || !strings.Contains(out, last) ||
		strings.Count(out, howto.Command(howto.Tools)) != 1 {
		t.Errorf("tar and mkfifo missing (%d):\n%s", code, out)
	}
	// With a project user, the setup's facts name setfacl too.
	setupConfig(t, s, "door:\n  space: $HOME/space\n")
	write(t, filepath.Join(filepath.Dir(s.root), "home", "door", "users", "devopsy-blog.yaml"), "project: blog\n", 0o600)
	out, code = s.run([]string{path}, remote.ServerSetupFlag, "facts")
	var f setup.Facts
	if err := json.Unmarshal([]byte(out[strings.Index(out, "{"):]), &f); err != nil || code != 0 || !slices.Contains(f.Missing, "setfacl") || !slices.Contains(f.Missing, "mkfifo") {
		t.Errorf("facts with a project user (%d, %v): %v\n%s", code, err, f.Missing, out)
	}
}

// pendingRebootSaid is what follows a daemon.json Docker has yet to take, the system's restart
// flag raised: what does it, and the restart sooner.
const pendingRebootSaid = "devopsy: | nothing is lost by waiting: the reboot the server needs (/run/reboot-required) does it\ndevopsy: | to restart Docker sooner:\ndevopsy: | $ devopsy @devopsy@one: --server-setup\n"

// A value someone else set is kept with --yes and recorded so, every other key of the file
// stays, and with containers running Docker is not restarted: the restart marker holds its
// InvocationID and the system's restart flag is raised.
func TestServerSetupKeepsAndMarks(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	pools := `{"default-address-pools":[{"base":"10.200.0.0/16","size":24}]}`
	write(t, filepath.Join(host, setup.DaemonFile), `{"proxies": {"http-proxy": "http://proxy.example.com:3128"}, "default-address-pools": [{"base": "10.200.0.0/16", "size": 24}]}`, 0o644)
	out, code := s.run([]string{"FAKE_RUNNING=c1"}, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 || !strings.Contains(out, "default-address-pools: "+pools+", someone else's") || !strings.Contains(out, "devopsy: Docker is not restarted, with containers running\n") ||
		!strings.Contains(out, "devopsy: Docker needs a restart to take daemon.json (logs, live-restore)\n"+pendingRebootSaid) {
		t.Fatalf("(%d):\n%s", code, out)
	}
	// The mounts drop-in put, Docker not restarted: what it changes, and that it asks nothing.
	if !strings.Contains(out, "devopsy: Docker now waits for the release root's filesystem before it starts\ndevopsy: | this applies from Docker's next start and only matters at a boot: no restart is needed\n") {
		t.Errorf("the drop-in's words:\n%s", out)
	}
	d, _ := setup.ParseDaemon([]byte(readString(filepath.Join(host, setup.DaemonFile))))
	if p, _ := setup.PartNamed("default-address-pools"); d.Observed(p) != pools || !strings.Contains(readString(filepath.Join(host, setup.DaemonFile)), "proxy.example.com") {
		t.Errorf("daemon.json:\n%s", readString(filepath.Join(host, setup.DaemonFile)))
	}
	if rec := readRecordOf(t, s); rec["default-address-pools"] != (setup.Entry{Kept: pools}) {
		t.Errorf("recorded %+v", rec)
	}
	if strings.Contains(readString(filepath.Join(host, "systemctl.log")), "restart") || markerID(host) != "inv1" ||
		readString(filepath.Join(host, remote.RebootRequired+".pkgs")) != "devopsy\n" {
		t.Errorf("restarted, or not marked:\n%s", readString(filepath.Join(host, "systemctl.log")))
	}
	// Asked again: kept, so listed as kept; pending, Docker is still not restarted.
	if out, code := s.run([]string{"FAKE_RUNNING=c1"}, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || !strings.Contains(out, "kept by the admin") || !strings.Contains(out, "devopsy: Docker needs a restart to take daemon.json (logs, live-restore, default-address-pools)\n"+pendingRebootSaid) {
		t.Errorf("again (%d):\n%s", code, out)
	}
}

// Without a terminal and without --yes, --server-setup asks nothing and changes nothing,
// naming --yes; asked as a project user, it names the deploy user's address instead.
func TestServerSetupRefuses(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup")
	if code != 1 || !strings.Contains(out, "no terminal to ask at") || !strings.Contains(out, "$ devopsy @devopsy@one: --server-setup --yes") || fileExists(filepath.Join(host, setup.DaemonFile)) {
		t.Errorf("no terminal (%d):\n%s", code, out)
	}
	out, code = s.run([]string{"FAKE_PROJECT_HOST=one"}, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || !strings.Contains(out, "devopsy is a project user, and only the server's deploy user may set up the server") || !strings.Contains(out, "@one: --server-setup") {
		t.Errorf("as a project user (%d):\n%s", code, out)
	}
	// docker.service starts dockerd on a config file of its own: daemon.json is not what it
	// reads, so nothing is set up.
	write(t, filepath.Join(host, "execstart"), "{ path=/usr/bin/dockerd ; argv[]=/usr/bin/dockerd --config-file /srv/docker.json ; ignore_errors=no }\n", 0o644)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 1 || !strings.Contains(out, "docker.service starts dockerd with --config-file /srv/docker.json: /etc/docker/daemon.json is not what this Docker reads") || fileExists(filepath.Join(host, setup.DaemonFile)) {
		t.Errorf("another config file (%d):\n%s", code, out)
	}
	if err := os.Remove(filepath.Join(host, "execstart")); err != nil {
		t.Fatal(err)
	}
	// systemd not the host's init: refused before anything, with what it needs.
	if err := os.RemoveAll(filepath.Join(host, "run", "systemd")); err != nil {
		t.Fatal(err)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 1 || !strings.Contains(out, "systemd is not this host's init") || fileExists(filepath.Join(host, setup.DaemonFile)) {
		t.Errorf("no systemd (%d):\n%s", code, out)
	}
	// Beside it, a Docker of another host's is judged all the same, its fix said.
	write(t, filepath.Join(host, "docker-info.json"), `{"Name":"elsewhere","LoggingDriver":"json-file","LiveRestoreEnabled":false,"DockerRootDir":"/var/lib/docker"}`, 0o644)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 1 || !strings.Contains(out, "systemd is not this host's init") || !strings.Contains(out, "is not this host's docker.service (rootless, or another host's: elsewhere)") ||
		!strings.Contains(out, "unset DOCKER_HOST and DOCKER_CONTEXT") {
		t.Errorf("no systemd, another host's Docker (%d):\n%s", code, out)
	}
}

// The apply acts on an answer only while the part holds the value answered about: a replace
// puts devopsy's value, a keep records the value kept, and a value changed since it was asked
// is left unrecorded, said, to be asked at the next run.
func TestServerSetupApplyAnswers(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	pools := `{"default-address-pools":[{"base":"10.200.0.0/16","size":24}]}`
	daemon := filepath.Join(host, setup.DaemonFile)
	write(t, daemon, pools, 0o644)
	part, _ := setup.PartNamed("default-address-pools")
	observed := func() string {
		d, _ := setup.ParseDaemon([]byte(readString(daemon)))
		return d.Observed(part)
	}
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--keep", part.Name+"="+setup.Digest(`{"default-address-pools":[]}`))
	if code != 0 || !strings.Contains(out, "changed since it was asked about") || observed() != pools {
		t.Errorf("a stale keep (%d):\n%s", code, out)
	}
	if _, ok := readRecordOf(t, s)[part.Name]; ok {
		t.Error("a stale answer recorded")
	}
	if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--keep", part.Name+"="+setup.Digest(pools)); code != 0 || readRecordOf(t, s)[part.Name] != (setup.Entry{Kept: pools}) {
		t.Errorf("a keep (%d):\n%s", code, out)
	}
	write(t, daemon, `{"default-address-pools":[{"base":"10.100.0.0/16","size":24}]}`, 0o644)
	other := `{"default-address-pools":[{"base":"10.100.0.0/16","size":24}]}`
	// Changed since it was read, with no answer for it: left, said, asked at the next run.
	if out, code := s.run(nil, remote.ServerSetupFlag, "apply"); code != 0 || !strings.Contains(out, "daemon.json's default-address-pools changed since it was read: left as it is, and asked at the next --server-setup") || observed() != other {
		t.Errorf("no answer (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--replace", part.Name+"="+setup.Digest(other)); code != 0 || observed() != part.Want || readRecordOf(t, s)[part.Name] != (setup.Entry{Applied: part.Want}) {
		t.Errorf("a replace (%d):\n%s", code, out)
	}
}

// The apply says every refusal the first session did not (--said names those it said, by
// their identities): one new between the two sessions (Docker gone, a tool removed) is said
// with its fix, the command of its topic's steps after the fix's text, and one already said is
// not said twice in the run.
func TestServerSetupApplySaysWhatTheFirstSessionDidNot(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		env       func(t *testing.T, host string) []string
		want, fix string
	}{
		"Docker down": {func(t *testing.T, host string) []string {
			write(t, filepath.Join(host, "docker-down"), "", 0o644)
			return nil
		}, "Docker's daemon does not answer", "install Docker, with its compose and buildx plugins, and start it; this prints the steps:\ndevopsy: | $ " + howto.Command(howto.Docker) + "\n"},
		"tar missing": {func(t *testing.T, host string) []string {
			return []string{"PATH=" + pathWithout(t, filepath.Join(filepath.Dir(host), "bin"), "tar")}
		}, "no tar in PATH", "install what is missing with the system's packages; this prints the steps:\ndevopsy: | $ " + howto.Command(howto.Tools) + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, host := setupServer(t)
			env := c.env(t, host)
			// The first session read no refusal, and so said none: its apply, as it runs it.
			out, code := s.run(env, remote.ServerSetupFlag, "apply", "--said")
			if code != 1 || !strings.Contains(out, c.want) || !strings.Contains(out, "devopsy: | "+c.fix) {
				t.Errorf("a refusal new in the apply (%d), want %q and %q:\n%s", code, c.want, c.fix, out)
			}
			// Both sessions, the refusal there in each: said once.
			if out, _ := s.run(env, "@devopsy@one:", "--server-setup", "--yes"); strings.Count(out, c.want) != 1 {
				t.Errorf("a refusal said %d times in one run:\n%s", strings.Count(out, c.want), out)
			}
		})
	}
}

// pathWithout is a PATH holding every command of bin and the test's PATH but tools, as links,
// and every release tool of serverTools but tools, so that only tools are missing whatever the
// host lacks (macOS has no setsid, and no tail answering --version without GNU's), and the
// activity log's (activityFakes).
// activityFakes are the activity log's tools as the setup's tests run them: the log's
// append-only flag kept in the host root's append-only file, which chattr +a makes and -a
// removes and lsattr reads, opening the file as e2fsprogs' does (FAKE_NOFLAG: a filesystem
// that keeps no such flag), each call to
// chattr logged in chattr.log; logrotate passes its check, and fails it with FAKE_BAD_ROTATE.
var activityFakes = map[string]string{
	"chattr": `#!/bin/sh
h=$DEVOPSY_INTERNAL_HOST_ROOT
echo "chattr $*" >>"$h/chattr.log"
[ -z "${FAKE_NOFLAG:-}" ] || { echo "chattr: Operation not supported while setting flags on $2" >&2; exit 1; }
case $1 in +a) : >"$h/append-only" ;; -a) rm -f "$h/append-only" ;; esac
`,
	"lsattr": `#!/bin/sh
[ -r "$2" ] || { echo "lsattr: Permission denied While reading flags on $2" >&2; exit 1; }
[ -z "${FAKE_NOFLAG:-}" ] || { echo "lsattr: Inappropriate ioctl for device While reading flags on $2" >&2; exit 1; }
if [ -e "$DEVOPSY_INTERNAL_HOST_ROOT/append-only" ]; then echo "-----a---------------- $2"; else echo "---------------------- $2"; fi
`,
	"logrotate": "#!/bin/sh\n[ -z \"${FAKE_BAD_ROTATE:-}\" ] || { echo \"error: $2: bad line\" >&2; exit 1; }\n",
}

func pathWithout(t *testing.T, bin string, tools ...string) string {
	t.Helper()
	path := t.TempDir()
	for _, dir := range append([]string{bin}, filepath.SplitList(os.Getenv("PATH"))...) {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if !slices.Contains(tools, e.Name()) && !fileExists(filepath.Join(path, e.Name())) {
				_ = os.Symlink(filepath.Join(dir, e.Name()), filepath.Join(path, e.Name()))
			}
		}
	}
	// Stand-ins for the host's missing ones: setsid runs its command, tail answers
	// --version and is the host's otherwise.
	stubs := map[string]string{
		"setsid": "#!/bin/sh\n[ \"$1\" != -w ] || shift\nexec \"$@\"\n",
		"tail":   "#!/bin/sh\n[ \"$1\" != --version ] || { echo 'tail (fake)'; exit 0; }\nexec /usr/bin/tail \"$@\"\n",
	}
	maps.Copy(stubs, activityFakes)
	for _, st := range serverTools {
		p := filepath.Join(path, st.name)
		if st.door || slices.Contains(tools, st.name) || (fileExists(p) && (st.name != "tail" || exec.Command(p, "--version").Run() == nil)) {
			continue
		}
		stub, ok := stubs[st.name]
		if !ok {
			t.Fatalf("this host has no %s, which the server's tests need", st.name)
		}
		// The link goes first: written through, it would change the host's own tail.
		_ = os.Remove(p)
		write(t, p, stub, 0o755)
	}
	return path
}

// A restart is refused, with nothing changed, while a release holds its environment's lock.
func TestServerSetupRestartRefusedUnderARelease(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, "releases", ".keep"), "", 0o644)
	lock, err := os.OpenFile(filepath.Join(base, ".lock"), os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--restart")
	if code != 1 || !strings.Contains(out, "Docker is not restarted under it, and nothing changed") || fileExists(filepath.Join(host, setup.DaemonFile)) || strings.Contains(readString(filepath.Join(host, "systemctl.log")), "restart") {
		t.Errorf("(%d):\n%s", code, out)
	}
}

// A restart lets go of the environments' release locks once Docker's restart is confirmed: the
// boot unit's start, which Docker's start runs, waits for them, and the rest of the run (here the
// ordered shutdown's units, put after it) needs none.
func TestServerSetupRestartLetsGoOfTheLocksOnceConfirmed(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, "releases", ".keep"), "", 0o644)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	write(t, filepath.Join(bin, "systemctl.real"), readString(filepath.Join(bin, "systemctl")), 0o755)
	replaceFake(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\n"+testfile.Waits+`h=$DEVOPSY_INTERNAL_HOST_ROOT
if [ "$*" = "start `+setup.ShutdownUnit+`" ]; then : >"$h/units-starting"; waitFor "$h/units-go"; fi
exec "$(dirname "$0")/systemctl.real" "$@"
`)
	type result struct {
		out  string
		code int
	}
	ended := make(chan result, 1)
	go func() {
		out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
		ended <- result{out, code}
	}()
	starting := false
	for deadline := time.Now().Add(startWait); time.Now().Before(deadline) && !starting; time.Sleep(10 * time.Millisecond) {
		starting = fileExists(filepath.Join(host, "units-starting"))
	}
	var busy bool
	if starting {
		var l *os.File
		var err error
		l, busy, err = tryLock(filepath.Join(base, ".lock"), os.O_CREATE|os.O_WRONLY)
		if err != nil {
			t.Error(err)
		}
		if l != nil {
			l.Close()
		}
	}
	write(t, filepath.Join(host, "units-go"), "", 0o644)
	r := <-ended
	if r.code != 0 || !strings.Contains(readString(filepath.Join(host, "systemctl.log")), "restart --no-block docker.service") || !starting {
		t.Fatalf("the setup (%d), its units started %v:\n%s", r.code, starting, r.out)
	}
	if busy {
		t.Errorf("shop/prod's release lock still held once Docker's restart was confirmed:\n%s", r.out)
	}
}

// --upgrade's apply asks nothing and restarts nothing: devopsy's parts and files put, a value
// someone else set left and said, a missing release root said and not made, Docker marked to
// take daemon.json at its next restart, and it exits 0.
func TestServerSetupApplyUpgrade(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	write(t, filepath.Join(host, setup.DaemonFile), `{"live-restore": false}`, 0o644)
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || !strings.Contains(out, "daemon.json's live-restore is someone else's value: left as it is") || !strings.Contains(out, "wrote "+setup.DaemonFile+": logs, default-address-pools") ||
		!strings.Contains(out, "is missing: --server-setup makes it the deploy user's") || fileExists(s.root) || markerID(host) != "inv1" || strings.Contains(readString(filepath.Join(host, "systemctl.log")), "restart") {
		t.Errorf("(%d):\n%s", code, out)
	}
	if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade", "--restart"); code == 0 {
		t.Errorf("--upgrade with a restart (%d):\n%s", code, out)
	}
	// A clean apply notes the devopsy that made it, a changed part left being no failure.
	if r, _, _ := setup.ReadRecord(filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile)); r.Version != binaryVersion(t) {
		t.Errorf("the record's version after a clean apply: %q", r.Version)
	}
	// What fails is a warning naming --server-setup, and the upgrade ends with 0: its binary
	// is in place; a failed apply notes no version, so the next --upgrade applies again.
	write(t, filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile), "daemon.json: {}\n", 0o600)
	if err := os.RemoveAll(filepath.Join(host, "run", "systemd")); err != nil {
		t.Fatal(err)
	}
	if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade"); code != 0 || !strings.Contains(out, "devopsy: warning: Docker: systemd is not this host's init") ||
		!strings.Contains(out, "devopsy: warning: nothing was changed\n") || !strings.Contains(out, "$ devopsy @{server}: --server-setup\n") {
		t.Errorf("--upgrade on a failure (%d):\n%s", code, out)
	}
	if r, _, _ := setup.ReadRecord(filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile)); r.Version != "" {
		t.Errorf("a version noted after a failed apply: %q", r.Version)
	}
}

// scripted answers --server-setup's questions in order, saying which it was asked.
type scripted struct {
	replaces map[string]bool
	confirms []bool
	choice   int
	asked    []string
}

func (a *scripted) replace(p setup.PartFact) (bool, error) {
	a.asked = append(a.asked, "replace "+p.Name)
	return a.replaces[p.Name], nil
}

func (a *scripted) choose(q string, details, choices []string) (int, error) {
	a.asked = append(a.asked, strings.Join(append(append([]string{q}, details...), choices...), " | "))
	return a.choice, nil
}

func (a *scripted) confirm(q string, details ...string) (bool, error) {
	a.asked = append(a.asked, strings.Join(append([]string{q}, details...), " | "))
	if len(a.confirms) == 0 {
		return false, errors.New("asked too often")
	}
	ok := a.confirms[0]
	a.confirms = a.confirms[1:]
	return ok, nil
}

// What --server-setup asks and what its apply is given: each changed part kept or replaced by
// its value's sha256, the rest confirmed once, the restart asked when daemon.json changes or
// Docker has yet to take it, --yes keeping every value and restarting only with no container
// running, and an apply whenever there is something to put, an answer, a restart or no record.
func TestPlanSetup(t *testing.T) {
	t.Parallel()
	other := `{"default-address-pools":[]}`
	facts := func(record string, running int, pending bool, states ...setup.State) setup.Facts {
		f := setup.Facts{Root: "/srv", Record: record, Running: running, Pending: pending,
			Files: []setup.FileFact{{Item: setup.ItemSysctls, InSync: true}}}
		for i, st := range states {
			// Each part as the server judges it, its decisions the model's (setup.FactOf).
			s := setup.PartState{Part: setup.Parts[i], Observed: "{}", State: st}
			switch st {
			case setup.Changed:
				s.Observed = other
			case setup.InSync:
				s.Observed, s.Entry = s.Part.Want, setup.Entry{Applied: s.Part.Want}
			case setup.Kept:
				s.Observed, s.Entry = other, setup.Entry{Kept: other}
			}
			f.Parts = append(f.Parts, setup.FactOf(s))
		}
		return f
	}
	sum := "default-address-pools=" + setup.Digest(other)
	for _, c := range []struct {
		name  string
		f     setup.Facts
		yes   bool
		ask   *scripted
		args  []string
		run   bool
		asked []string
		err   error
	}{
		{"in sync, recorded", facts("/r", 0, false, setup.InSync, setup.Kept, setup.InSync), false, &scripted{}, nil, false, nil, nil},
		{"in sync, no record yet", facts("", 0, false, setup.InSync, setup.InSync, setup.InSync), false, &scripted{}, nil, true, nil, nil},
		{"kept, replace asked, restart asked", facts("/r", 0, false, setup.InSync, setup.InSync, setup.Changed), false,
			&scripted{replaces: map[string]bool{"default-address-pools": true}, confirms: []bool{true, true}}, []string{"--replace", sum, "--restart"}, true,
			[]string{"replace default-address-pools", "apply these?", "restart Docker now? | this restarts Docker: it cuts every docker command under way | no project is released there"}, nil},
		{"kept: nothing put, no restart offered", facts("/r", 0, false, setup.InSync, setup.InSync, setup.Changed), false,
			&scripted{}, []string{"--keep", sum}, true, []string{"replace default-address-pools"}, nil},
		{"declined", facts("/r", 0, false, setup.Devopsys), false, &scripted{confirms: []bool{false}}, nil, false, []string{"apply these?"}, errDeclined},
		{"restart declined, containers cut", facts("/r", 2, false, setup.Devopsys), false, &scripted{confirms: []bool{true, false}}, nil, true,
			[]string{"apply these?", "restart Docker now? | this restarts Docker: it cuts every docker command under way and stops every container (2 running), Docker keeping none through its restart | no project is released there"}, nil},
		{"pending alone", facts("/r", 0, true, setup.InSync), false, &scripted{confirms: []bool{true}}, []string{"--restart"}, true,
			[]string{"restart Docker now? | this restarts Docker: it cuts every docker command under way | no project is released there"}, nil},
		// The restart names the projects there, and what it cuts of the project users'.
		{"restart asked, projects named", func() setup.Facts {
			f := facts("/r", 0, true, setup.InSync)
			f.Projects, f.UserProjects = []string{"shop"}, []string{"blog"}
			return f
		}(), false, &scripted{confirms: []bool{true}}, []string{"--restart"}, true,
			[]string{"restart Docker now? | this restarts Docker: it cuts every docker command under way | its projects: shop | project users' projects: blog | project users' releases are not waited for: one under way is cut by the restart"}, nil},
		// --yes passes the restart's condition, which the apply judges under its locks.
		{"--yes, no container", facts("", 0, false, setup.Devopsys, setup.InSync, setup.Changed), true, &scripted{}, []string{"--keep", sum, "--restart-idle"}, true, nil, nil},
		{"--yes, containers running", facts("/r", 1, false, setup.Devopsys), true, &scripted{}, []string{"--restart-idle"}, true, nil, nil},
		// A root chosen (facts --root) is a change confirmed with the rest, the apply told it;
		// with no step going (Docker refused), nothing is named, and the next run asks again.
		{"root chosen", func() setup.Facts { f := facts("/r", 0, false, setup.InSync); f.NamesRoot = true; return f }(), false,
			&scripted{confirms: []bool{true}}, []string{"--root", "/srv"}, true, []string{"apply these?"}, nil},
		{"root chosen, declined", func() setup.Facts { f := facts("/r", 0, false, setup.InSync); f.NamesRoot = true; return f }(), false,
			&scripted{confirms: []bool{false}}, nil, false, []string{"apply these?"}, errDeclined},
		{"root chosen, no step going", func() setup.Facts {
			f := facts("/r", 0, false, setup.InSync)
			f.NamesRoot, f.Refusals = true, []setup.Refusal{{Item: setup.RefusalDocker}}
			return f
		}(), false, &scripted{}, nil, false, nil, nil},
	} {
		args, run, err := planSetup(c.f, c.yes, c.ask)
		if !slices.Equal(args, c.args) || run != c.run || err != c.err || !slices.Equal(c.ask.asked, c.asked) {
			t.Errorf("%s: %q, run %v, %v; asked %q\nwant %q, run %v, %v; asked %q", c.name, args, run, err, c.ask.asked, c.args, c.run, c.err, c.asked)
		}
	}
}

// Where releases live is asked as a choice of the home, first, and each volume offered by its
// mount point, the config file named in the question; the answer is the root. It is asked while
// a volume is offered, the home on a volume of its own or not.
func TestAskRoot(t *testing.T) {
	t.Parallel()
	f := setup.Facts{Root: "/home/devopsy", ConfigFile: "/home/devopsy/.config/devopsy/config.yaml",
		Candidates: []setup.Candidate{{MountPoint: "/srv", Source: "/dev/sdb", FSType: "xfs", Size: 100e9, Free: 99e9},
			{MountPoint: "/mnt/vol1", Source: "/dev/sdd", FSType: "ext4", Refusal: &setup.Refusal{Item: setup.RefusalRoot, Message: "nothing mounts /mnt/vol1 at boot"}},
			{MountPoint: "/data", Source: "/dev/sdc", FSType: "ext4", Size: 50e9, Free: 49e9}}}
	for choice, want := range []string{"/home/devopsy", "/srv", "/data"} {
		ask := &scripted{choice: choice}
		root, err := askRoot(f, ask)
		if err != nil || root != want {
			t.Errorf("choice %d: %q, %v, want %q", choice, root, err, want)
		}
		if q := "where do releases live? | devopsy names a volume chosen as releases: root in /home/devopsy/.config/devopsy/config.yaml, before the first release | /mnt/vol1 (ext4 on /dev/sdd, 0 B, 0 B free), not offered: nothing mounts /mnt/vol1 at boot | /home/devopsy, the deploy user's home | /srv (xfs on /dev/sdb, 100.0 GB, 99.0 GB free) | /data (ext4 on /dev/sdc, 50.0 GB, 49.0 GB free)"; !slices.Equal(ask.asked, []string{q}) {
			t.Errorf("asked %q", ask.asked)
		}
	}
	for name, c := range map[string]struct {
		change func(*setup.Facts)
		asks   bool
	}{
		"fresh": {func(*setup.Facts) {}, true},
		// The home on a volume of its own: that volume is no candidate, the others are.
		"home on a volume": {func(f *setup.Facts) { f.Root = "/home/devopsy"; f.Candidates = f.Candidates[1:] }, true},
		"none offered":     {func(f *setup.Facts) { f.Candidates = f.Candidates[1:2] }, false},
		"no volume":        {func(f *setup.Facts) { f.Candidates = nil }, false},
	} {
		g := f
		c.change(&g)
		if g.AsksRoot() != c.asks {
			t.Errorf("%s: asks %v", name, !c.asks)
		}
	}
}

// The facts' JSON reads back as written, states by name.
func TestSetupFactsJSON(t *testing.T) {
	t.Parallel()
	f := setup.Facts{Root: "/srv", Parts: []setup.PartFact{{Name: "logs", State: setup.Devopsys, Observed: "{}", Want: setup.Parts[0].Want}}}
	data, err := json.Marshal(f)
	if err != nil || !strings.Contains(string(data), `"state":"devopsy's"`) {
		t.Fatalf("%s, %v", data, err)
	}
	var back setup.Facts
	if err := json.Unmarshal(data, &back); err != nil || back.Parts[0].State != setup.Devopsys {
		t.Errorf("%+v, %v", back, err)
	}
}

// The release root is a directory of the deploy user's: made when missing, and refused when
// it is no directory. A root --server-setup makes is refused for what needs it as it is, its
// fix the setup on the server's address, by the server's placeholder without one.
func TestReleaseRootCheck(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	write(t, file, "", 0o644)
	for _, c := range []struct {
		root, action string
		refused      bool
	}{
		{dir, "", false},
		{filepath.Join(dir, "new", "releases"), setup.RootMake, false},
		{file, "", true},
	} {
		action, refusal := releaseRootCheck(c.root, os.Getuid())
		if action != c.action || (refusal != nil) != c.refused {
			t.Errorf("%s: %q, %+v", c.root, action, refusal)
		}
	}
	for ref, want := range map[string]string{"devopsy@vm1:": "devopsy @devopsy@vm1: --server-setup", "": "devopsy @{server}: --server-setup"} {
		r := releaseRootRefusal(filepath.Join(dir, "missing", "releases"), ref)
		// The refusal carries the placeholders its command holds, which its fix then names.
		if r == nil || r.Command != want || (ref == "") != strings.Contains(fixWords(*r)[0].Text, report.ServerPlaceholder.InPlace()) {
			t.Errorf("a release root to make, ref %q: %+v", ref, r)
		}
	}
	// Root's: given by --server-setup only when empty, a fresh volume's lost+found aside, else
	// refused, so a system directory (releases: root: /usr) is never handed over; a plain
	// user's test alone can say so.
	if os.Getuid() != 0 {
		if action, refusal := releaseRootCheck("/usr", os.Getuid()); action != "" || refusal == nil || !strings.Contains(refusal.Message, "/usr is root's and holds files") {
			t.Errorf("/usr: %q, %+v", action, refusal)
		}
		empty := ""
		for _, d := range []string{"/mnt", "/srv", "/media", "/var/empty", "/opt"} {
			if fi, err := os.Stat(d); err == nil && fi.IsDir() && fi.Sys().(*syscall.Stat_t).Uid == 0 && emptyDir(d) {
				empty = d
				break
			}
		}
		if empty == "" {
			t.Log("no empty directory of root's here: the empty case untested")
		} else if action, refusal := releaseRootCheck(empty, os.Getuid()); action != setup.RootGive || refusal != nil {
			t.Errorf("%s, empty and root's: %q, %+v", empty, action, refusal)
		}
	}
	if !emptyDir(t.TempDir()) || emptyDir(dir) {
		t.Error("emptyDir")
	}
	lf := t.TempDir()
	write(t, filepath.Join(lf, "lost+found", ".keep"), "", 0o644)
	if !emptyDir(lf) {
		t.Error("a lost+found alone is no file of anyone's")
	}
	// Another user's: refused, by its name, the one lookup (ownerName) swappable's refusal uses
	// too, a number where the user has no name.
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if _, refusal := releaseRootCheck(dir, os.Getuid()+1); refusal == nil || refusal.Message != "the release root "+dir+" is "+me.Username+"'s" {
		t.Errorf("another user's: %+v", refusal)
	}
	if got := ownerName(4294967290); got != "4294967290" {
		t.Errorf("a uid with no name: %q", got)
	}
}

// --server-ready refuses a release on a server that lacks what every release needs, through
// the real binary: a release root missing or root's (fixed by --server-setup, named as the
// address named the server), one that is no directory, a tool missing, a Docker that does not
// answer and each floor missed (dockerFloors), each fixed by the docker topic; a ready one
// says nothing.
func TestServerReady(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	tar, err := exec.LookPath("tar")
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n", 0o755)
	if err := os.Symlink(tar, filepath.Join(bin, "tar")); err != nil {
		t.Fatal(err)
	}
	// The sync setup's docker, which answers the floor unless told otherwise.
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(shared, "docker"), filepath.Join(bin, "docker")); err != nil {
		t.Fatal(err)
	}
	down := t.TempDir()
	write(t, filepath.Join(down, "docker-down"), "", 0o644)
	file := filepath.Join(dir, "file")
	write(t, file, "", 0o644)
	ready := func(root, path string, extra ...string) (string, int) {
		t.Helper()
		home := t.TempDir()
		write(t, filepath.Join(home, "config.yaml"), "releases:\n  root: "+root+"\n", 0o644)
		c := exec.Command(binary, remote.ServerReadyFlag, "devopsy@vm1:")
		c.Env = append([]string{"DEVOPSY_HOME=" + home, "HOME=" + home, "PATH=" + path, "DOCKER_LOG=" + filepath.Join(home, "docker.log")}, extra...)
		out, _ := c.CombinedOutput()
		return string(out), c.ProcessState.ExitCode()
	}
	const docker = "$ devopsy --server-setup-howto docker"
	for _, c := range []struct {
		root, path string
		extra      []string
		says       []string
	}{
		{dir, bin, nil, nil},
		{filepath.Join(dir, "missing"), bin, nil, []string{"the release root " + filepath.Join(dir, "missing") + " is missing: nothing released", "$ devopsy @devopsy@vm1: --server-setup"}},
		{"/", bin, nil, []string{"releases: root must not be /", "nothing released"}},
		{file, bin, nil, []string{"the release root " + file + " is not a directory: nothing released"}},
		{dir, filepath.Join(dir, "none"), nil, []string{"no tar or flock in PATH, which every release needs: nothing released"}},
		{dir, bin, []string{remote.HostRootEnv + "=" + down}, []string{"error: Docker's daemon does not answer: docker info: Cannot connect to the Docker daemon: nothing released", docker}},
		{dir, bin, []string{"FAKE_CLASSIC_STORE=1"}, []string{"error: Docker here uses the classic image store, and devopsy needs the containerd image store: nothing released\n", "set up Docker with the containerd image store, on a new server if this one already runs projects; this prints the steps:\ndevopsy: | " + docker}},
		{dir, bin, []string{"FAKE_BUILDX_VERSION=0.29.1"}, []string{"error: buildx here is 0.29.1, and devopsy needs 0.33.0 or later: nothing released\n", "upgrade Docker's buildx plugin; this prints the steps:\ndevopsy: | " + docker}},
		{dir, bin, []string{"FAKE_COMPOSE_VERSION=2.32.4"}, []string{"error: compose here is 2.32.4, and devopsy needs 2.39.3 or later: nothing released\n", "upgrade Docker's compose plugin; this prints the steps:\ndevopsy: | " + docker}},
		{dir, bin, []string{"FAKE_NO_BUILDX=1"}, []string{"error: Docker has no buildx plugin: nothing released\n", docker}},
	} {
		out, code := ready(c.root, c.path, c.extra...)
		if (code == 0) != (c.says == nil) {
			t.Errorf("%s, PATH %s, %q (%d):\n%s", c.root, c.path, c.extra, code, out)
		}
		for _, want := range c.says {
			if !strings.Contains(out, want) {
				t.Errorf("%s, PATH %s, %q: no %q:\n%s", c.root, c.path, c.extra, want, out)
			}
		}
		if c.says == nil && out != "" {
			t.Errorf("ready, yet said:\n%s", out)
		}
	}
	// root's and full: refused; never checked as root itself.
	if os.Getuid() != 0 {
		if out, code := ready("/usr", bin); code == 0 || !strings.Contains(out, "the release root /usr is root's and holds files") {
			t.Errorf("root's (%d):\n%s", code, out)
		}
	}
}

// A daemon.json devopsy cannot judge (a value of the wrong type, which Docker refuses too) is
// never rewritten, by any command: --upgrade's apply warns and leaves it, --server-setup's
// refuses.
func TestServerSetupLeavesADaemonItCannotJudge(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	daemon := filepath.Join(host, setup.DaemonFile)
	const text = `{"live-restore": "yes"}`
	write(t, daemon, text, 0o644)
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || readString(daemon) != text || !strings.Contains(out, "warning: "+setup.DaemonFile+": live-restore") {
		t.Errorf("--upgrade (%d), the file %s:\n%s", code, readString(daemon), out)
	}
	out, code = s.run(nil, remote.ServerSetupFlag, "apply")
	if code != 1 || readString(daemon) != text {
		t.Errorf("--server-setup (%d), the file %s:\n%s", code, readString(daemon), out)
	}
}

// The release locks a restart takes are the deploy user's environments' alone: a project
// directory in the release root that another user owns (a project user's tree, with releases:
// root off the deploy user's home) is never walked, as --server-info walks none (ownProjects),
// so no lock is made or held in a tree that user can change.
func TestRestartLocksOnlyTheDeployUsersEnvironments(t *testing.T) {
	t.Parallel()
	// The test's directory, <tmp>/<test>/<n>, is an environment (<project>/<instance>/<env>)
	// of the project <tmp>, in the root above it; <tmp> is another user's wherever tests run
	// as a plain user in the system's /tmp.
	base := t.TempDir()
	project := filepath.Dir(filepath.Dir(base))
	if ownedByMe(project) {
		t.Skip(project + " is this user's: no directory of another user's to hold an environment")
	}
	write(t, filepath.Join(base, "releases", ".keep"), "", 0o644)
	if got, _ := deployEnvBases(filepath.Dir(project)); slices.Contains(got, base) {
		t.Errorf("an environment in %s, which another user owns, is among those whose lock a restart takes: %s", project, base)
	}
}

// rootChoice is setupServer's server with no releases: root named, the home the root then, and a
// volume the root could be on at vol (a mount of its own in the host root's mountinfo, on
// another disk than /'s, mounted at boot by an /etc/fstab line, its unit's file the
// generator's), not made yet; config is the deploy user's config.
func rootChoice(t *testing.T) (s *syncSetup, host, vol, config string) {
	t.Helper()
	s, host = setupServer(t)
	tmp := filepath.Dir(s.root)
	vol, config = filepath.Join(tmp, "vol"), filepath.Join(tmp, "home", "config.yaml")
	write(t, config, "# the admin's\nsnapshots:\n  mirror: false\n", 0o644)
	mountedAtBoot(t, host, vol)
	write(t, filepath.Join(host, "proc", "self", "mountinfo"), "1 0 8:1 / / rw - ext4 /dev/sda1 rw\n2 1 8:16 / "+vol+" rw,relatime - xfs /dev/sdb rw\n", 0o644)
	return s, host, vol, config
}

// mountedAtBoot gives the fake systemctl in host a mount unit with a file for point, as an
// /etc/fstab line makes one through its generator.
func mountedAtBoot(t *testing.T, host, point string) {
	t.Helper()
	unit := setup.MountUnitName(point)
	write(t, filepath.Join(host, "fragment."+unit), "/run/systemd/generator/"+unit+"\n", 0o644)
}

// setupFactsOf is the setup's facts as s's server prints them (facts, then args), with the
// session's output and exit.
func setupFactsOf(s *syncSetup, args ...string) (setup.Facts, string, int) {
	s.t.Helper()
	out, code := s.run(nil, append([]string{remote.ServerSetupFlag, "facts"}, args...)...)
	var f setup.Facts
	if i := strings.Index(out, "{"); code == 0 && (i < 0 || json.Unmarshal([]byte(out[i:]), &f) != nil) {
		s.t.Fatalf("facts %q: no JSON in:\n%s", args, out)
	}
	return f, out, code
}

// --server-setup asks where releases live while it is open: without a terminal it keeps the
// home, names nothing and shows each volume with --server-setup --root on its address, the
// other questions failing as they do. --root names a volume with no question: facts --root
// judges it as the apply then names it, the apply writes it in the config first, as text, the
// admin's lines kept, then makes the root there and has Docker wait for its mount, and a
// second run changes nothing and asks nothing.
func TestServerSetupNamesTheRootChosen(t *testing.T) {
	t.Parallel()
	s, host, vol, config := rootChoice(t)
	before := readString(config)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup")
	if code != 1 || !strings.Contains(out, "--server-setup asks first, and there is no terminal to ask at") || !strings.Contains(out, "$ devopsy @devopsy@one: --server-setup --root "+vol+"\n") || readString(config) != before {
		t.Errorf("no terminal (%d), config %q:\n%s", code, readString(config), out)
	}
	f, out, code := setupFactsOf(s)
	if code != 0 || !f.AsksRoot() || len(f.Candidates) != 1 || f.Candidates[0].MountPoint != vol || f.Candidates[0].Refusal != nil {
		t.Fatalf("facts (%d): asks %v, %+v\n%s", code, f.AsksRoot(), f.Candidates, out)
	}
	f, out, code = setupFactsOf(s, "--root", vol)
	if code != 0 || !f.NamesRoot || f.Root != vol || f.RootAction != setup.RootMake || f.AsksRoot() || f.ConfigFile != config {
		t.Fatalf("facts --root (%d): %+v\n%s", code, f, out)
	}
	out, code = s.run(nil, "@devopsy@one:", "--server-setup", "--root", vol, "--yes")
	if code != 0 || !strings.Contains(out, "--server-setup names it as releases: root in "+config) || !strings.Contains(out, "devopsy: named "+vol+" the release root in "+config+": releases live there") ||
		strings.Contains(out, "to keep releases on") || !fileExists(vol) {
		t.Fatalf("--server-setup --root (%d):\n%s", code, out)
	}
	if got := readString(config); got != before+"releases:\n  root: "+vol+"\n" {
		t.Errorf("the config:\n%s", got)
	}
	if !strings.Contains(readString(filepath.Join(host, setup.MountsDropIn)), vol) {
		t.Errorf("the mounts drop-in names no %s:\n%s", vol, readString(filepath.Join(host, setup.MountsDropIn)))
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup"); code != 0 || !strings.Contains(out, "nothing to change") || strings.Contains(out, "volumes") {
		t.Errorf("a second run (%d):\n%s", code, out)
	}
}

// A root the config does not name is judged by one function (rootTakes), facts --root and
// apply --root alike refusing with why and its fix before anything changes: a path not clean,
// one while the release root holds a project or a project user, one the release root's check
// refuses (no directory here, root's with files on a server), and another root while the
// config names one. The root releases live in, named or not, is nothing to do and writes
// nothing; --upgrade takes no root.
func TestServerSetupRootChoiceRefusals(t *testing.T) {
	t.Parallel()
	const newDir = "name a new directory in it with --root, which --server-setup makes"
	s, _, vol, config := rootChoice(t)
	home := filepath.Dir(vol)
	before := readString(config)
	refused := func(name, root, says string) {
		t.Helper()
		was := readString(config)
		for _, step := range []string{"facts", "apply"} {
			if out, code := s.run(nil, remote.ServerSetupFlag, step, "--root", root); code != 1 || !strings.Contains(out, "devopsy: error: "+says) || readString(config) != was {
				t.Errorf("%s, %s (%d):\n%s", name, step, code, out)
			}
		}
	}
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 || readString(config) != before || !strings.Contains(out, "to keep releases on "+vol+":") {
		t.Errorf("--yes (%d), config %q:\n%s", code, readString(config), out)
	}
	refused("not clean", vol+"/", "a release root is an absolute path, clean")
	// A path no unit file holds is refused first, before the config is read for its lines.
	refused("a control character", vol+"\nb", `the release root "`+vol+`\nb": a control character, which a unit file cannot hold`)
	if f, out, code := setupFactsOf(s, "--root", home); code != 0 || f.NamesRoot || f.Root != home {
		t.Errorf("facts --root of the home (%d): %+v\n%s", code, f, out)
	}
	if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--root", home); code != 0 || readString(config) != before || strings.Contains(out, "named ") {
		t.Errorf("apply --root of the home (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade", "--root", vol); code == 0 || !strings.Contains(out, "takes no answer, no root and no restart") {
		t.Errorf("--upgrade --root (%d):\n%s", code, out)
	}
	// No directory: not offered, and refused.
	write(t, vol, "", 0o644)
	if f, out, code := setupFactsOf(s); code != 0 || f.AsksRoot() || len(f.Candidates) != 1 || f.Candidates[0].Refusal == nil || !strings.Contains(f.Candidates[0].Refusal.Message, "is not a directory") || f.Candidates[0].Refusal.Fix == "" {
		t.Errorf("a file at the volume (%d): %+v\n%s", code, f.Candidates, out)
	}
	refused("no directory", vol, "the release root "+vol+" is not a directory")
	// Each refusal of the release root's check keeps its own fix; only a directory of root's
	// with files takes a new directory in it, named with --root.
	fixed := func(name, root, fix string) {
		t.Helper()
		if out, _ := s.run(nil, remote.ServerSetupFlag, "facts", "--root", root); !strings.Contains(out, "devopsy: | "+fix) || strings.Contains(out, "through a link") ||
			fix != newDir && strings.Contains(out, newDir) {
			t.Errorf("%s: no fix %q:\n%s", name, fix, out)
		}
	}
	fixed("no directory", vol, "set releases: root in "+config+" to a directory of the deploy user's")
	if os.Getuid() != 0 {
		fixed("root's with files", "/usr", newDir)
	}
	// / in ReleaseSettings' own words, as every command refuses it.
	refused("/", "/", "releases: root must not be /: releases would sit among the system's own directories")
	if err := os.Remove(vol); err != nil {
		t.Fatal(err)
	}
	// A project in the home: releases stay there.
	write(t, filepath.Join(home, "shop", "prod", "releases", ".keep"), "", 0o644)
	refused("a project in the home", vol, "the release root "+home+" holds releases already")
	if err := os.RemoveAll(filepath.Join(home, "shop")); err != nil {
		t.Fatal(err)
	}
	// A project user added holds releases too, its tree fixed at its add.
	write(t, config, before+"door:\n  space: "+t.TempDir()+"\n  users:\n    devopsy-shop: {project: shop}\n", 0o644)
	refused("a project user added", vol, "the release root "+home+" holds releases already")
	// Named already: the same root is nothing to do, another refused.
	named := before + "releases:\n  root: " + vol + "\n"
	write(t, config, named, 0o644)
	if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--root", vol); code != 0 || readString(config) != named || strings.Contains(out, "named ") {
		t.Errorf("the root named already (%d):\n%s", code, out)
	}
	refused("another root, one named", home, "releases: root in "+config+" names "+vol+" already")
}

// A volume nothing mounts at boot is never offered, and a root on it is refused, as systemd
// says it (its mount unit's FragmentPath): mounted by hand (no file) or by systemd-mount (a
// transient unit), with the fix, and one systemctl says nothing of, as not known. /etc/fstab's
// mount (its generator's unit) is offered, and a root on / alone is always mounted.
func TestServerSetupOffersVolumesMountedAtBoot(t *testing.T) {
	t.Parallel()
	s, host, vol, _ := rootChoice(t)
	unit := setup.MountUnitName(vol)
	for name, c := range map[string]struct{ fragment, says, fix, command string }{
		"by hand":       {"", "nothing mounts " + vol + " at boot", "add it to /etc/fstab, as root, then reload systemd:", "systemctl daemon-reload"},
		"systemd-mount": {"/run/systemd/transient/" + unit + "\n", "nothing mounts " + vol + " at boot", "add it to /etc/fstab, as root, then reload systemd:", "systemctl daemon-reload"},
		"not known":     {"fails", "devopsy cannot tell whether " + vol + " is mounted at boot", "", ""},
	} {
		write(t, filepath.Join(host, "fragment."+unit), c.fragment, 0o644)
		f, out, code := setupFactsOf(s)
		if code != 0 || f.AsksRoot() || len(f.Candidates) != 1 || f.Candidates[0].Refusal == nil || !strings.HasPrefix(f.Candidates[0].Refusal.Message, c.says) || f.Candidates[0].Refusal.Fix != c.fix || f.Candidates[0].Refusal.Command != c.command {
			t.Errorf("%s: facts (%d), asks %v: %+v\n%s", name, code, f.AsksRoot(), f.Candidates, out)
		}
		if out, code := s.run(nil, remote.ServerSetupFlag, "facts", "--root", filepath.Join(vol, "releases")); code != 1 || !strings.Contains(out, "devopsy: error: "+c.says) {
			t.Errorf("%s: a root under it (%d):\n%s", name, code, out)
		}
	}
	mountedAtBoot(t, host, vol)
	if f, out, code := setupFactsOf(s); code != 0 || !f.AsksRoot() {
		t.Errorf("fstab's (%d): asks %v, %+v\n%s", code, f.AsksRoot(), f.Candidates, out)
	}
	under := filepath.Join(filepath.Dir(vol), "releases")
	if f, out, code := setupFactsOf(s, "--root", under); code != 0 || !f.NamesRoot || f.Root != under {
		t.Errorf("a root on / (%d): %+v\n%s", code, f, out)
	}
	// A root under a mount point a unit with a file names, not mounted now (an fstab line with
	// nofail whose disk did not attach): refused, since releases would land on the disk under it
	// and hide once it mounts.
	data := filepath.Join(filepath.Dir(vol), "data")
	mountedAtBoot(t, host, data)
	if out, code := s.run(nil, remote.ServerSetupFlag, "facts", "--root", filepath.Join(data, "releases")); code != 1 ||
		!strings.Contains(out, "devopsy: error: "+data+" is mounted at boot (/run/systemd/generator/"+setup.MountUnitName(data)+"), and not mounted now") {
		t.Errorf("a root under a mount point not mounted (%d):\n%s", code, out)
	}
}

// A config with a releases: block takes releases: root in it, so the facts ask and an apply
// names the volume there. One devopsy cannot add root: to (a flow releases:, one with a root:
// left empty, which the loader reads as none) still lists each volume, each with why it is not
// offered and the setting to make by hand, so nothing is asked and the hint says why; facts
// --root and apply --root refuse with the same words and nothing changed.
func TestServerSetupNamesTheRootInTheConfigsReleases(t *testing.T) {
	t.Parallel()
	s, _, vol, config := rootChoice(t)
	for _, text := range []string{"releases: {keep: 3}\n", "releases:\n  root:\n  keep: 3\n"} {
		write(t, config, text, 0o644)
		why := "devopsy cannot name " + vol + " the release root in " + config + ", "
		fix := "set releases: root to " + vol + " in " + config + " by hand, then run --server-setup again"
		f, out, code := setupFactsOf(s)
		if code != 0 || f.AsksRoot() || len(f.Candidates) != 1 || f.Candidates[0].Refusal == nil ||
			!strings.HasPrefix(f.Candidates[0].Refusal.Message, why) || f.Candidates[0].Refusal.Fix != fix {
			t.Errorf("%q: facts (%d), asks %v, the volumes %+v\n%s", text, code, f.AsksRoot(), f.Candidates, out)
		}
		for _, step := range []string{"facts", "apply"} {
			out, code := s.run(nil, remote.ServerSetupFlag, step, "--root", vol)
			if code != 1 || !strings.Contains(out, "devopsy: error: "+why) || !strings.Contains(out, "devopsy: | "+fix+"\n") ||
				readString(config) != text || fileExists(vol) {
				t.Errorf("%q: %s --root (%d), the config %q:\n%s", text, step, code, readString(config), out)
			}
		}
	}
	write(t, config, "releases:\n  keep: 3\n", 0o644)
	if f, out, code := setupFactsOf(s); code != 0 || !f.AsksRoot() {
		t.Errorf("a releases: block: facts (%d), asks %v\n%s", code, f.AsksRoot(), out)
	}
	if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--root", vol); code != 0 || readString(config) != "releases:\n  root: "+vol+"\n  keep: 3\n" {
		t.Errorf("a releases: block: apply --root (%d), the config %q:\n%s", code, readString(config), out)
	}
}

// A release root whose claims directory holds a claim holds releases (a project user's, whose
// tree is in its own home): the facts ask nothing about it, and an apply names no other root
// over it, so its claims never stay behind in a root releases left.
func TestServerSetupAsksNoRootOverClaims(t *testing.T) {
	t.Parallel()
	s, _, vol, config := rootChoice(t)
	before := readString(config)
	claims := uids.Store{Dir: filepath.Join(filepath.Dir(vol), uids.DirName)}
	if _, _, err := claims.LookupPair(uids.Owner{Project: "shop", Env: "prod"}); err != nil {
		t.Fatal(err)
	}
	if f, out, code := setupFactsOf(s); code != 0 || f.AsksRoot() {
		t.Errorf("facts (%d): asks %v over a claims directory that holds a claim\n%s", code, f.AsksRoot(), out)
	}
	if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--root", vol); code != 1 || readString(config) != before {
		t.Errorf("the apply (%d) named another root over the claims, the config:\n%s\n%s", code, readString(config), out)
	}
}

// A volume that holds releases already (one attached from another server, its projects and its
// claims directory on it) is offered and named as any other: the root is the deploy user's, so
// nothing is made or given, and the uid claims on it are the server's from then on, each
// environment keeping the uid that owns its data, with no claims directory made in the home.
func TestServerSetupNamesAVolumeThatHoldsReleases(t *testing.T) {
	t.Parallel()
	s, host, _, config := rootChoice(t)
	home := filepath.Dir(s.root)
	// Outside the home: a directory in it would read as a project of the home's.
	vol := filepath.Join(t.TempDir(), "vol")
	mountedAtBoot(t, host, vol)
	write(t, filepath.Join(host, "proc", "self", "mountinfo"), "1 0 8:1 / / rw - ext4 /dev/sda1 rw\n2 1 8:16 / "+vol+" rw,relatime - xfs /dev/sdb rw\n", 0o644)
	write(t, filepath.Join(vol, "shop", "prod", "releases", ".keep"), "", 0o644)
	owner := uids.Owner{Project: "shop", Env: "prod"}
	// The environment's uid as its first server claimed it, pushed off its hashed slot.
	was := owner.Plain() + 1
	if err := os.MkdirAll(filepath.Join(vol, uids.DirName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(strconv.FormatUint(uint64(was), 10), filepath.Join(vol, uids.DirName, owner.String())); err != nil {
		t.Fatal(err)
	}
	f, out, code := setupFactsOf(s)
	if code != 0 || !f.AsksRoot() {
		t.Fatalf("facts (%d): asks %v\n%s", code, f.AsksRoot(), out)
	}
	f, out, code = setupFactsOf(s, "--root", vol)
	if code != 0 || !f.NamesRoot || f.RootAction != "" {
		t.Fatalf("facts --root (%d): names %v, action %q\n%s", code, f.NamesRoot, f.RootAction, out)
	}
	out, code = s.run(nil, remote.ServerSetupFlag, "apply", "--root", vol, "--restart")
	if code != 0 || !strings.Contains(out, "devopsy: named "+vol+" the release root") || strings.Contains(out, "the release root "+vol) {
		t.Fatalf("apply --root (%d), made or gave a root that is the deploy user's:\n%s", code, out)
	}
	if got := readString(config); !strings.HasSuffix(got, "releases:\n  root: "+vol+"\n") {
		t.Errorf("the config:\n%s", got)
	}
	if uid, err := claimsStoreUnder(vol, nil).Lookup(owner); err != nil || uid != was {
		t.Errorf("%s is %d (%v) on the volume named, %d as its data is owned", owner, uid, err, was)
	}
	if fileExists(filepath.Join(home, uids.DirName)) {
		t.Errorf("a claims directory in the home, %s, which releases never lived in", filepath.Join(home, uids.DirName))
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-info"); !strings.Contains(out, "uid "+strconv.FormatUint(uint64(was), 10)) || !strings.Contains(out, "\n  shop") || childAt(out, "prod") < 0 {
		t.Errorf("--server-info (%d) shows no claim or environment of the volume's:\n%s", code, out)
	}
}

// A release root that holds variables set before a first release (--vars set makes the
// environment's directory and its shared/.env, with no releases/ yet; the project's and an
// instance's are a .env of their own) holds what devopsy keeps of a release: nothing is asked
// and no other root named over them, which would leave them where no release reads them.
func TestServerSetupNamesNoRootOverVars(t *testing.T) {
	t.Parallel()
	s, _, vol, config := rootChoice(t)
	home := filepath.Dir(vol)
	before := readString(config)
	if out, code := s.run([]string{"COLOR=blue"}, "@prod", "--vars", "set", "COLOR"); code != 0 || !strings.Contains(readString(filepath.Join(home, "shop", "prod", "shared", ".env")), "COLOR=") {
		t.Fatalf("--vars set before a first release (%d):\n%s", code, out)
	}
	held := func(what string) {
		t.Helper()
		if f, out, code := setupFactsOf(s); code != 0 || f.AsksRoot() || f.RootOpen() {
			t.Errorf("%s: facts (%d): asks %v, open %v over a release root that holds them\n%s", what, code, f.AsksRoot(), f.RootOpen(), out)
		}
		if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--root", vol); code != 1 || readString(config) != before {
			t.Errorf("%s: the apply (%d) named another root over them, the config:\n%s\n%s", what, code, readString(config), out)
		}
	}
	held("an environment's variables")
	// The project's and an instance's (--vars-project, --vars-instance), each a .env of its own.
	for _, env := range []string{filepath.Join("shop", ".env"), filepath.Join("shop", "eu", ".env")} {
		if err := os.RemoveAll(filepath.Join(home, "shop")); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(home, env), "COLOR=blue\n", 0o600)
		held(env)
	}
}

// --server-setup --root without --yes and without a terminal fails on its question naming
// --yes, and the command it offers is the run's own with --yes, the --root asked for kept,
// never said to keep the release root where it is.
func TestServerSetupRootWithoutTerminalKeepsRootInItsFix(t *testing.T) {
	t.Parallel()
	s, _, vol, config := rootChoice(t)
	before := readString(config)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--root", vol)
	if code != 1 || !strings.Contains(out, "--server-setup --root "+vol+" asks first, and there is no terminal to ask at") || readString(config) != before {
		t.Fatalf("--root, no terminal (%d), config %q:\n%s", code, readString(config), out)
	}
	if !strings.Contains(out, "$ devopsy @devopsy@one: --server-setup --root "+vol+" --yes\n") || strings.Contains(out, "keeps the release root where it is") {
		t.Errorf("the fix drops --root %s, or says --yes keeps the release root where it is:\n%s", vol, out)
	}
}

// atTerminalRun runs devopsy with args on s at a terminal, util-linux's script giving it a
// pseudo-terminal fed answers, one line each, with its output and exit; the test is skipped
// where there is no such script (macOS's takes other flags).
func atTerminalRun(t *testing.T, s *syncSetup, answers string, args ...string) (string, int) {
	t.Helper()
	return atTerminalRunIO(t, s, answers, "", args...)
}

// atTerminalRunIO is atTerminalRun with stdin or stdout redirected (io, shell words such as
// <file or >file), stderr staying the terminal.
func atTerminalRunIO(t *testing.T, s *syncSetup, answers, io string, args ...string) (string, int) {
	t.Helper()
	out, code := atTerminalIn(t, s.project, append(slices.Clone(s.env), "NO_COLOR=1"), answers, nil, io, args...)
	s.printedNoProof(nil, out)
	return terminalText(out), code
}

// prompt is a step of atTerminalDialog: once shows is in the output after the last step's, it
// types answer ("" types nothing).
type prompt struct{ shows, answer string }

// atTerminalDialog runs devopsy at a terminal in dir with env, typing each answer only once its
// prompt shows, unlike atTerminalRun's answers fed up front: a program that reads a terminal's
// passphrase (ssh-keygen) drops what was typed ahead of its prompt.
func atTerminalDialog(t *testing.T, dir string, env []string, prompts []prompt, args ...string) (string, int) {
	t.Helper()
	out, code := atTerminalIn(t, dir, env, "", prompts, "", args...)
	return terminalText(out), code
}

// atTerminalIn runs devopsy with args in dir with env at a terminal, util-linux's script giving
// it a pseudo-terminal, with its output and exit; the test is skipped where there is no such
// script (macOS's takes other flags). Its input is answers, fed up front, or with prompts each
// answer typed once its prompt shows, each waited for startWait at most, and failing at once
// when devopsy ended without it. redirect is stdin's or stdout's (shell words such as <file or
// >file), stderr staying the terminal.
func atTerminalIn(t *testing.T, dir string, env []string, answers string, prompts []prompt, redirect string, args ...string) ([]byte, int) {
	t.Helper()
	path, err := exec.LookPath("script")
	if err != nil || runtime.GOOS != "linux" {
		t.Skip("needs util-linux's script")
	}
	words := []string{remote.Quote(binary)}
	for _, a := range args {
		words = append(words, remote.Quote(a))
	}
	if redirect != "" {
		words = append(words, redirect)
	}
	// A terminal wide enough that no server's row is broken at its edge (report.Stream): the
	// tests read whole lines.
	cmd := exec.Command(path, "-qec", "stty cols 500 2>/dev/null; "+strings.Join(words, " "), "/dev/null")
	cmd.Dir, cmd.Env = dir, env
	var in io.WriteCloser = nopWriteCloser{}
	if prompts == nil {
		cmd.Stdin = strings.NewReader(answers)
	} else if in, err = cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var out bytes.Buffer
	cmd.Stdout = writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return out.Write(p)
	})
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// ended closes once devopsy ended and its output is whole: a prompt not there by then
	// never shows.
	ended := make(chan struct{})
	go func() {
		cmd.Wait()
		close(ended)
	}()
	seen := 0
	for _, p := range prompts {
		deadline := time.Now().Add(startWait)
		for {
			over := false
			select {
			case <-ended:
				over = true
			default:
			}
			mu.Lock()
			got := out.String()
			mu.Unlock()
			if i := strings.Index(got[seen:], p.shows); i >= 0 {
				seen += i + len(p.shows)
				break
			}
			if over || time.Now().After(deadline) {
				in.Close()
				<-ended
				t.Fatalf("%q never showed:\n%s", p.shows, got)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if p.answer != "" {
			if _, err := in.Write([]byte(p.answer)); err != nil {
				t.Fatal(err)
			}
		}
	}
	in.Close()
	<-ended
	mu.Lock()
	defer mu.Unlock()
	return bytes.Clone(out.Bytes()), cmd.ProcessState.ExitCode()
}

// terminalText is a terminal's output with each row's end as a line's: a stream ends a server's
// row with \r\n, which the pty's own newline makes \r\r\n.
func terminalText(out []byte) string {
	return regexp.MustCompile(`\r+\n`).ReplaceAllString(string(out), "\n")
}

// nopWriteCloser is a stdin with nothing to type.
type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }

// writerFunc is a function as an io.Writer.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// At a terminal, --server-setup asks where releases live before it shows anything, the home
// first and Enter's. Enter keeps the home: no facts --root session, nothing named and no volume
// hint. An answer naming no choice is asked again. A volume chosen is judged by a second facts
// session, facts --root, shown as the root the run names and named by the apply once the
// changes are confirmed, the root made there and Docker waiting for its mount; declined,
// nothing is named. Once named, nothing is asked.
func TestServerSetupAsksWhereReleasesLiveAtATerminal(t *testing.T) {
	t.Parallel()
	s, host, vol, config := rootChoice(t)
	home := filepath.Dir(vol)
	before := readString(config)
	at := func(answers string) (string, int) {
		return atTerminalRun(t, s, answers, "@devopsy@one:", "--server-setup")
	}

	out, code := at("\nn\n")
	if code != 1 || strings.Count(out, "where do releases live?") != 1 || !strings.Contains(out, "devopsy: | 1. "+home+", the deploy user's home\n") ||
		!strings.Contains(out, "devopsy: | 2. "+vol+" (xfs on /dev/sdb") || !strings.Contains(out, "apply these?") || !strings.Contains(out, "nothing was changed") ||
		strings.Contains(out, "to keep releases on") || strings.Contains(out, "names it as releases: root") || readString(config) != before || fileExists(vol) {
		t.Fatalf("Enter, then no (%d), config %q:\n%s", code, readString(config), out)
	}
	if _, ssh := s.logs(); strings.Count(ssh, "\n") != 1 {
		t.Errorf("the home chosen ran a second facts session:\n%s", ssh)
	}

	out, code = at("2\nn\n")
	if _, ssh := s.logs(); code != 1 || !strings.Contains(out, "--server-setup names it as releases: root in "+config) || strings.Count(ssh, "\n") != 2 ||
		strings.Contains(out, "named ") || readString(config) != before || fileExists(vol) {
		t.Fatalf("a volume chosen, then no (%d), config %q:\n%s\nsessions:\n%s", code, readString(config), out, ssh)
	}

	out, code = at("0\n2\ny\ny\n")
	if code != 0 || !strings.Contains(out, "answer with a number from 1 to 2") || !strings.Contains(out, "devopsy@one: named "+vol+" the release root in "+config) ||
		strings.Contains(out, "to keep releases on") || !fileExists(vol) {
		t.Fatalf("a volume chosen (%d):\n%s", code, out)
	}
	if got := readString(config); got != before+"releases:\n  root: "+vol+"\n" {
		t.Errorf("the config:\n%s", got)
	}
	if !strings.Contains(readString(filepath.Join(host, setup.MountsDropIn)), vol) {
		t.Errorf("the mounts drop-in names no %s", vol)
	}
	if out, code := at(""); code != 0 || !strings.Contains(out, "nothing to change") || strings.Contains(out, "where do releases live?") {
		t.Errorf("a second run (%d):\n%s", code, out)
	}
}

// A root on a filesystem in memory (tmpfs, as Debian 13's /tmp, which tmp.mount mounts at every
// boot from a unit file of its own) is refused, whatever mounts it: after a reboot the
// filesystem is empty again, so every release on it would be gone.
func TestServerSetupRefusesARootInMemory(t *testing.T) {
	t.Parallel()
	s, host, vol, _ := rootChoice(t)
	tmp := filepath.Join(filepath.Dir(vol), "tmp")
	write(t, filepath.Join(host, "proc", "self", "mountinfo"), "1 0 8:1 / / rw - ext4 /dev/sda1 rw\n2 1 8:16 / "+vol+" rw,relatime - xfs /dev/sdb rw\n3 1 0:30 / "+tmp+" rw,nosuid,nodev - tmpfs tmpfs rw\n", 0o644)
	unit := setup.MountUnitName(tmp)
	write(t, filepath.Join(host, "fragment."+unit), "/usr/lib/systemd/system/tmp.mount\n", 0o644)
	if f, out, code := setupFactsOf(s, "--root", filepath.Join(tmp, "releases")); code != 1 || !strings.Contains(out, "devopsy: error: "+tmp+" is a tmpfs, in memory: it keeps nothing across a reboot") {
		t.Errorf("facts --root in a tmpfs (%d), names %v:\n%s", code, f.NamesRoot, out)
	}
}

// A release root behind a link (a directory moved to a volume and linked back) and not made
// yet is set up in one run: the root has one form, its links followed as far as it is there,
// which the mounts drop-in names, so a second run changes nothing.
func TestServerSetupRootBehindALink(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	tmp := filepath.Dir(s.root)
	if err := os.Mkdir(filepath.Join(tmp, "vol"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(tmp, "vol"), filepath.Join(tmp, "data")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(tmp, "home", "config.yaml"), "releases:\n  root: "+filepath.Join(tmp, "data", "srv")+"\n", 0o644)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 || strings.Contains(out, "did not hold") {
		t.Errorf("the first run (%d):\n%s", code, out)
	}
	first := readString(filepath.Join(host, setup.MountsDropIn))
	out, code = s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 || !strings.Contains(out, "nothing to change") || readString(filepath.Join(host, setup.MountsDropIn)) != first {
		t.Errorf("a second run changed something (%d):\n%s\nthe drop-in, first:\n%s\nthen:\n%s", code, out, first, readString(filepath.Join(host, setup.MountsDropIn)))
	}
}

// The release root's one form: every link along it followed by what it says, as far as its
// parts are there, a link to a volume not mounted or gone included, the rest as written.
func TestResolveRoot(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "vol", ".keep"), "", 0o644)
	for link, target := range map[string]string{"data": filepath.Join(dir, "vol"), "rel": "vol", "gone": filepath.Join(dir, "unmounted"), "twice": "data"} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	for root, want := range map[string]string{
		filepath.Join(dir, "data", "srv"):   filepath.Join(dir, "vol", "srv"),
		filepath.Join(dir, "rel", "a", "b"): filepath.Join(dir, "vol", "a", "b"),
		filepath.Join(dir, "gone", "srv"):   filepath.Join(dir, "unmounted", "srv"),
		filepath.Join(dir, "twice"):         filepath.Join(dir, "vol"),
		filepath.Join(dir, "new", "srv"):    filepath.Join(dir, "new", "srv"),
		"/":                                 "/",
	} {
		if got := resolveRoot(root); got != want {
			t.Errorf("resolveRoot(%s) = %s, want %s", root, got, want)
		}
	}
}

// A release to a server whose release root is missing, or whose Docker misses a floor with no
// record of this devopsy's noting it met (none, or another devopsy's), is refused before its
// upload makes anything: nothing of the root or the environment is there after it, and no
// lock was taken.
func TestServerReadyRefusesAReleaseLeavingNothing(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		env    []string
		record string
		says   string
	}{
		"no release root":             {nil, "", "the release root %s is missing: nothing released"},
		"classic store":               {[]string{"FAKE_CLASSIC_STORE=1"}, "", "Docker here uses the classic image store"},
		"old buildx":                  {[]string{"FAKE_BUILDX_VERSION=0.32.9"}, "", "buildx here is 0.32.9, and devopsy needs 0.33.0 or later"},
		"old compose":                 {[]string{"FAKE_COMPOSE_VERSION=2.32.4"}, "", "compose here is 2.32.4, and devopsy needs 2.39.3 or later"},
		"classic store, older record": {[]string{"FAKE_CLASSIC_STORE=1"}, "devopsy: 0.1.0\ndocker-floor: 0.1.0\n", "Docker here uses the classic image store"},
		"old buildx, record unnoted":  {[]string{"FAKE_BUILDX_VERSION=0.32.9"}, "devopsy: " + version + "\n", "buildx here is 0.32.9"},
		// A development build notes nothing and trusts no note, another one's of the same name
		// (dev, a checkout's git describe) included.
		"classic store, a dev build's note": {[]string{"FAKE_CLASSIC_STORE=1"}, "devopsy: " + version + "\ndocker-floor: " + version + "\n", "Docker here uses the classic image store"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSyncSetup(t)
			if c.record != "" {
				write(t, filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile), c.record, 0o600)
			}
			says := c.says
			if c.env == nil {
				if err := os.Remove(s.root); err != nil {
					t.Fatal(err)
				}
				says = strings.Replace(says, "%s", s.root, 1)
			}
			out, code := s.run(c.env, "@prod", "--release")
			if code == 0 || !strings.Contains(out, says) {
				t.Errorf("(%d):\n%s", code, out)
			}
			if entries, _ := os.ReadDir(s.root); fileExists(s.root) != (c.env != nil) || len(entries) > 0 {
				t.Errorf("the refused release made %s (%v):\n%s", s.root, entries, out)
			}
			if docker, _ := s.logs(); strings.Contains(docker, "flock") {
				t.Errorf("the refused release took a lock:\n%s", docker)
			}
		})
	}
}

// releaseBinary is devopsy built as a release is, its version releaseVersion (the floor note is
// a release's alone), built once for the tests that need it, beside binary.
var releaseBinary = sync.OnceValues(func() (string, error) {
	out := binary + "-release"
	build := exec.Command("go", "build", "-ldflags=-X main.version="+releaseVersion, "-o", out, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if msg, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%v: %s", err, msg)
	}
	return out, nil
})

// releaseVersion is releaseBinary's version.
const releaseVersion = "0.0.1"

// asRelease makes s's server run releaseBinary as its devopsy: its bin's link replaced.
func asRelease(t *testing.T, s *syncSetup) string {
	t.Helper()
	rel, err := releaseBinary()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(s.root), "bin", "devopsy")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(rel, link); err != nil {
		t.Fatal(err)
	}
	// A release build copies its lines to the host's own /dev/log, never the test's host's:
	// the copy is off, so no test's line reaches the machine's journal.
	config := filepath.Join(filepath.Dir(s.root), "home", remote.ConfigFile)
	before, _ := os.ReadFile(config)
	write(t, config, string(before)+"activity:\n  syslog: false\n", 0o644)
	return rel
}

// A release on a server whose record notes that this devopsy, a release build, found Docker at
// its floor asks Docker nothing of it: the fake's log shows no docker info and no plugin's
// version, and a Docker put back below the floor since is not seen (accepted: only a new
// devopsy raises the floor); the release never writes the record.
func TestServerReadyTrustsTheFloorNoted(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	rel := asRelease(t, s)
	record := filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile)
	text := "devopsy: " + releaseVersion + "\ndocker-floor: " + releaseVersion + "\n"
	write(t, record, text, 0o600)
	s.logs()
	cmd := exec.Command(rel, remote.ServerReadyFlag, "one:")
	cmd.Dir, cmd.Env = s.project, append(append([]string{}, s.env...), "FAKE_CLASSIC_STORE=1", "FAKE_BUILDX_VERSION=0.1.0")
	if out, err := cmd.CombinedOutput(); err != nil || len(out) > 0 {
		t.Errorf("--server-ready (%v):\n%s", err, out)
	}
	docker, _ := s.logs()
	for _, call := range []string{" info --format", " buildx version", " compose version"} {
		if strings.Contains(docker, call) {
			t.Errorf("the floor was read though noted (%s):\n%s", call, docker)
		}
	}
	if readString(record) != text {
		t.Errorf("the release wrote the record:\n%s", readString(record))
	}
}

// An apply of a release build notes the floor in the record by its version where its read
// finds Docker at its floor, and takes the note off where it does not, so the next release
// reads Docker again; a --server-setup with nothing else to change still applies for the note
// alone, quietly, and ends saying there is nothing to change. Docker refused whole (not
// answering) takes the note off too, by --server-setup and --upgrade's apply alike.
func TestServerSetupNotesTheFloor(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	asRelease(t, s)
	version := releaseVersion
	record := filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile)
	floor := func() string {
		t.Helper()
		r, _, err := setup.ReadRecord(record)
		if err != nil {
			t.Fatal(err)
		}
		return r.Floor
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || floor() != version {
		t.Fatalf("a first apply at the floor (%d), noted %q:\n%s", code, floor(), out)
	}
	if out, code := s.run([]string{"FAKE_COMPOSE_VERSION=2.32.4"}, "@devopsy@one:", "--server-setup", "--yes"); code != 1 || floor() != "" || !strings.Contains(out, "compose here is 2.32.4") {
		t.Errorf("an apply below the floor (%d), noted %q:\n%s", code, floor(), out)
	}
	// A release build writes the host's own activity log, never the test's host's, so each
	// apply's line is lost and counted, which makes the log's step go: the count goes before a
	// run, the floor alone deciding what it applies.
	unwritten := filepath.Join(filepath.Dir(s.root), "home", activityUnwritten)
	os.Remove(unwritten)
	s.logs()
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if _, sessions := s.logs(); code != 0 || floor() != version || !strings.HasSuffix(out, "\ndevopsy: nothing to change: devopsy@one is set up as devopsy wants it\n") || strings.Contains(out, "devopsy: put ") || strings.Count(sessions, "\n") != 2 {
		t.Errorf("the floor met again, nothing else to change (%d), noted %q:\n%s", code, floor(), out)
	}
	os.Remove(unwritten)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || !strings.Contains(out, "nothing to change") {
		t.Errorf("a second run in sync (%d):\n%s", code, out)
	}
	write(t, filepath.Join(host, "docker-down"), "", 0o644)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 1 || floor() != "" || !strings.Contains(out, "Docker's daemon does not answer") {
		t.Errorf("Docker down, by --server-setup (%d), noted %q:\n%s", code, floor(), out)
	}
	write(t, record, "devopsy: "+version+"\ndocker-floor: "+version+"\n", 0o600)
	if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade"); code != 0 || floor() != "" {
		t.Errorf("Docker down, by --upgrade (%d), noted %q:\n%s", code, floor(), out)
	}
}

// dockerTook writes the host root's docker info, now and after a restart, as Docker that has
// taken a daemon.json of log driver local, live-restore and pools (Base, Size pairs as JSON):
// nothing pending.
func dockerTook(t *testing.T, host, pools string) {
	t.Helper()
	name, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	info := `{"Name":"` + name + `","LoggingDriver":"local","LiveRestoreEnabled":true,"DockerRootDir":"/var/lib/docker","DefaultAddressPools":` + pools + `}`
	write(t, filepath.Join(host, "docker-info.json"), info, 0o644)
	write(t, filepath.Join(host, "docker-info.after"), info, 0o644)
}

// A kept value the admin brings back to devopsy's is recorded as devopsy's again, by an apply
// the facts' own decisions open (no host change, a record's), so the kept value written again
// later is changed, asked again, never silently kept.
func TestServerSetupDropsAKeptEntryBackInSync(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	daemon := filepath.Join(host, setup.DaemonFile)
	withPools := func(pools string) string {
		return `{"log-driver":"local","log-opts":{"max-file":"5","max-size":"20m"},"live-restore":true,"default-address-pools":` + pools + `}`
	}
	kept := `[{"base":"10.200.0.0/16","size":24}]`
	want := `[{"base":"172.16.0.0/12","size":24},{"base":"192.168.0.0/16","size":24}]`
	keptInfo := `[{"Base":"10.200.0.0/16","Size":24}]`
	wantInfo := `[{"Base":"172.16.0.0/12","Size":24},{"Base":"192.168.0.0/16","Size":24}]`

	// The admin's pools, kept.
	write(t, daemon, withPools(kept), 0o644)
	dockerTook(t, host, keptInfo)
	if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--keep", "default-address-pools="+setup.Digest(`{"default-address-pools":`+kept+`}`)); code != 0 {
		t.Fatalf("the keep (%d):\n%s", code, out)
	}
	// The admin writes devopsy's pools, Docker takes them, and --server-setup runs.
	write(t, daemon, withPools(want), 0o644)
	dockerTook(t, host, wantInfo)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 {
		t.Fatalf("in sync (%d):\n%s", code, out)
	}
	// The admin's pools again: a kept value changed again, asked again.
	write(t, daemon, withPools(kept), 0o644)
	dockerTook(t, host, keptInfo)
	out, code := s.run(nil, remote.ServerSetupFlag, "facts")
	var f setup.Facts
	if err := json.Unmarshal([]byte(out[strings.Index(out, "{"):]), &f); err != nil || code != 0 {
		t.Fatalf("facts (%d, %v):\n%s", code, err, out)
	}
	for _, p := range f.Parts {
		if p.Name == "default-address-pools" && p.State != setup.Changed {
			t.Errorf("pools read %s, not changed: the record still says %+v", p.State, readRecordOf(t, s)["default-address-pools"])
		}
	}
}

// A part a flag of docker.service's sets is left by every command with no question: never put,
// which would keep Docker from starting on a key both in a flag and in the file, said as set
// outside daemon.json, and no cause of a restart.
func TestServerSetupLeavesAPartSetOutsideTheFile(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	write(t, filepath.Join(host, "execstart"), "{ path=/usr/bin/dockerd ; argv[]=/usr/bin/dockerd -H fd:// --live-restore ; ignore_errors=no }\n", 0o644)
	daemon := filepath.Join(host, setup.DaemonFile)
	const text = `{"log-driver":"local","log-opts":{"max-file":"5","max-size":"20m"},"default-address-pools":[{"base":"172.16.0.0/12","size":24},{"base":"192.168.0.0/16","size":24}]}`
	write(t, daemon, text, 0o644)
	dockerTook(t, host, `[{"Base":"172.16.0.0/12","Size":24},{"Base":"192.168.0.0/16","Size":24}]`)
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || readString(daemon) != text || strings.Contains(out, "live-restore") {
		t.Errorf("--upgrade (%d), the file %s:\n%s", code, readString(daemon), out)
	}
	out, code = s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 || readString(daemon) != text || !strings.Contains(out, "live-restore: set outside daemon.json") || strings.Contains(out, "has yet to take") ||
		strings.Contains(readString(filepath.Join(host, "systemctl.log")), "restart") {
		t.Errorf("--server-setup --yes (%d), the file %s:\n%s", code, readString(daemon), out)
	}
}

// A restart asked for is judged again under the apply's lock, as every put is: when the part
// it was for changed between the sessions and is left, with nothing in daemon.json for Docker
// to take and nothing pending, Docker is not restarted, so no command is cut for no change.
func TestServerSetupRestartsOnlyForWhatDockerTakes(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	other := `{"default-address-pools":[{"base":"10.200.0.0/16","size":24}]}`
	write(t, filepath.Join(host, setup.DaemonFile), `{"log-driver":"local","log-opts":{"max-file":"5","max-size":"20m"},"live-restore":true,"default-address-pools":[{"base":"10.200.0.0/16","size":24}]}`, 0o644)
	dockerTook(t, host, `[{"Base":"10.200.0.0/16","Size":24}]`)
	// Asked about a value the part held at the facts session, replaced since by other.
	stale := `{"default-address-pools":[{"base":"10.100.0.0/16","size":24}]}`
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--replace", "default-address-pools="+setup.Digest(stale), "--restart")
	if code != 0 || !strings.Contains(out, "changed since it was asked about") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	d, _ := setup.ParseDaemon([]byte(readString(filepath.Join(host, setup.DaemonFile))))
	if p, _ := setup.PartNamed("default-address-pools"); d.Observed(p) != other {
		t.Fatalf("the part left is %s", d.Observed(p))
	}
	if l := readString(filepath.Join(host, "systemctl.log")); strings.Contains(l, "restart --no-block") {
		t.Errorf("Docker restarted with nothing to take:\n%s\nsystemctl:\n%s", out, l)
	}
}

// A restart not confirmed in time is an error naming Docker's journal, the change marked for
// the next restart with the InvocationID read before it, and the record written all the same,
// since it follows the file whatever the restart did: a first run's record is there, and an
// answer kept.
func TestServerSetupRestartNotConfirmed(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	out, code := s.run([]string{"FAKE_RESTART_STUCK=1", remote.RestartWaitEnv + "=1"}, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || !strings.Contains(out, "error: Docker's restart did not end in a second") || !strings.Contains(out, "$ journalctl -u docker.service") ||
		markerID(host) != "inv1" || !strings.Contains(out, "devopsy: Docker needs a restart to take daemon.json (logs, live-restore, default-address-pools)\n"+pendingRebootSaid) {
		t.Errorf("(%d):\n%s", code, out)
	}
	if rec := readRecordOf(t, s); rec["logs"] != (setup.Entry{Applied: setup.Parts[0].Want}) {
		t.Errorf("the record: %+v", rec)
	}
}

// A root run proves its script's lines with a token of its own, which the devopsy that starts it
// hands it on its stdin and reads its stderr by, and passes them on as its own lines in the
// session: the put dockerd's check refuses, said by the script, is devopsy's, and dockerd's words
// that start the same stay plain, the session's token never reaching docker (the fake's
// proofKept).
func TestRootRunProvesItsOwnLines(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	write(t, filepath.Join(filepath.Dir(host), "bin", "dockerd"), "#!/bin/sh\necho 'devopsy: error: forged by dockerd' >&2\nexit 1\n", 0o755)
	write(t, filepath.Join(host, setup.DaemonFile), `{"default-address-pools":[{"base":"10.200.0.0/16","size":24}]}`, 0o644)
	out, code := s.run([]string{remote.ProofEnv + "=" + proofToken}, remote.ServerSetupFlag, "apply")
	read := readProven([]byte(out), proofToken)
	refused := "[P:" + report.Line(report.ErrorLevel, filepath.Join(host, setup.DaemonFile)+" did not pass its check") + "]"
	if code != 1 || !strings.Contains(read, refused) || !strings.Contains(read, "devopsy: error: forged by dockerd\n") || strings.Contains(read, "[P:devopsy: error: forged") {
		t.Errorf("the root run's lines (%d), read by the session's token:\n%s", code, read)
	}
}

// A root run that ends on its own exit before its restart (dockerd refusing daemon.json, 4;
// a put not written, 5) is no restart asked, though an earlier run's marker holds Docker's
// InvocationID (a change pending): the marker says a restart was asked only with this run's
// token. Its failure is said, nothing is waited for, and answers for a daemon.json it never
// put are not recorded, to be asked again.
func TestServerSetupAFailedRunIsNoRestartAsked(t *testing.T) {
	t.Parallel()
	for name, broken := range map[string]func(t *testing.T, host string){
		"dockerd refuses the file": func(t *testing.T, host string) {
			write(t, filepath.Join(filepath.Dir(host), "bin", "dockerd"), "#!/bin/sh\necho 'invalid' >&2\nexit 1\n", 0o755)
		},
		"a put not written": func(t *testing.T, host string) {
			write(t, filepath.Join(host, setup.SysctlFile), "# someone's\n", 0o644)
			replaceFake(t, filepath.Join(filepath.Dir(host), "bin", "mv"), "#!/bin/sh\nfor a; do case $a in *"+filepath.Base(setup.SysctlFile)+") exit 1 ;; esac; done\nexec /bin/mv \"$@\"\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, host := setupServer(t)
			pools := `{"default-address-pools":[{"base":"10.200.0.0/16","size":24}]}`
			write(t, filepath.Join(host, setup.DaemonFile), pools, 0o644)
			// The pools kept, the rest put, Docker not restarted: the marker holds inv1.
			if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--keep", "default-address-pools="+setup.Digest(pools)); code != 0 || readString(filepath.Join(host, setup.RestartMarker)) != "inv1\n" {
				t.Fatalf("the first run, marked (%d):\n%s", code, out)
			}
			// The pools changed since, and replaced by this run's answer, which it records only
			// with daemon.json put.
			d, _ := setup.ParseDaemon([]byte(readString(filepath.Join(host, setup.DaemonFile))))
			part, _ := setup.PartNamed("default-address-pools")
			part.Want = `{"default-address-pools":[{"base":"10.100.0.0/16","size":24}]}`
			text, _, err := d.Merge([]setup.Part{part})
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(host, setup.DaemonFile), string(text), 0o644)
			broken(t, host)
			out, code := s.run([]string{remote.RestartWaitEnv + "=1"}, remote.ServerSetupFlag, "apply", "--replace", "default-address-pools="+setup.Digest(part.Want), "--restart")
			// Said once, by the run itself: no second error for its exit.
			if code != 1 || strings.Count(out, "devopsy: error: ") != 1 {
				t.Errorf("the run's failure not said once (%d):\n%s", code, out)
			}
			if strings.Contains(out, "Docker's restart did not end") || strings.Contains(readString(filepath.Join(host, "systemctl.log")), "restart --no-block") {
				t.Errorf("a restart never asked was waited for:\n%s", out)
			}
			if readRecordOf(t, s)["default-address-pools"] != (setup.Entry{Kept: pools}) || !strings.Contains(out, "its answers are asked again") {
				t.Errorf("an answer for a daemon.json never put recorded: %+v\n%s", readRecordOf(t, s), out)
			}
		})
	}
}

// A restart not confirmed with Docker still answering raises the reboot flag by a root run;
// that run failing is said as it is, after the failure it follows from (its lines held, its
// shell's words too), never as a Docker that does not answer, and the firewall's step still
// goes.
func TestServerSetupRestartNotConfirmedMarkFails(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if err := os.MkdirAll(filepath.Join(host, remote.RebootRequired+".pkgs"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code := s.run([]string{"FAKE_RESTART_STUCK=1", remote.RestartWaitEnv + "=1"}, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || !strings.Contains(out, "Docker's restart did not end in a second") || !strings.Contains(out, "nothing was flagged for a reboot: ") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if strings.Contains(out, "Docker does not answer") || !fileExists(filepath.Join(host, remote.FirewallScript)) {
		t.Errorf("a failed mark said as Docker down, or the firewall stopped by it:\n%s", out)
	}
	if mark := strings.Index(out, remote.RebootRequired+".pkgs"); mark < strings.Index(out, "Docker's restart did not end in a second") {
		t.Errorf("the mark's run said before the failure it follows from:\n%s", out)
	}
}

// A project user's release checks nothing of the server: its tree is --project-users add's,
// and its Docker the door's.
func TestServerReadySkipsAProjectUser(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "missing")
	if errs := serverReady(missing, "devopsy@vm1:", true); len(errs) != 0 {
		t.Errorf("a project user: %v", errs)
	}
	if errs := serverReady(missing, "devopsy@vm1:", false); len(errs) == 0 {
		t.Error("the deploy user: nothing refused")
	}
}

// --project-users add refuses, before anything else and before it changes anything, a release
// root that is not the deploy user's directory, a project user's tree going there, its fix
// --server-setup on the server as the session named it.
func TestProjectUsersAddRefusesARootNotReady(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	root := filepath.Join(t.TempDir(), "missing")
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  root: "+root+"\ndoor:\n  space: "+filepath.Join(home, "space")+"\n", 0o644)
	// The door's tools there, which add refuses without first.
	tools := t.TempDir()
	for _, name := range []string{"sudo", "visudo", "setfacl"} {
		write(t, filepath.Join(tools, name), "#!/bin/sh\n", 0o755)
	}
	c := exec.Command(binary, remote.ProjectUsersFlag, "add", "shop")
	c.Env = []string{remote.ServerEnv + "=devopsy@vm1:", "DEVOPSY_HOME=" + home, "HOME=" + home, "PATH=" + tools + ":/usr/bin:/bin"}
	out, _ := c.CombinedOutput()
	if c.ProcessState.ExitCode() != 1 || !strings.Contains(string(out), "the release root "+root+" is missing: no project user made\ndevopsy: | to fix it:\ndevopsy: | run the server's setup, which makes it the deploy user's:\ndevopsy: | $ devopsy @devopsy@vm1: --server-setup\n") || fileExists(root) {
		t.Errorf("(%d):\n%s", c.ProcessState.ExitCode(), out)
	}
}

// A message for the server's admin goes into the activity log by its code alone, an admin-code
// note each time it is said: inside an operation (an add refused for W0002, the space
// unguarded), its end carrying none, and with none open (a listing refused for W0014, the door's
// settings that do not read, twice).
func TestAdminCodesLogged(t *testing.T) {
	t.Parallel()
	home, host, root := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  root: "+root+"\ndoor:\n  space: "+filepath.Join(home, "space")+"\n", 0o644)
	tools := t.TempDir()
	for _, name := range []string{"sudo", "visudo", "setfacl"} {
		write(t, filepath.Join(tools, name), "#!/bin/sh\n", 0o755)
	}
	run := func(args ...string) string {
		c := exec.Command(binary, args...)
		c.Env = []string{"DEVOPSY_HOME=" + home, "HOME=" + home, "PATH=" + tools + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}
		out, _ := c.CombinedOutput()
		return string(out)
	}
	out := run(remote.ProjectUsersFlag, "add", "shop")
	ls := activityLines(t, host)
	if len(ls) != 3 || ls[1].Kind != activity.KindAdminCode || ls[1].Code != report.SpaceUnguarded.ID || ls[1].Op != ls[0].Op ||
		ls[2].Kind != activity.KindProjectUserAdd || ls[2].Result != activity.ResultRefused || ls[2].Code != "" || !strings.Contains(out, report.SpaceUnguarded.Msg()) {
		t.Fatalf("the add's lines %+v:\n%s", ls, out)
	}
	write(t, filepath.Join(home, "door", "users", "devopsy-x.yaml"), "project: x\nshell: /bin/sh\n", 0o644)
	for range 2 {
		out = run(remote.ProjectUsersFlag, "list")
	}
	ls = activityLines(t, host)
	listed := func(l activity.Line) bool {
		return l.Kind == activity.KindAdminCode && l.Code == report.DoorConfigUnread.ID && l.Env == ""
	}
	if len(ls) != 5 || !listed(ls[3]) || !listed(ls[4]) || !strings.Contains(out, report.DoorConfigUnread.Msg()) {
		t.Errorf("the listings' lines %+v:\n%s", ls[3:], out)
	}
}

// The apply waits for another holding its lock, saying so and how long it took, and goes on
// once it is free.
func TestServerSetupApplyWaitsForAnother(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	lockPath := setup.LockPath(filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile))
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(t.TempDir(), "out")
	f, err := os.Create(outFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c := exec.Command(binary, remote.ServerSetupFlag, "apply")
	c.Dir, c.Env, c.Stdout, c.Stderr = s.project, s.env, f, f
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); !strings.Contains(readString(outFile), "waiting for another setup of this server, up to 10 minutes"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("no wait said:\n%s", readString(outFile))
		}
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := c.Wait(); err != nil || !strings.Contains(readString(outFile), "done waiting for another setup of this server (") {
		t.Errorf("%v:\n%s", err, readString(outFile))
	}
}

// stoppingSystemctl replaces setupServer's systemctl with one whose restart, as systemd does it,
// stops Docker first and starts it later: the restart takes the root run's container down
// (FAKE_RESTART_CUTS), and docker.service's InvocationID stays the old one until the new
// daemon starts, which this fake makes the second read of it after the cut. extra is more
// case arms, for properties a test needs.
func stoppingSystemctl(t *testing.T, s *syncSetup, extra string) {
	t.Helper()
	write(t, filepath.Join(filepath.Dir(s.root), "bin", "systemctl"), `#!/bin/sh
`+killParent+testfile.Waits+`h=$DEVOPSY_INTERNAL_HOST_ROOT
echo "systemctl $*" >>"$h/systemctl.log"
case "$*" in
  "show -p ActiveState --value docker.service") echo active ;;
  "show -p InvocationID --value docker.service"|"show -p ActiveState,Result,InvocationID docker.service")
    if [ -e "$h/restarting" ]; then
      n=$(($(cat "$h/reads" 2>/dev/null || echo 0) + 1)); echo "$n" >"$h/reads"
      [ "$n" -lt 2 ] || { echo inv2 >"$h/invocation"; cp "$h/docker-info.after" "$h/docker-info.json"; rm -f "$h/restarting"; }
    fi
    case $3 in *,*) echo "ActiveState=activating"; echo "Result=success"; printf 'InvocationID=' ;; esac
    cat "$h/invocation" ;;
  "restart --no-block docker.service")
    if [ -n "${FAKE_RESTART_CUTS:-}" ]; then : >"$h/restarting"; killParent; exit 0; fi
    echo inv2 >"$h/invocation"; cp "$h/docker-info.after" "$h/docker-info.json" ;;
`+firewallUnitFake+shutdownUnitsFake+extra+`
esac
`, 0o755)
}

// A part half in daemon.json and half in docker.service's flags (log-opts in the file, the log
// driver a flag's) is the flags': never pending, so --server-setup --yes never restarts Docker
// for values a restart never brings, and raises no restart flag.
func TestServerSetupPartHalfInFlagsIsNotPending(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	stoppingSystemctl(t, s, `  "show -p ExecStart --value docker.service") echo "{ path=/usr/bin/dockerd ; argv[]=/usr/bin/dockerd -H fd:// --log-driver=journald ; ignore_errors=no }" ;;`)
	const text = `{"log-opts":{"tag":"web"},"live-restore":true,"default-address-pools":[{"base":"172.16.0.0/12","size":24},{"base":"192.168.0.0/16","size":24}]}`
	write(t, filepath.Join(host, setup.DaemonFile), text, 0o644)
	name, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	// Docker has taken the file, its log driver journald from docker.service's --log-driver.
	info := `{"Name":"` + name + `","LoggingDriver":"journald","LiveRestoreEnabled":true,"DockerRootDir":"/var/lib/docker","DefaultAddressPools":[{"Base":"172.16.0.0/12","Size":24},{"Base":"192.168.0.0/16","Size":24}]}`
	write(t, filepath.Join(host, "docker-info.json"), info, 0o644)
	write(t, filepath.Join(host, "docker-info.after"), info, 0o644)
	if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--keep", "logs="+setup.Digest(`{"log-opts":{"tag":"web"}}`)); code != 0 {
		t.Fatalf("the keep (%d):\n%s", code, out)
	}
	out, code := s.run(nil, remote.ServerSetupFlag, "facts")
	var f setup.Facts
	if err := json.Unmarshal([]byte(out[strings.Index(out, "{"):]), &f); err != nil || code != 0 {
		t.Fatalf("facts (%d, %v):\n%s", code, err, out)
	}
	if f.Pending {
		t.Errorf("pending, though Docker took the file: %+v", f.Parts)
	}
	out, code = s.run([]string{remote.RestartWaitEnv + "=1"}, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 || strings.Contains(readString(filepath.Join(host, "systemctl.log")), "restart --no-block") || fileExists(filepath.Join(host, remote.RebootRequired)) {
		t.Errorf("Docker restarted for nothing (%d):\n%s", code, out)
	}
}

// log-opts set by docker.service's flags (--log-opt), which docker info never shows, is the
// flags': the logs part is never put beside it, which would keep Docker from starting on a
// directive both in a flag and in the file. The fake dockerd refuses as the real one does when
// given the service's flags, which the setup reads from the unit (ExecStart).
func TestServerSetupLogOptsSetByAFlagNeverPut(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	stoppingSystemctl(t, s, `  "show -p ExecStart --value docker.service") echo "{ path=/usr/bin/dockerd ; argv[]=/usr/bin/dockerd -H fd:// --containerd=/run/containerd/containerd.sock --log-opt max-size=10m ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }" ;;
  "show -p MainPID --value docker.service") echo 4242 ;;`)
	write(t, filepath.Join(host, "proc", "4242", "cmdline"), "/usr/bin/dockerd\x00-H\x00fd://\x00--containerd=/run/containerd/containerd.sock\x00--log-opt\x00max-size=10m\x00", 0o644)
	write(t, filepath.Join(filepath.Dir(s.root), "bin", "dockerd"), `#!/bin/sh
flag= file=
for a; do case $a in --log-opt|--log-opt=*) flag=1 ;; esac; done
while [ $# -gt 0 ]; do [ "$1" != --config-file ] || file=$2; shift; done
if [ -n "$flag" ] && grep -q '"log-opts"' "$file"; then
  echo "unable to configure the Docker daemon with file $file: the following directives are specified both as a flag and in the configuration file: log-opts" >&2
  exit 1
fi
echo 'configuration OK'
`, 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if strings.Contains(readString(filepath.Join(host, setup.DaemonFile)), `"log-opts"`) {
		t.Errorf("log-opts put in daemon.json while docker.service sets --log-opt (%d):\n%s\ndaemon.json:\n%s", code, out, readString(filepath.Join(host, setup.DaemonFile)))
	}
}

// A restart that leaves Docker down: not confirmed in time, an error saying plainly that
// nothing was flagged for a reboot, since the root run that raises the flag needs Docker; the
// marker, written before the restart was asked, still says Docker has yet to take daemon.json.
func TestServerSetupRestartLeavesDockerDown(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	out, code := s.run([]string{"FAKE_RESTART_DOWN=1", remote.RestartWaitEnv + "=1"}, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || !strings.Contains(out, "error: Docker's restart did not end in a second") || !strings.Contains(out, "Docker does not answer, so nothing was flagged for a reboot") ||
		markerID(host) != "inv1" || fileExists(filepath.Join(host, remote.RebootRequired)) {
		t.Errorf("(%d):\n%s", code, out)
	}
}

// A restart that takes the root run's container down, as a real one does when the old daemon
// stops, before its new InvocationID: the marker the run wrote says the restart was asked, so
// the apply waits for Docker to come back rather than calling the run a failure, and writes
// the record.
func TestServerSetupRestartCutsItsOwnRun(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	stoppingSystemctl(t, s, "")
	out, code := s.run([]string{"FAKE_RESTART_CUTS=1"}, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 || !strings.Contains(out, "Docker restarted, with daemon.json's values") {
		t.Errorf("(%d):\n%s", code, out)
	}
	if !fileExists(filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile)) {
		t.Errorf("no record after a restart that went:\n%s\nsystemctl:\n%s", out, readString(filepath.Join(host, "systemctl.log")))
	}
}

// A .. in the release root, or in a link's target, goes up from where the link before it led,
// as the system resolves it, so the root made and the mounts drop-in are for the path releases
// use.
func TestResolveRootGoesUpFromALinksTarget(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "real", "sub", ".keep"), "", 0o644)
	if err := os.Symlink(filepath.Join(dir, "real", "sub"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir+"/link/../other", filepath.Join(dir, "up")); err != nil {
		t.Fatal(err)
	}
	for root, want := range map[string]string{
		dir + "/link/../made": filepath.Join(dir, "real", "made"),
		dir + "/up/srv":       filepath.Join(dir, "real", "other", "srv"),
	} {
		if got := resolveRoot(root); got != want {
			t.Errorf("resolveRoot(%s) = %s, want %s", root, got, want)
		}
	}
	// The system's own answer for the first, once it is there.
	if err := os.Mkdir(filepath.Join(dir, "real", "made"), 0o755); err != nil {
		t.Fatal(err)
	}
	if real, err := filepath.EvalSymlinks(dir + "/link/../made"); err != nil || real != filepath.Join(dir, "real", "made") {
		t.Fatalf("the system resolves it to %s, %v", real, err)
	}
}

// A release root that is a link to / is refused as / is, never given to the deploy user.
func TestServerSetupRefusesARootLinkedToSlash(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root owns /: nothing to give")
	}
	s, _ := setupServer(t)
	link := filepath.Join(filepath.Dir(s.root), "slash")
	if err := os.Symlink("/", link); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(filepath.Dir(s.root), "home", "config.yaml"), "releases:\n  root: "+link+"\n", 0o644)
	out, _ := s.run(nil, remote.ServerSetupFlag, "facts")
	i := strings.Index(out, "{")
	if i < 0 {
		return // refused before any facts
	}
	var f setup.Facts
	if err := json.Unmarshal([]byte(out[i:]), &f); err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if f.Root == "/" && len(f.Refusals) == 0 {
		t.Errorf("the release root is / with no refusal, its action %q:\n%s", f.RootAction, out)
	}
}

// An apply cut between its root run and its record leaves every part it put in sync, which
// needs no record: the next run puts nothing, and writes the record.
func TestServerSetupCutBeforeTheRecord(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run([]string{"FAKE_CUT_AFTER_ROOT=1"}, remote.ServerSetupFlag, "apply"); code == 0 || fileExists(filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile)) {
		t.Fatalf("the cut apply (%d):\n%s", code, out)
	}
	d, _ := setup.ParseDaemon([]byte(readString(filepath.Join(host, setup.DaemonFile))))
	for _, p := range setup.Parts {
		if d.Observed(p) != p.Want {
			t.Fatalf("%s not put before the cut", p.Name)
		}
	}
	out, code := s.run(nil, remote.ServerSetupFlag, "apply")
	if code != 0 || strings.Contains(out, "wrote "+setup.DaemonFile) || !strings.Contains(out, "this server is set up by devopsy now") {
		t.Errorf("the next apply (%d):\n%s", code, out)
	}
	if rec := readRecordOf(t, s); rec["logs"] != (setup.Entry{Applied: setup.Parts[0].Want}) {
		t.Errorf("the record: %+v", rec)
	}
}

// The facts carry the server's projects for the restart's question, the deploy user's and the
// project users', whose releases a restart cuts: their trees are theirs, never walked or
// locked. The apply says nothing of them, the question having said it.
func TestServerSetupFactsNameProjects(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	home := filepath.Join(filepath.Dir(s.root), "home")
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  root: "+s.root+"\ndoor:\n  space: "+filepath.Join(home, "space")+"\n", 0o644)
	write(t, filepath.Join(home, "door", "users", "devopsy-blog.yaml"), "project: blog\n", 0o600)
	firewallLoaded(t, host, true)
	if err := os.MkdirAll(filepath.Join(s.root, "shop", "prod", "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	f, out, code := setupFactsOf(s)
	if code != 0 || !slices.Equal(f.UserProjects, []string{"blog"}) || !slices.Equal(f.Projects, []string{"shop"}) {
		t.Errorf("facts (%d): %q, %q\n%s", code, f.Projects, f.UserProjects, out)
	}
	if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--restart"); code != 0 || strings.Contains(out, "releases are not waited for") {
		t.Errorf("apply (%d):\n%s", code, out)
	}
}

// The checks again after an apply keep it honest: a live buffer the root run could not raise
// (sysctl refusing, as in a container that may not write it) fails the apply, naming the key,
// its value and the reboot that loads the file, while the file itself is put.
func TestServerSetupApplyFailsWhatDidNotHold(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	write(t, filepath.Join(filepath.Dir(s.root), "bin", "sysctl"), "#!/bin/sh\nexit 1\n", 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || !strings.Contains(out, "error: what was applied did not hold") ||
		!strings.Contains(out, "net.core.rmem_max is 212992, below 7500000, until a reboot loads /etc/sysctl.d/90-devopsy-net.conf") ||
		!strings.Contains(out, "wrote /etc/sysctl.d/90-devopsy-net.conf") {
		t.Errorf("(%d):\n%s", code, out)
	}
}

// binaryVersion is the test binary's devopsy version, as --version says it.
func binaryVersion(t *testing.T) string {
	t.Helper()
	out, err := exec.Command(binary, "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	first, _, _ := strings.Cut(string(out), "\n")
	return strings.TrimPrefix(first, "devopsy ")
}

// A restart whose start systemd refuses (its start limit hit) ends the wait at once, not at
// its bound: the error names the unit's result, the journal, and the two commands that start
// Docker again as root.
func TestServerSetupRestartRefusedBySystemd(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	start := time.Now()
	out, code := s.run([]string{"FAKE_RESTART_FAILS=start-limit-hit"}, "@devopsy@one:", "--server-setup", "--yes")
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("the wait went on for %s, though the unit failed", took)
	}
	if code != 1 || !strings.Contains(out, "error: Docker did not start again: start-limit-hit") || !strings.Contains(out, "$ journalctl -u docker.service") ||
		!strings.Contains(out, "$ systemctl reset-failed docker.service\n") || !strings.Contains(out, "$ systemctl start docker\n") ||
		markerID(host) != "inv1" {
		t.Errorf("(%d):\n%s", code, out)
	}
	if !strings.Contains(readString(filepath.Join(host, "systemctl.log")), "systemctl reset-failed docker.service\nsystemctl daemon-reload\nsystemctl restart --no-block docker.service\n") {
		t.Errorf("the start counter not cleared before the restart:\n%s", readString(filepath.Join(host, "systemctl.log")))
	}
}

// markerID is the restart marker's InvocationID, what pending compares, a restart's token
// after it aside.
func markerID(host string) string {
	id, _, _ := strings.Cut(strings.TrimSpace(readString(filepath.Join(host, setup.RestartMarker))), " ")
	return id
}

// firewallLoaded makes host's firewall as devopsy's install leaves it, with a door's chains
// too (door) or not: its pieces, in their modes, the unit's boot link, the door's groups,
// and its loader run on setupServer's fake iptables, which leaves the mark.
func firewallLoaded(t *testing.T, host string, door bool) {
	t.Helper()
	defer func() {
		if door {
			write(t, filepath.Join(host, "etc", "group"), remote.DoorGroup+":x:61001:\n"+remote.DoorRunGroup+":x:61002:\n", 0o644)
		}
		load := exec.Command(filepath.Join(host, remote.FirewallScript))
		load.Env = []string{"PATH=" + filepath.Join(filepath.Dir(host), "bin") + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host, remote.FirewallMarkEnv + "=" + filepath.Join(host, remote.FirewallMark),
			remote.FirewallCgroupRootEnv + "=" + filepath.Join(host, "sys", "fs", "cgroup")}
		if out, err := load.CombinedOutput(); err != nil {
			t.Fatalf("the loader: %v: %s", err, out)
		}
	}()
	for p, f := range remote.FirewallFiles(door) {
		write(t, filepath.Join(host, p), f.Text, f.Mode)
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Join(host, remote.FirewallUnitLink)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(remote.FirewallUnit, filepath.Join(host, remote.FirewallUnitLink)); err != nil {
		t.Fatal(err)
	}

	what := remote.FirewallContainers
	if door {
		what = remote.FirewallDoor
	}
	write(t, filepath.Join(host, remote.FirewallMark), what+"\n", 0o644)
}

// setupConfig writes the deploy user's config on s, its release root's and more.
func setupConfig(t *testing.T, s *syncSetup, more string) {
	t.Helper()
	home := filepath.Join(filepath.Dir(s.root), "home")
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  root: "+s.root+"\n"+strings.ReplaceAll(more, "$HOME", home), 0o644)
}

// --server-setup loads the metadata firewall on a server with no door, the containers' chain
// alone, its first load among the differences, saying what it cuts; a second run changes
// nothing; firewall: metadata: allow then removes what devopsy put, and a run after that
// changes nothing either.
func TestServerSetupMetadataFirewall(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 || !strings.Contains(out, "metadata firewall") || !strings.Contains(out, "which cuts an app running here off from what it reads there") ||
		!strings.Contains(out, "loaded devopsy's firewall: containers kept off the cloud's metadata services") {
		t.Fatalf("the first load (%d):\n%s", code, out)
	}
	for p, f := range remote.FirewallFiles(false) {
		if fi, err := os.Stat(filepath.Join(host, p)); readString(filepath.Join(host, p)) != f.Text || err != nil || fi.Mode().Perm() != f.Mode {
			t.Errorf("%s not devopsy's", p)
		}
	}
	jump := "raw PREROUTING -j " + remote.FirewallContainerChain + "\n"
	if fileExists(filepath.Join(host, remote.FirewallDockerDropIn)) || readString(filepath.Join(host, "fw.iptables.jumps")) != jump ||
		strings.Contains(readString(filepath.Join(host, "fw.iptables.chain")), "*filter") || readString(filepath.Join(host, remote.FirewallMark)) != remote.FirewallContainers+"\n" {
		t.Errorf("loaded otherwise:\n%s", readString(filepath.Join(host, "iptables.log")))
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || !strings.Contains(out, "nothing to change") {
		t.Errorf("a second run (%d):\n%s", code, out)
	}
	setupConfig(t, s, "firewall:\n  metadata: allow\n")
	out, code = s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 || !strings.Contains(out, "removed devopsy's firewall (firewall: metadata: allow)") || fileExists(filepath.Join(host, remote.FirewallScript)) ||
		readString(filepath.Join(host, "fw.iptables.jumps")) != "" || fileExists(filepath.Join(host, "fw.iptables.chain")) || fileExists(filepath.Join(host, remote.FirewallMark)) {
		t.Errorf("allow (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || !strings.Contains(out, "nothing to change") {
		t.Errorf("a run after allow (%d):\n%s", code, out)
	}
}

// The install loads the firewall by its unit where systemd answers, its result then the
// load's own. The fake iptables notes each insert made outside the unit.
func TestServerSetupLoadsTheFirewallByItsUnit(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	bin := filepath.Join(filepath.Dir(host), "bin")
	for _, c := range []string{"iptables", "ip6tables"} {
		moveAside(t, bin, c)
		write(t, filepath.Join(bin, c), `#!/bin/sh
h=$DEVOPSY_INTERNAL_HOST_ROOT
case "$*" in
  *" -I PREROUTING 1 "*) [ -n "${FAKE_BY_UNIT:-}" ] || echo "outside the unit: $(basename "$0") $*" >>"$h/overlap" ;;
esac
exec "$(dirname "$0")/orig/$(basename "$0")" "$@"
`, 0o755)
	}
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 || !strings.Contains(readString(filepath.Join(host, "systemctl.log")), "systemctl start devopsy-firewall.service\n") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if o := readString(filepath.Join(host, "overlap")); o != "" {
		t.Errorf("the install loaded the firewall outside its unit:\n%s", o)
	}
}

// Under --upgrade, which loads again the kind of firewall loaded, the firewall's run says its
// failed load as a warning, at the apply's level, and once: never its exit after its words.
func TestUpgradeSaysTheFirewallsFailureAsAWarning(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	write(t, filepath.Join(filepath.Dir(s.root), "home", "server.yaml"), "devopsy: 0.1.0\n", 0o600)
	firewallLoaded(t, host, false)
	if err := os.Chmod(filepath.Join(host, remote.FirewallScript), 0o644); err != nil {
		t.Fatal(err)
	}
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "iptables-restore"), "#!/bin/sh\nexit 1\n")
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || !strings.Contains(out, "did not load devopsy's firewall") {
		t.Fatalf("the firewall's failed load not said (%d):\n%s", code, out)
	}
	if strings.Contains(out, "devopsy: error: ") || strings.Contains(out, "exit status") {
		t.Errorf("an error said by an --upgrade that exits %d, or the run's exit said after its own words:\n%s", code, out)
	}
}

// moveAside moves bin's fake name into bin/orig, under the same name, for a wrapper to call:
// setupServer's iptables keeps its state by its own name.
func moveAside(t *testing.T, bin, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(bin, "orig"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(bin, name), filepath.Join(bin, "orig", name)); err != nil {
		t.Fatal(err)
	}
}

// A firewall whose unit's last load failed (its result kept, its mark gone with the load)
// reads "to load again", the unit's result in the words; --server-setup loads it by the
// unit, and the check after holds. The result a unit left is never the judge: one left
// failed while a later load went through (by the loader run with no systemd) leaves the
// firewall in sync.
func TestServerSetupFirewallLoadedAgainAfterItsUnitFailed(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 {
		t.Fatalf("the first load (%d):\n%s", code, out)
	}
	// The unit's run of the loader fails once, as at a boot whose iptables refused.
	restore := filepath.Join(filepath.Dir(s.root), "bin", "iptables-restore")
	good := readString(restore)
	write(t, restore, "#!/bin/sh\nexit 1\n", 0o755)
	unit := exec.Command(filepath.Join(filepath.Dir(s.root), "bin", "systemctl"), "start", "devopsy-firewall.service")
	unit.Env = s.env
	if out, err := unit.CombinedOutput(); err == nil {
		t.Fatalf("the unit's failed load ran fine:\n%s", out)
	}
	write(t, restore, good, 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 || !strings.Contains(out, "W0001: the server's firewall is not loaded as devopsy loads it") || !strings.Contains(out, "devopsy-firewall.service: exit-code") ||
		!strings.Contains(out, "loaded devopsy's firewall") || strings.Contains(out, "did not hold") {
		t.Errorf("loaded again after its unit failed (%d):\n%s", code, out)
	}
	write(t, filepath.Join(host, "fwresult"), "exit-code\n", 0o644)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || !strings.Contains(out, "nothing to change") {
		t.Errorf("a unit's stale result judged the firewall (%d):\n%s", code, out)
	}
}

// --upgrade never makes the metadata firewall's first load, which can cut an app off: it
// leaves a server without it and says --server-setup loads it; once loaded, it puts a piece
// back as any of devopsy's own, the loader's lost exec bit too, and loads it.
func TestServerSetupUpgradeLeavesTheFirstFirewallLoad(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || !strings.Contains(out, "warning: --upgrade leaves the metadata firewall to --server-setup: containers reach the cloud's metadata services") || fileExists(filepath.Join(host, remote.FirewallScript)) {
		t.Errorf("not loaded (%d):\n%s", code, out)
	}
	firewallLoaded(t, host, false)
	if err := os.Remove(filepath.Join(host, remote.FirewallUnit)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(host, remote.FirewallScript), 0o644); err != nil {
		t.Fatal(err)
	}
	out, code = s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if fi, err := os.Stat(filepath.Join(host, remote.FirewallScript)); code != 0 || readString(filepath.Join(host, remote.FirewallUnit)) != remote.FirewallFiles(false)[remote.FirewallUnit].Text ||
		err != nil || fi.Mode().Perm() != 0o755 || !strings.Contains(out, "loaded devopsy's firewall") || strings.Contains(out, "warning: --upgrade leaves the metadata firewall") {
		t.Errorf("loaded, a piece gone and the loader's mode changed (%d):\n%s", code, out)
	}
}

// --upgrade keeps the kind of firewall loaded: a door's loader stays the door's with door:
// gone from the config, never overwritten by the containers' alone; the containers' alone
// is not made the door's when door: comes, nor removed for allow; each it leaves, it says,
// with what does it.
func TestServerSetupUpgradeKeepsTheFirewallsKind(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	firewallLoaded(t, host, true)
	doors := remote.FirewallFiles(true)[remote.FirewallScript].Text
	if out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade"); code != 0 || readString(filepath.Join(host, remote.FirewallScript)) != doors || strings.Contains(out, "firewall") {
		t.Errorf("the door's loader with door: gone (%d):\n%s", code, out)
	}
	s2, host2 := setupServer(t)
	firewallLoaded(t, host2, false)
	containers := remote.FirewallFiles(false)[remote.FirewallScript].Text
	for more, said := range map[string]string{
		"door:\n  space: $HOME/space\n":  "door: is in this server's config, and devopsy's firewall loads the containers' chain alone",
		"firewall:\n  metadata: allow\n": "firewall: metadata: allow, and devopsy's firewall still there",
	} {
		setupConfig(t, s2, more)
		out, code := s2.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
		if code != 0 || !strings.Contains(out, "warning: --upgrade leaves the metadata firewall to --server-setup: "+said) || readString(filepath.Join(host2, remote.FirewallScript)) != containers ||
			readString(filepath.Join(host2, remote.FirewallMark)) != remote.FirewallContainers+"\n" {
			t.Errorf("the containers' loaded, %q (%d):\n%s", more, code, out)
		}
	}
}

// firewall: metadata: allow where the door's firewall is wanted is refused, the firewall
// left as it is, the rest of the setup applied and the run failing: with door: in the
// config, its project users' containers never reach a metadata service; with the door's
// loaded and door: gone, devopsy never takes a door's firewall off. Under --upgrade the
// refusal is a warning, and the door's firewall stays.
func TestServerSetupRefusesAllowWithADoor(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	setupConfig(t, s, "firewall:\n  metadata: allow\ndoor:\n  space: $HOME/space\n")
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || !strings.Contains(out, "metadata firewall: firewall: metadata: allow, on a server with door: in its config") || !fileExists(filepath.Join(host, setup.DaemonFile)) || fileExists(filepath.Join(host, remote.FirewallScript)) {
		t.Errorf("with door: (%d):\n%s", code, out)
	}
	setupConfig(t, s, "firewall:\n  metadata: allow\n")
	firewallLoaded(t, host, true)
	out, code = s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || !strings.Contains(out, "metadata firewall: firewall: metadata: allow, on a server where the door's firewall is loaded: devopsy never takes a door's firewall off a server") || readString(filepath.Join(host, remote.FirewallMark)) != remote.FirewallDoor+"\n" {
		t.Errorf("the door's loaded, door: gone (%d):\n%s", code, out)
	}
	out, code = s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || !strings.Contains(out, "warning: metadata firewall: firewall: metadata: allow") || !fileExists(filepath.Join(host, remote.FirewallDockerDropIn)) ||
		readString(filepath.Join(host, remote.FirewallMark)) != remote.FirewallDoor+"\n" {
		t.Errorf("under --upgrade (%d):\n%s", code, out)
	}
}

// --server-setup on a server with door: and no firewall makes the door's first load: its
// differences say the door's chains load too, and its apply makes the door's groups, writes
// the door's loader and Docker's drop-in, loads it by its unit and marks it the door's, and
// the check after reads it as devopsy loads it, the daemon's jump on docker.service's cgroup
// included.
func TestServerSetupMakesADoorsFirstFirewallLoad(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	setupConfig(t, s, "door:\n  space: $HOME/space\n")
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if !strings.Contains(out, "with door:, the door's chains load with it") {
		t.Errorf("the differences (%d):\n%s", code, out)
	}
	for p, f := range remote.FirewallFiles(true) {
		if readString(filepath.Join(host, p)) != f.Text {
			t.Errorf("%s not the door's", p)
		}
	}
	jumps := readString(filepath.Join(host, "fw.iptables.jumps"))
	if g := readString(filepath.Join(host, "etc", "group")); !strings.Contains(g, remote.DoorGroup+":") || !strings.Contains(g, remote.DoorRunGroup+":") ||
		readString(filepath.Join(host, remote.FirewallMark)) != remote.FirewallDoor+"\n" || !strings.Contains(jumps, "-j "+remote.DoorChain) || !strings.Contains(jumps, "-j "+remote.FirewallContainerChain) {
		t.Errorf("loaded otherwise, groups %q, jumps:\n%s", g, jumps)
	}
	if code != 0 || strings.Contains(out, "did not load") {
		t.Errorf("the check after (%d):\n%s", code, out)
	}
}

// An apply that loaded the firewall holds, whatever a load beside it does (Docker's start, a
// start of the unit by hand) under way while the apply checks. A load under way leaves the last good
// mark, so the check, --server-info and --upgrade read the firewall loaded meanwhile.
//
// The fake systemctl runs the loader at the install's read of the chains, after its own load,
// as Docker's start or a start of the unit by hand would, and the install goes on once that
// load began; the fake iptables-restore holds that load until the apply ended.
func TestServerSetupHoldsBesideALoadUnderWay(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	bin := filepath.Join(filepath.Dir(host), "bin")
	moveAside(t, bin, "systemctl")
	write(t, filepath.Join(bin, "systemctl"), `#!/bin/sh
`+testfile.Waits+`h=$DEVOPSY_INTERNAL_HOST_ROOT
if [ "$*" = "show -p ControlGroup --value docker.service" ] && [ ! -e "$h/other-load.began" ] && [ -e "$h/fwresult" ]; then
  ( FAKE_OTHER_LOAD=1 "$h`+remote.FirewallScript+`" >"$h/other-load.out" 2>&1 </dev/null; : >"$h/other-load.done" ) >/dev/null 2>&1 </dev/null &
  waitFor "$h/other-load.began" 60
fi
exec "$(dirname "$0")/orig/systemctl" "$@"
`, 0o755)
	moveAside(t, bin, "iptables-restore")
	write(t, filepath.Join(bin, "iptables-restore"), `#!/bin/sh
`+testfile.Waits+`h=$DEVOPSY_INTERNAL_HOST_ROOT
if [ -n "${FAKE_OTHER_LOAD:-}" ]; then
  : >"$h/other-load.began"
  waitFor "$h/other-load.go" 60
fi
exec "$(dirname "$0")/orig/iptables-restore" "$@"
`, 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	began := fileExists(filepath.Join(host, "other-load.began"))
	// The other load goes on and ends, whatever the apply said.
	write(t, filepath.Join(host, "other-load.go"), "", 0o644)
	waitFile(t, filepath.Join(host, "other-load.done"), "the other load ending", startWait, func() string { return readString(filepath.Join(host, "other-load.out")) })
	if !began {
		t.Fatalf("no load ran beside the apply (%d):\n%s", code, out)
	}
	// The control: the apply's own load went in, and the other after it.
	if !strings.Contains(out, "loaded devopsy's firewall") || strings.TrimSpace(readString(filepath.Join(host, remote.FirewallMark))) != remote.FirewallContainers {
		t.Fatalf("the firewall not loaded (%d), the mark %q:\n%s\n%s", code, readString(filepath.Join(host, remote.FirewallMark)), out, readString(filepath.Join(host, "other-load.out")))
	}
	if code != 0 || strings.Contains(out, "did not hold") {
		t.Errorf("an apply beside a load under way (%d):\n%s", code, out)
	}
}

// A firewall whose boot link to its unit went reads "to load again": no boot would load it.
// --server-setup puts the link back.
func TestServerSetupPutsTheFirewallsBootLinkBack(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	firewallLoaded(t, host, false)
	if err := os.Remove(filepath.Join(host, remote.FirewallUnitLink)); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if to, err := os.Readlink(filepath.Join(host, remote.FirewallUnitLink)); code != 0 || !strings.Contains(out, "W0001: the server's firewall is not loaded as devopsy loads it") || err != nil || to != remote.FirewallUnit {
		t.Errorf("(%d):\n%s", code, out)
	}
}

// --server-info, as the deploy user, on a server whose door: is gone and whose door's firewall
// is loaded: the firewall is the door's, its chains read as root and judged as the door's, in
// sync with no word; the loader is left the door's.
func TestServerInfoKeepsADoorsFirewall(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	firewallLoaded(t, host, true)
	out, code := s.run(nil, "@devopsy@one:", "--server-info")
	if strings.Contains(out, "metadata firewall") || !strings.Contains(readString(s.log), "chroot /host") ||
		readString(filepath.Join(host, remote.FirewallScript)) != remote.FirewallFiles(true)[remote.FirewallScript].Text {
		t.Errorf("(%d):\n%s", code, out)
	}
	// The control: the door's chain gone, the same read says so in the firewall's one line.
	write(t, filepath.Join(host, "fw.iptables.jumps"), "raw PREROUTING -j "+remote.FirewallContainerChain+"\n", 0o644)
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); strings.Count(out, "metadata firewall") != 1 || !strings.Contains(out, "nothing in OUTPUT jumps to "+remote.DoorChain) {
		t.Errorf("the door's jumps gone:\n%s", out)
	}
}

// --server-info reads the chains as root wherever devopsy's firewall is loaded, and warns of
// a wipe (a reload of the server's own firewall, an iptables -F) in the firewall's one line,
// its files and mark in sync; the next --server-setup loads it again. Where none is loaded,
// no root run.
func TestServerInfoSeesAWipedFirewall(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); strings.Contains(readString(s.log), "chroot /host") {
		t.Errorf("a root run with no firewall loaded:\n%s", out)
	}
	firewallLoaded(t, host, false)
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); strings.Contains(out, "metadata firewall") {
		t.Errorf("loaded and right:\n%s", out)
	}
	if err := os.Remove(filepath.Join(host, "fw.iptables.jumps")); err != nil {
		t.Fatal(err)
	}
	out, _ := s.run(nil, "@devopsy@one:", "--server-info")
	if !saysWords(out, "metadata firewall: W0001: the server's firewall is not loaded as devopsy loads it\n") || !strings.Contains(out, "iptables: nothing in PREROUTING jumps to "+remote.FirewallContainerChain) ||
		!strings.Contains(out, "$ devopsy @devopsy@one: --server-setup") {
		t.Errorf("wiped:\n%s", out)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || !strings.Contains(out, "loaded devopsy's firewall") {
		t.Errorf("--server-setup after a wipe (%d):\n%s", code, out)
	}
}

// A timer an earlier install put, which loaded the firewall again every five minutes, is a
// retired piece: its file, devopsy's by its header, or the link to it reads "to load again",
// and the apply (--upgrade's too, which loads again the kind loaded) stops it and removes
// both, leaving an admin's own file at that path as it is.
func TestServerSetupRetiresTheFirewallsTimer(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	firewallLoaded(t, host, false)
	timer := "/etc/systemd/system/devopsy-firewall.timer"
	link := "/etc/systemd/system/timers.target.wants/devopsy-firewall.timer"
	write(t, filepath.Join(host, timer), "# Written by devopsy (devopsy @<server> --project-users add).\n[Timer]\nOnBootSec=5min\n", 0o644)
	if err := os.MkdirAll(filepath.Dir(filepath.Join(host, link)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(timer, filepath.Join(host, link)); err != nil {
		t.Fatal(err)
	}
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); !saysWords(out, "metadata firewall: W0001: the server's firewall is not loaded as devopsy loads it") {
		t.Errorf("a retired timer there, --server-info:\n%s", out)
	}
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if _, err := os.Lstat(filepath.Join(host, link)); code != 0 || fileExists(filepath.Join(host, timer)) || err == nil ||
		!strings.Contains(readString(filepath.Join(host, "systemctl.log")), "systemctl stop devopsy-firewall.timer\n") || !strings.Contains(out, "loaded devopsy's firewall") {
		t.Errorf("the retired timer left (%d):\n%s", code, out)
	}
	// An admin's own file at the timer's path is no piece of devopsy's.
	write(t, filepath.Join(host, timer), "[Timer]\nOnCalendar=daily\n", 0o644)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); readString(filepath.Join(host, timer)) != "[Timer]\nOnCalendar=daily\n" {
		t.Errorf("an admin's timer at its path (%d):\n%s", code, out)
	}
}

// A release says W0001 when the firewall the mark says is loaded is not as devopsy loads it,
// with --server-setup as the fix, and goes on; it says nothing when the firewall is right, and
// costs nothing where nothing is marked loaded or the util image is not there (no root run),
// nor when the read fails (a debug line).
func TestServerReadyWarnsOfAWipedFirewall(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	ready := func(extra ...string) (string, string) {
		t.Helper()
		s.logs()
		out, code := s.run(extra, remote.ServerReadyFlag, "one:")
		docker, _ := s.logs()
		if code != 0 {
			t.Errorf("--server-ready failed (%d):\n%s", code, out)
		}
		return out, docker
	}
	if out, docker := ready(); strings.Contains(docker, "chroot /host") || out != "" {
		t.Errorf("nothing marked loaded: a root run, or words:\n%s\n%s", out, docker)
	}
	firewallLoaded(t, host, false)
	if out, docker := ready(); !strings.Contains(docker, "chroot /host") || out != "" {
		t.Errorf("loaded and right:\n%s\n%s", out, docker)
	}
	if err := os.Remove(filepath.Join(host, "fw.iptables.jumps")); err != nil {
		t.Fatal(err)
	}
	if out, _ := ready(); out != "devopsy: warning: W0001: the server's firewall is not loaded as devopsy loads it\ndevopsy: | to fix it:\ndevopsy: | run the server's setup, which loads it:\ndevopsy: | $ devopsy @one: --server-setup\n" {
		t.Errorf("wiped:\n%s", out)
	}
	if out, docker := ready("FAKE_UTIL_MISSING=1"); strings.Contains(docker, "chroot /host") || strings.Contains(docker, "build ") || out != "" {
		t.Errorf("no util image: a root run, a build, or words:\n%s\n%s", out, docker)
	}
	if out, _ := ready("FAKE_ROOT_RUN_FAILS=1"); out != "" {
		t.Errorf("the read failing:\n%s", out)
	}
	if out, _ := ready("FAKE_ROOT_RUN_FAILS=1", "DEVOPSY_VERBOSE=1"); !strings.Contains(out, "debug: the firewall not checked") {
		t.Errorf("the read failing, at -v:\n%s", out)
	}
}

// A project user's release asks the door whether the firewall is right and, told it is not,
// says W0001 for the server's admin, with no fix it could take; any other answer, a refusal or
// a door past its wait, says nothing but a debug line.
func TestDoorFirewallWarnsForTheAdmin(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		answer string
		err    error
		want   string
	}{
		"right":   {firewallRight, nil, ""},
		"wrong":   {firewallWrong, nil, "devopsy: warning: W0001: the server's firewall is not loaded as devopsy loads it\ndevopsy: | report W0001 to the server's admin\n"},
		"unknown": {firewallUnknown, nil, "devopsy: debug: the firewall not told: unknown\n"},
		// No load of the door's went in: the door refuses every other request, so the release
		// stops before its upload.
		"unloaded": {firewallUnloaded, nil, "devopsy: error: W0001: the server's firewall is not loaded as devopsy loads it\ndevopsy: | report W0001 to the server's admin\n"},
		"refused":  {"", errors.New("exit status 2"), "devopsy: debug: the firewall not asked: exit status 2\n"},
	} {
		var b strings.Builder
		l := report.New(&b, false, 1)
		goesOn := warnDoorFirewallTo(l, func() (string, error) { return c.answer, c.err })
		if b.String() != c.want || goesOn != (name != "unloaded") {
			t.Errorf("%s (goes on %v): %q, want %q", name, goesOn, b.String(), c.want)
		}
		// --server-ready's refuse word (a first release's write of what it inherits) refuses
		// the same and says no warning, the upload's word.
		b.Reset()
		want := ""
		if name == "unloaded" {
			want = c.want
		}
		if goesOn := refuseDoorFirewall(l, c.answer, c.err); b.String() != want || goesOn != (name != "unloaded") {
			t.Errorf("%s, refusals alone (goes on %v): %q, want %q", name, goesOn, b.String(), want)
		}
	}
}

// A release's upload says W0001 of a firewall marked loaded whose chains, read through this
// host's Docker, are not as devopsy loads it (none here: the fake server has no iptables), and
// releases all the same.
func TestReleaseWarnsOfAWipedFirewall(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	host := t.TempDir()
	write(t, filepath.Join(host, remote.FirewallMark), remote.FirewallContainers+"\n", 0o644)
	name, _ := os.Hostname()
	write(t, filepath.Join(host, "docker-info.json"), `{"Name":"`+name+`"}`, 0o644)
	out, code := s.run([]string{remote.HostRootEnv + "=" + host}, "@prod", "--release")
	if code != 0 || !strings.Contains(out, "devopsy: warning: W0001: the server's firewall is not loaded as devopsy loads it\ndevopsy: | to fix it:\ndevopsy: | run the server's setup, which loads it:\ndevopsy: | $ devopsy @") {
		t.Errorf("(%d):\n%s", code, out)
	}
}

// A release's read of the chains runs the util image only as it is there, never pulled: the
// read checks the image with an inspect and then runs it, and an image gone in between (a
// prune, a rebuild) would be the daemon's to pull by its name, a root container with the
// host's network on whatever answers it. Every root run holds --pull never (hostRun's
// dockerArgs), as every util container the door runs does (internals/door.md).
func TestReleaseFirewallReadNeverPulls(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	firewallLoaded(t, host, false)
	s.logs()
	if out, code := s.run(nil, remote.ServerReadyFlag, "one:"); code != 0 {
		t.Fatalf("--server-ready (%d):\n%s", code, out)
	}
	docker, _ := s.logs()
	ran := false
	for line := range strings.SplitSeq(docker, "\n") {
		if !strings.Contains(line, "chroot /host") {
			continue
		}
		ran = true
		if !strings.Contains(line, "--pull never") {
			t.Errorf("the read's run may pull its image: %s", line)
		}
	}
	if !ran {
		t.Fatalf("no root read:\n%s", docker)
	}
}

// A release's read of the chains asks whether Docker is this host's before its root run: a
// root container through another host's Docker (DOCKER_HOST, a context) would read that
// machine's chains and judge this one's firewall by them. It reads none, and says nothing.
func TestServerReadyReadsNoChainsThroughAnotherHostsDocker(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	firewallLoaded(t, host, false)
	if err := os.Remove(filepath.Join(host, "fw.iptables.jumps")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(host, "docker-info.json"), `{"Name":"elsewhere","LoggingDriver":"json-file","LiveRestoreEnabled":false,"DockerRootDir":"/var/lib/docker"}`, 0o644)
	s.logs()
	out, code := s.run(nil, remote.ServerReadyFlag, "one:")
	if docker, _ := s.logs(); code != 0 || strings.Contains(docker, "chroot /host") || strings.Contains(out, "W0001") {
		t.Errorf("a release's root read through another host's Docker (%d):\n%s\n%s", code, out, docker)
	}
}

// A release's read of the chains ends within its bound when Docker's client hangs (a daemon
// restarting, a socket that takes the connection and answers nothing), with an error and no
// answer: a release is never held up for it.
func TestReleaseFirewallReadIsBounded(t *testing.T) {
	t.Parallel()
	host := t.TempDir()
	write(t, filepath.Join(host, remote.FirewallMark), remote.FirewallContainers+"\n", 0o644)
	docker := filepath.Join(t.TempDir(), "docker")
	// The image is there, and its run never answers.
	write(t, docker, "#!/bin/sh\ncase $1 in image) echo sha256:1; exit 0 ;; esac\nexec sleep 60\n", 0o755)
	start := time.Now()
	right, err := releaseFirewall(setupHost{root: host}, docker, false, false, time.Second)
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("the read held a release for %s, its bound a second", took.Round(time.Second))
	}
	if err == nil || right {
		t.Errorf("a read that never answered: right %v, %v", right, err)
	}
}

// --server-info, on a server whose config gained door: while the containers' chain alone is
// loaded, before any project user was added (no group of the door's yet), says the door's
// chains are to load, and judges what is loaded by the kind loaded: the containers' chain
// read and right, nothing of a read that failed.
func TestServerInfoJudgesTheKindLoaded(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	firewallLoaded(t, host, false)
	setupConfig(t, s, "door:\n  space: $HOME/space\n")
	out, _ := s.run(nil, "@devopsy@one:", "--server-info")
	if !saysWords(out, "door: is in this server's config, and devopsy's firewall loads the containers' chain alone") {
		t.Fatalf("not the state this test is for:\n%s", out)
	}
	if strings.Contains(out, "could not be read as root") {
		t.Errorf("a read that answered, said unread:\n%s", out)
	}
}

// --server-setup's facts session and --server-info are read-only and build no util image
// (internals/server-setup.md, Sessions), on a server whose firewall is loaded too: their read
// of the chains as root runs only with the image there, as a release's does, and with none
// the chains are said unread, the item judged by its files and mark alone. Each case has a
// server of its own: a build in one would leave the image the next reads.
func TestServerSetupFactsBuildNoUtilImage(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, env string }{{"missing", "FAKE_UTIL_MISSING=1"}, {"over a week old", "FAKE_UTIL_CREATED=2020-01-01T00:00:00Z"}} {
		name, env := c.name, c.env
		s, host := setupServer(t)
		firewallLoaded(t, host, false)
		s.logs()
		if out, code := s.run([]string{env}, remote.ServerSetupFlag, "facts"); code != 0 {
			t.Fatalf("%s: facts (%d):\n%s", name, code, out)
		}
		if docker, _ := s.logs(); strings.Contains(docker, "build ") {
			t.Errorf("the util image %s: the facts session built it", name)
		}
		out, _ := s.run([]string{env}, "@devopsy@one:", "--server-info")
		if docker, _ := s.logs(); strings.Contains(docker, "build ") || name == "missing" && !saysWords(out, "its chains could not be read as root: "+remote.UtilImage+" is not here") {
			t.Errorf("the util image %s, --server-info:\n%s", name, out)
		}
	}
}

// A release says W0001 when devopsy's firewall is installed and its last load failed (a boot
// whose loader failed once, a start of Docker whose drop-in's load failed), with no Docker
// call: a failed load leaves no mark, and nothing loads it again. --server-info says W0001
// there (the control), naming the failed load.
func TestServerReadyWarnsAfterAFailedLoad(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	firewallLoaded(t, host, false)
	// The load that failed: no mark, the jump not in.
	for _, p := range []string{remote.FirewallMark, "fw.iptables.jumps"} {
		if err := os.Remove(filepath.Join(host, p)); err != nil {
			t.Fatal(err)
		}
	}
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); !strings.Contains(out, "W0001") || !strings.Contains(out, "no load went in since the last that failed") {
		t.Fatalf("the control: --server-info says no W0001 of a failed load:\n%s", out)
	}
	s.logs()
	out, code := s.run(nil, remote.ServerReadyFlag, "one:")
	if docker, _ := s.logs(); code != 0 || !strings.Contains(out, "devopsy: warning: W0001: the server's firewall is not loaded as devopsy loads it") || strings.Contains(docker, "chroot /host") {
		t.Errorf("a release beside a firewall whose load failed (%d):\n%q\n%s", code, out, docker)
	}
}

// The door's answer to "firewall" is one of three words, whatever fails inside it: right for a
// firewall read as devopsy loads it, wrong for one installed whose last load failed (no Docker
// call) or whose chains are out, unknown for nothing installed, a removal waiting (allow), no
// util image, a read that fails, or a door's judgment its groups cannot make yet. docker is a
// fake whose read prints canned chains.
func TestDoorFirewallAnswers(t *testing.T) {
	t.Parallel()
	right := "# groups  \n# dockerd \n# iptables filter\n# iptables raw\n-A PREROUTING -j " + remote.FirewallContainerChain + "\n" + containersChain() + "# ip6tables off\n"
	for name, c := range map[string]struct {
		mark, read string
		allow      bool
		image, run bool // the util image there; its run succeeding
		elsewhere  bool // Docker another host's
		want       string
	}{
		"right":                 {remote.FirewallContainers, right, false, true, true, false, firewallRight},
		"chains out":            {remote.FirewallContainers, strings.Replace(right, "-A PREROUTING -j "+remote.FirewallContainerChain+"\n", "", 1), false, true, true, false, firewallWrong},
		"a failed load":         {"", right, false, true, true, false, firewallWrong},
		"nothing installed":     {"-", right, false, true, true, false, firewallUnknown},
		"allowed":               {remote.FirewallContainers, right, true, true, true, false, firewallUnknown},
		"no util image":         {remote.FirewallContainers, right, false, false, true, false, firewallUnknown},
		"the read fails":        {remote.FirewallContainers, right, false, true, false, false, firewallUnknown},
		"the door's, no groups": {remote.FirewallDoor, right, false, true, true, false, firewallUnknown},
		"another host's Docker": {remote.FirewallContainers, right, false, true, true, true, firewallUnknown},
	} {
		hostname, _ := os.Hostname()
		if c.elsewhere {
			hostname = "elsewhere"
		}
		host, dir := t.TempDir(), t.TempDir()
		if c.mark != "-" {
			write(t, filepath.Join(host, remote.FirewallScript), remote.FirewallLoader(false), 0o755)
			if c.mark != "" {
				write(t, filepath.Join(host, remote.FirewallMark), c.mark+"\n", 0o644)
			}
		}
		write(t, filepath.Join(dir, "read"), c.read, 0o644)
		docker := filepath.Join(dir, "docker")
		write(t, docker, `#!/bin/sh
echo "$*" >>`+dir+`/log
case $1 in
  image) `+map[bool]string{true: "echo sha256:1", false: "exit 1"}[c.image]+` ;;
  run) `+map[bool]string{true: "cat " + dir + "/read", false: "exit 1"}[c.run]+` ;;
  info) echo '{"Name":"`+hostname+`"}' ;;
esac
`, 0o755)
		got := firewallAnswer(setupHost{root: host}, docker, c.allow, false)
		if got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
		if name == "a failed load" && fileExists(filepath.Join(dir, "log")) {
			t.Errorf("%s: a docker call:\n%s", name, readString(filepath.Join(dir, "log")))
		}
		if c.elsewhere && strings.Contains(readString(filepath.Join(dir, "log")), "run ") {
			t.Errorf("%s: a root run through another host's Docker:\n%s", name, readString(filepath.Join(dir, "log")))
		}
	}
}

// containersChain is the containers' chain as iptables -S prints it, IPv4's, as the loader
// restores it (its first *raw block, which is IPv4's).
func containersChain() string {
	l := remote.FirewallLoader(false)
	block := l[strings.Index(l, "*raw\n"):]
	block = block[:strings.Index(block, "COMMIT")]
	var b strings.Builder
	for line := range strings.SplitSeq(block, "\n") {
		if strings.HasPrefix(line, "-A ") {
			b.WriteString(line + "\n")
		}
	}
	return b.String()
}

// The door refuses "firewall" and "uid-claims" with any argument: the requests have none. An
// ask's refusal exits 2, which the devopsy asking tells from sudo's 1 (doorRefusedIt); a request
// handed over (compose, down, a docker command) exits 1, a failure as any command's, since its
// exit is the project user's command's.
func TestDoorRefusesArgumentsToRequestsWithNone(t *testing.T) {
	t.Parallel()
	for _, request := range []string{"firewall", "uid-claims"} {
		if code := (&doorSide{}).answer([]string{request, "x"}, nil, nil); code != doorAskRefused {
			t.Errorf("%s x: %d", request, code)
		}
	}
	for _, request := range []string{"compose", "down", "request"} {
		if code := (&doorSide{}).answer([]string{request}, nil, nil); code != 1 {
			t.Errorf("%s: %d", request, code)
		}
	}
}

// A project user's ask of the door, where sudo has no rule for it (an older server's), says
// nothing but a debug line.
//
// Not parallel: it sets PATH, for a sudo with no rule.
func TestDoorFirewallWithNoRuleIsSilent(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\necho 'sudo: a password is required' >&2\nexit 1\n", 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	var b strings.Builder
	warnDoorFirewallTo(report.New(&b, false, 1), askDoorFirewall)
	if !strings.HasPrefix(b.String(), "devopsy: debug: the firewall not asked: ") || strings.Contains(b.String(), "warning") {
		t.Errorf("%q", b.String())
	}
}

// The chains are read as root only where devopsy's firewall is installed and the Docker devopsy
// reaches is this host's: through another host's, the root container would read another
// machine.
func TestReadsChains(t *testing.T) {
	t.Parallel()
	fw := &setup.FirewallFact{Loaded: setup.ContainersFirewall}
	if !readsChains(fw, true) || readsChains(fw, false) || readsChains(&setup.FirewallFact{}, true) || readsChains(nil, true) {
		t.Error("the decision")
	}
}

// A project user's --server-info, which gathers none of the server's setup, asks the door
// whether the firewall is right, and on wrong passes W0001 on to the admin, nothing on right,
// unknown or a refusal.
func TestProjectUserFacts(t *testing.T) {
	t.Parallel()
	for answer, want := range map[string][]string{firewallWrong: {report.FirewallNotLoaded.ID}, firewallRight: nil, firewallUnknown: nil, "": nil} {
		var info remote.ServerInfo
		projectUserFacts(&info, func() (string, error) {
			if answer == "" {
				return "", errors.New("refused")
			}
			return answer, nil
		})
		if !slices.Equal(info.ForAdmin, want) {
			t.Errorf("%q: for the admin %q", answer, info.ForAdmin)
		}
	}
}

// With firewall: metadata: allow waiting for its removal, a release says nothing of the
// firewall: its fix would remove it.
func TestServerReadyIsSilentUnderAllow(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	firewallLoaded(t, host, false)
	if err := os.Remove(filepath.Join(host, "fw.iptables.jumps")); err != nil {
		t.Fatal(err)
	}
	setupConfig(t, s, "firewall:\n  metadata: allow\n")
	s.logs()
	out, code := s.run(nil, remote.ServerReadyFlag, "one:")
	if docker, _ := s.logs(); code != 0 || out != "" || strings.Contains(docker, "chroot /host") {
		t.Errorf("(%d):\n%s\n%s", code, out, docker)
	}
}

// W0001 names what differs, each on a line of its own, for every state it is said for: the
// chains' findings, and of the files a mode, a file not devopsy's, the boot link, an older
// install's timer.
func TestFirewallSaysWhatDiffers(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	firewallLoaded(t, host, false)
	if err := os.Chmod(filepath.Join(host, remote.FirewallScript), 0o644); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(host, remote.FirewallUnit), "# Written by devopsy: an older unit\n", 0o644)
	if err := os.Remove(filepath.Join(host, remote.FirewallUnitLink)); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(host, "/etc/systemd/system/devopsy-firewall.timer"), "# Written by devopsy (devopsy @<server> --project-users add).\n", 0o644)
	out, _ := s.run(nil, "@devopsy@one:", "--server-info")
	for _, want := range []string{"metadata firewall: W0001: the server's firewall is not loaded as devopsy loads it",
		remote.FirewallScript + " is mode 644, devopsy's 755", remote.FirewallUnit + " differs from what devopsy writes",
		remote.FirewallUnitLink + " does not enable " + remote.FirewallUnit, "/etc/systemd/system/devopsy-firewall.timer, an older install's, is still there"} {
		if !saysWords(out, want) {
			t.Errorf("no %q:\n%s", want, out)
		}
	}
}

// A refusal of one item stops only what needs it: a daemon.json devopsy cannot judge (an
// admin's array) stops its parts and a restart, and --server-setup still loads the door's
// firewall, W0001's one fix, says both, and fails. The first session's differences show the
// firewall's W0001 line beside the refusal.
func TestServerSetupLoadsTheFirewallBesideARefusal(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	firewallLoaded(t, host, true)
	jumps := filepath.Join(host, "fw.iptables.jumps")
	if err := os.Remove(jumps); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(host, setup.DaemonFile), "[]\n", 0o644)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if data, err := os.ReadFile(jumps); code != 1 || err != nil || !strings.Contains(string(data), remote.DoorChain) || !regexp.MustCompile(`metadata firewall +warning: W0001: the server's firewall is not loaded as devopsy loads it`).MatchString(out) ||
		!strings.Contains(out, "devopsy leaves the file as it is") || !strings.Contains(out, "loaded devopsy's firewall") || readString(filepath.Join(host, setup.DaemonFile)) != "[]\n" {
		t.Errorf("(%d):\n%s", code, out)
	}
}

// A release root refused (a file there) stops its making and the mounts drop-in that names
// it, never the kernel settings or the firewall, which go, the run failing with what it did not apply,
// both named.
func TestServerSetupAppliesBesideARefusedRoot(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	write(t, s.root, "a file\n", 0o644)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || readString(filepath.Join(host, setup.SysctlFile)) != setup.SysctlText() || !fileExists(filepath.Join(host, remote.FirewallScript)) ||
		fileExists(filepath.Join(host, setup.MountsDropIn)) || !strings.Contains(out, "devopsy left the release root and the mounts drop-in as they are\n") {
		t.Errorf("(%d):\n%s", code, out)
	}
}

// Docker not answering stops every step, each a root run: nothing is applied, and the run
// fails.
func TestServerSetupAppliesNothingWithDockerDown(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	write(t, filepath.Join(host, "docker-down"), "", 0o644)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || fileExists(filepath.Join(host, setup.SysctlFile)) || fileExists(filepath.Join(host, remote.FirewallScript)) || fileExists(s.root) || !strings.Contains(out, "Docker's daemon does not answer") {
		t.Errorf("(%d):\n%s", code, out)
	}
}

// A put that fails (dockerd refusing daemon.json, the root run's last put, or its move failing)
// leaves the puts before it applied and said, the firewall after it applied, the record
// keeping none of the parts that did not go in, and the run failing.
func TestServerSetupGoesOnPastAFailedPut(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	write(t, filepath.Join(filepath.Dir(host), "bin", "dockerd"), "#!/bin/sh\necho 'invalid' >&2\nexit 1\n", 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || readString(filepath.Join(host, setup.SysctlFile)) != setup.SysctlText() || !fileExists(filepath.Join(host, setup.MountsDropIn)) || fileExists(filepath.Join(host, setup.DaemonFile)) ||
		!strings.Contains(out, "loaded devopsy's firewall") || !strings.Contains(out, "did not pass its check") {
		t.Errorf("(%d):\n%s", code, out)
	}
	for name, e := range readRecordOf(t, s) {
		if e.Applied != "" {
			t.Errorf("%s recorded applied, its put failed", name)
		}
	}
	// A move that fails (a full disk) is the run's failure the same way, never the same text.
	s2, host2 := setupServer(t)
	bin := filepath.Join(filepath.Dir(host2), "bin")
	replaceFake(t, filepath.Join(bin, "mv"), "#!/bin/sh\nfor a; do case $a in *daemon.json) exit 1 ;; esac; done\nexec /bin/mv \"$@\"\n")
	out, code = s2.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || fileExists(filepath.Join(host2, setup.DaemonFile)) || !strings.Contains(out, setup.DaemonFile+" could not be written") || readString(filepath.Join(host2, setup.SysctlFile)) != setup.SysctlText() {
		t.Errorf("a move that fails (%d):\n%s", code, out)
	}
	for name, e := range readRecordOf(t, s2) {
		if e.Applied != "" {
			t.Errorf("%s recorded applied, its move failed", name)
		}
	}
}

// A missing flock stops the firewall's load alone, the rest applied, the run failing; a
// missing tar stops nothing of the setup, said all the same.
func TestServerSetupToolsStopOnlyTheFirewall(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"flock", "tar"} {
		s, host := setupServer(t)
		bin := filepath.Join(filepath.Dir(host), "bin")
		path := pathWithout(t, bin, tool)
		out, code := s.run([]string{"PATH=" + path}, remote.ServerSetupFlag, "apply")
		loaded := fileExists(filepath.Join(host, remote.FirewallScript))
		if code != 1 || !strings.Contains(out, "no "+tool+" in PATH") || readString(filepath.Join(host, setup.SysctlFile)) != setup.SysctlText() || loaded != (tool == "tar") {
			t.Errorf("no %s (%d), the firewall loaded %v:\n%s", tool, code, loaded, out)
		}
	}
}

// A record devopsy cannot read stops daemon.json's parts and a restart, never rewritten; the
// rest is applied, and the run fails.
func TestServerSetupAppliesBesideABrokenRecord(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	record := filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile)
	write(t, record, "daemon.json: [not, a, map\n", 0o600)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || readString(record) != "daemon.json: [not, a, map\n" || fileExists(filepath.Join(host, setup.DaemonFile)) ||
		readString(filepath.Join(host, setup.SysctlFile)) != setup.SysctlText() || !fileExists(filepath.Join(host, remote.FirewallScript)) {
		t.Errorf("(%d):\n%s", code, out)
	}
}

// A second run after a partial one applies what the refusal stopped once its cause is gone,
// and the run after that changes nothing.
func TestServerSetupSecondRunAfterAPartialOne(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	daemon := filepath.Join(host, setup.DaemonFile)
	write(t, daemon, "[]\n", 0o644)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 1 || !fileExists(filepath.Join(host, remote.FirewallScript)) {
		t.Fatalf("the partial run (%d):\n%s", code, out)
	}
	if err := os.Remove(daemon); err != nil {
		t.Fatal(err)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || !strings.Contains(out, "wrote "+setup.DaemonFile) {
		t.Errorf("the second run (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || !strings.Contains(out, "nothing to change") {
		t.Errorf("the third run (%d):\n%s", code, out)
	}
}

// A restart not confirmed in time with Docker still answering leaves the firewall's step to
// go: the run that raised the reboot flag went, and the firewall is loaded after it.
// TestServerSetupFirewallNotAppliedWithDockerDown is the other side.
func TestServerSetupFirewallAfterARestartNotConfirmed(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	out, code := s.run([]string{"FAKE_RESTART_STUCK=1", remote.RestartWaitEnv + "=1"}, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || !strings.Contains(out, "Docker's restart did not end in a second") || !fileExists(filepath.Join(host, remote.RebootRequired)) {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if !fileExists(filepath.Join(host, remote.FirewallScript)) || !strings.Contains(out, "loaded devopsy's firewall") || strings.Contains(out, "not applied") {
		t.Errorf("the firewall not loaded beside a Docker that answers:\n%s", out)
	}
}

// A restart that leaves Docker down names what its root runs would have done among what was
// not applied, the firewall and each step of the activity log's run (the rotation too, as
// activityPlan decides), and runs none of them.
func TestServerSetupNotAppliedWithDockerDown(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	out, code := s.run([]string{"FAKE_RESTART_DOWN=1", remote.RestartWaitEnv + "=1"}, "@devopsy@one:", "--server-setup", "--yes")
	for _, item := range []string{setup.FirewallItemName, "the " + setup.ItemActivity, "the " + setup.ItemRotation} {
		if !strings.Contains(out, "error: not applied: "+item+", Docker not answering since its restart") {
			t.Errorf("%s not named not applied", item)
		}
	}
	if code != 1 || fileExists(filepath.Join(host, remote.FirewallScript)) || fileExists(filepath.Join(host, activity.Path)) || fileExists(filepath.Join(host, setup.LogrotateFile)) {
		t.Errorf("(%d):\n%s", code, out)
	}
}

// A refusal of Docker's that says nothing of root runs (its unit reading another config file,
// no compose plugin) stops only what needs it (daemon.json's parts, none), the firewall and the
// buffers applied, the run failing.
func TestServerSetupDockerRefusalsStopOnlyTheirSteps(t *testing.T) {
	t.Parallel()
	for name, env := range map[string][]string{"another config file": nil, "no compose plugin": {"FAKE_NO_COMPOSE=1"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, host := setupServer(t)
			if err := os.MkdirAll(s.root, 0o755); err != nil {
				t.Fatal(err)
			}
			if env == nil {
				write(t, filepath.Join(host, "execstart"), "{ path=/usr/bin/dockerd ; argv[]=/usr/bin/dockerd --config-file /srv/docker.json ; ignore_errors=no }\n", 0o644)
			}
			out, code := s.run(env, "@devopsy@one:", "--server-setup", "--yes")
			if code != 1 {
				t.Fatalf("(%d):\n%s", code, out)
			}
			if !fileExists(filepath.Join(host, remote.FirewallScript)) || readString(filepath.Join(host, setup.SysctlFile)) != setup.SysctlText() {
				t.Errorf("the firewall or the kernel settings stopped by a refusal they do not need:\n%s", out)
			}
		})
	}
}

// Pending is gated on what a restart needs, never on a refusal that stops nothing: beside a
// missing compose plugin, a daemon.json Docker has yet to take is pending, and the setup
// restarts Docker for it.
func TestServerSetupPendingBesideARefusalThatStopsNothing(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	// A container running: daemon.json put, Docker not restarted, its change pending.
	if out, code := s.run([]string{"FAKE_RUNNING=c1"}, "@devopsy@one:", "--server-setup", "--yes"); code != 0 {
		t.Fatalf("the first run (%d):\n%s", code, out)
	}
	pending := func(env []string) bool {
		t.Helper()
		out, code := s.run(env, remote.ServerSetupFlag, "facts")
		var f setup.Facts
		if i := strings.Index(out, "{"); code != 0 || i < 0 || json.Unmarshal([]byte(out[i:]), &f) != nil {
			t.Fatalf("the facts (%d):\n%s", code, out)
		}
		return f.Pending
	}
	if !pending(nil) {
		t.Fatal("the control: not pending after a change not restarted")
	}
	if !pending([]string{"FAKE_NO_COMPOSE=1"}) {
		t.Error("no compose plugin, which stops nothing, hides a change Docker has yet to take")
	}
	s.run([]string{"FAKE_NO_COMPOSE=1"}, "@devopsy@one:", "--server-setup", "--yes")
	if !strings.Contains(readString(filepath.Join(host, "systemctl.log")), "restart --no-block docker.service") {
		t.Error("no compose plugin: Docker not restarted for its pending change")
	}
}

// --upgrade where a refusal stops every step (docker.service not active) builds no util image
// and reads no chains as root, and says what it did not apply as the first session would.
func TestUpgradeWithEveryStepStoppedRunsNothing(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile), "daemon.json: {}\n", 0o600)
	firewallLoaded(t, host, false)
	write(t, filepath.Join(host, "active-state"), "inactive\n", 0o644)
	s.logs()
	out, code := s.run([]string{"FAKE_UTIL_MISSING=1"}, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || !strings.Contains(out, "docker.service is not active") || !strings.Contains(out, "warning: nothing was changed\n") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if docker, _ := s.logs(); strings.Contains(docker, remote.UtilImage) {
		t.Errorf("the util image inspected, built or run with every step stopped:\n%s", docker)
	}
}

// The mounts drop-in put is followed by a daemon-reload whatever comes after it: a restart
// asked, which the daemon.json put after it fails, never comes. The firewall is allowed here
// so its own install's daemon-reload does not stand in for the drop-in's.
func TestServerSetupReloadsBehindTheDropIn(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	setupConfig(t, s, "firewall:\n  metadata: allow\n")
	write(t, filepath.Join(filepath.Dir(host), "bin", "dockerd"), "#!/bin/sh\necho 'invalid' >&2\nexit 1\n", 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || !fileExists(filepath.Join(host, setup.MountsDropIn)) || fileExists(filepath.Join(host, setup.DaemonFile)) {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if l := readString(filepath.Join(host, "systemctl.log")); !strings.Contains(l, "daemon-reload") {
		t.Errorf("the drop-in put, no restart and no daemon-reload:\n%s\nsystemctl:\n%s", out, l)
	}
}

// The first session's confirmation names what a refusal stops, from the facts a server gives:
// beside a daemon.json devopsy cannot judge, daemon.json's parts, unknown and so stopped; with
// nothing to name it says nothing more; with nothing going (Docker refused) it asks nothing.
func TestPlanSetupNamesWhatIsRefused(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(host, setup.DaemonFile), "[]\n", 0o644)
	out, code := s.run(nil, remote.ServerSetupFlag, "facts")
	var f setup.Facts
	if err := json.Unmarshal([]byte(out[strings.Index(out, "{"):]), &f); code != 0 || err != nil {
		t.Fatalf("the facts (%d, %v):\n%s", code, err, out)
	}
	if f.DaemonError == "" || !f.Changes() {
		t.Fatalf("the control: a daemon.json not judged beside changes that go: %+v", f)
	}
	ask := &scripted{confirms: []bool{true}}
	if _, _, err := planSetup(f, false, ask); err != nil || len(ask.asked) != 1 {
		t.Fatalf("%v, asked %q", err, ask.asked)
	}
	if ask.asked[0] != "apply these? | devopsy left daemon.json's parts and Docker's restart as they are" {
		t.Errorf("the question: %q", ask.asked[0])
	}
	f.Refusals = append(f.Refusals, setup.Refusal{Item: setup.RefusalDocker})
	ask = &scripted{}
	if _, run, err := planSetup(f, false, ask); err != nil || run || len(ask.asked) != 0 {
		t.Errorf("Docker refused: run %v (%v), asked %q", run, err, ask.asked)
	}
	if refusedLine(setup.Facts{Refusals: []setup.Refusal{{Item: setup.RefusalTools, Stops: setup.RefusalTar}}}) != "" {
		t.Error("a refusal that stops nothing named")
	}
}

// A step a refusal stops whose change devopsy cannot compute counts as a change it stopped:
// a daemon.json devopsy cannot judge stops its parts and the restart, a release root no unit
// file can hold stops the mounts drop-in. --upgrade then notes no devopsy version, so it
// applies again once the cause is gone, and says, as a warning, what it did not apply.
func TestUpgradeNotesNoVersionBesideAStepNotComputed(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		arrange func(t *testing.T, s *syncSetup, host string)
		said    string
		stopped string
	}{
		"daemon.json not judged": {func(t *testing.T, s *syncSetup, host string) {
			write(t, filepath.Join(host, setup.DaemonFile), "[]\n", 0o644)
		}, "devopsy leaves the file as it is", "daemon.json's parts and Docker's restart as they are"},
		"a root no unit holds": {func(t *testing.T, s *syncSetup, host string) {
			root := filepath.Join(filepath.Dir(s.root), "re\tleases")
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(filepath.Dir(s.root), "home", "config.yaml"), "releases:\n  root: \""+strings.ReplaceAll(root, "\t", `\t`)+"\"\n", 0o644)
		}, "a unit file cannot hold", "the mounts drop-in as it is"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, host := setupServer(t)
			if err := os.MkdirAll(s.root, 0o755); err != nil {
				t.Fatal(err)
			}
			c.arrange(t, s, host)
			record := filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile)
			write(t, record, "daemon.json: {}\n", 0o600)
			out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
			if code != 0 || !strings.Contains(out, c.said) || !strings.Contains(out, "devopsy: warning: devopsy left "+c.stopped+"\n") {
				t.Errorf("(%d):\n%s", code, out)
			}
			if r, _, _ := setup.ReadRecord(record); r.Version != "" {
				t.Errorf("a version noted (%q) by an apply whose %s a refusal stopped:\n%s", r.Version, c.stopped, out)
			}
		})
	}
}

// A release warns of a door's firewall wiped whatever firewall: metadata: says: allow where
// the door's firewall is loaded is refused, no removal waiting, so the firewall stays what
// keeps project users' containers off the metadata services, and its wipe is said.
// --server-info says the chains' findings beside the refusal.
func TestServerReadyWarnsOfAWipedDoorFirewallUnderARefusedAllow(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	firewallLoaded(t, host, true)
	setupConfig(t, s, "firewall:\n  metadata: allow\n")
	if out, _ := s.run(nil, remote.ServerSetupFlag, "facts"); !strings.Contains(out, `"state":"refused"`) {
		t.Fatalf("the control: allow beside a door's firewall is not refused:\n%s", out)
	}
	if err := os.Remove(filepath.Join(host, "fw.iptables.jumps")); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, remote.ServerReadyFlag, "one:")
	if code != 0 || !strings.Contains(out, "W0001") {
		t.Errorf("a release beside a door's firewall wiped, allow refused (%d):\n%q", code, out)
	}
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); !strings.Contains(out, "W0001") {
		t.Errorf("--server-info beside a door's firewall wiped, allow refused:\n%s", out)
	}
}

// No root run goes through a Docker the setup refuses as not this host's (another host's by
// DOCKER_HOST, a rootless one): the facts and the apply read no chains through it, nor build
// an image there, the root container's host being another machine.
func TestServerSetupReadsNoChainsThroughARefusedDocker(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	firewallLoaded(t, host, false)
	write(t, filepath.Join(host, "docker-info.json"), `{"Name":"elsewhere","LoggingDriver":"json-file","LiveRestoreEnabled":false,"DockerRootDir":"/var/lib/docker","SecurityOptions":["name=seccomp"]}`, 0o644)
	for _, step := range []string{"facts", "apply"} {
		s.logs()
		out, _ := s.run(nil, remote.ServerSetupFlag, step)
		if !strings.Contains(out, "not this host's docker.service") && step == "apply" {
			t.Fatalf("%s: no refusal:\n%s", step, out)
		}
		if docker, _ := s.logs(); strings.Contains(docker, "chroot /host") {
			t.Errorf("%s: a root run through a Docker refused as not this host's:\n%s", step, docker)
		}
	}
}

// A Docker the setup refuses for its init (no systemd) is still this host's: it stops the
// setup's steps, never --server-info's read of the chains, so a wipe there shows.
func TestServerInfoReadsChainsWithoutSystemd(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	firewallLoaded(t, host, false)
	if err := os.RemoveAll(filepath.Join(host, "run", "systemd")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(host, "fw.iptables.jumps")); err != nil {
		t.Fatal(err)
	}
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); !strings.Contains(out, "systemd is not this host's init") || !strings.Contains(out, "nothing in PREROUTING jumps to "+remote.FirewallContainerChain) {
		t.Errorf("no systemd, the firewall wiped:\n%s", out)
	}
}

// --upgrade notes its version beside a refusal that stops nothing (no tar), and none beside
// one that stops a change it had to make (no flock, the firewall to load again): the version
// says the apply took everything, which only the second leaves undone.
func TestUpgradeNotesItsVersionByWhatARefusalStopped(t *testing.T) {
	t.Parallel()
	for tool, noted := range map[string]bool{"tar": true, "flock": false} {
		t.Run(tool, func(t *testing.T) {
			t.Parallel()
			s, host := setupServer(t)
			if err := os.MkdirAll(s.root, 0o755); err != nil {
				t.Fatal(err)
			}
			record := filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile)
			write(t, record, "daemon.json: {}\n", 0o600)
			firewallLoaded(t, host, false)
			// The loader's mode lost: the firewall to load again, which --upgrade does.
			if err := os.Chmod(filepath.Join(host, remote.FirewallScript), 0o644); err != nil {
				t.Fatal(err)
			}
			out, code := s.run([]string{"PATH=" + pathWithout(t, filepath.Join(filepath.Dir(host), "bin"), tool)}, remote.ServerSetupFlag, "apply", "--upgrade")
			if code != 0 || !strings.Contains(out, "no "+tool+" in PATH") {
				t.Fatalf("the control (%d):\n%s", code, out)
			}
			if r, _, _ := setup.ReadRecord(record); (r.Version == binaryVersion(t)) != noted {
				t.Errorf("no %s: version %q noted, want noted %v:\n%s", tool, r.Version, noted, out)
			}
		})
	}
}

// An apply refused as another deploy user's server changes nothing of the login's, its
// config included: a volume chosen (--root) is never named as its releases: root, as no
// server.yaml of its is written, since a setup as another user would make that user's release
// root and config.

func TestServerSetupRefusedNamesNoRoot(t *testing.T) {
	t.Parallel()
	s, host, vol, config := rootChoice(t)
	me := currentLogin().name
	write(t, filepath.Join(host, "etc", "group"), "docker:x:990:"+me+",ops\n", 0o644)
	write(t, filepath.Join(host, "etc", "passwd"), loginLine(me)+"ops:x:61001:61001::/home/ops:/bin/sh\n", 0o644)
	write(t, filepath.Join(host, "home", "ops", ".config", "devopsy", setup.RecordFile), "{}\n", 0o600)
	before := readString(config)
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--root", vol)
	if code == 0 || !strings.Contains(out, "ops is set up on this server too") {
		t.Fatalf("the apply was not refused as another deploy user's (%d):\n%s", code, out)
	}
	if got := readString(config); got != before {
		t.Errorf("a refused apply named the root in the login's config:\n%s\n%s", got, out)
	}
}

// --upgrade's apply refused as another deploy user's server warns with that refusal's own ways
// out and nothing else: never --server-setup as the login, which refuses the same way, as the
// fix of what it left or as what makes the release root.

func TestUpgradeRefusedAsAnotherDeployUserOffersNoSetup(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	me := currentLogin().name
	write(t, filepath.Join(host, "etc", "group"), "docker:x:990:"+me+",ops\n", 0o644)
	write(t, filepath.Join(host, "etc", "passwd"), loginLine(me)+"ops:x:61001:61001::/home/ops:/bin/sh\n", 0o644)
	write(t, filepath.Join(host, "home", "ops", ".devopsy-uids", "env:shop:prod"), "x\n", 0o644)
	write(t, filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile), "{}\n", 0o600)
	out, code := s.run([]string{remote.HostEnv + "=admin@one"}, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || !strings.Contains(out, "warning: deploy user: ops is set up as this server's deploy user already") {
		t.Fatalf("--upgrade's apply not refused as another deploy user's, as a warning (%d):\n%s", code, out)
	}
	for _, said := range []string{"$ devopsy @{server}: --server-setup\n", "--server-setup makes it the deploy user's"} {
		if strings.Contains(out, said) {
			t.Errorf("a refused --upgrade offers a setup refused the same way, %q:\n%s", said, out)
		}
	}
}

// A first --server-setup that fails (what was applied did not hold, exit 1) never says the
// server is set up: that line is said last, and only when the setup went through.
func TestServerSetupFailedNeverSaysSetUp(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	write(t, filepath.Join(filepath.Dir(s.root), "bin", "sysctl"), "#!/bin/sh\nexit 1\n", 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || !strings.Contains(out, "error: what was applied did not hold") {
		t.Fatalf("the apply did not fail as set up (%d):\n%s", code, out)
	}
	if strings.Contains(out, "this server is set up by devopsy now") {
		t.Errorf("a failed setup (%d) says the server is set up:\n%s", code, out)
	}
}

// A first --server-setup that a refusal fails (a tool every release needs is missing: its
// error, exit 1) never says the server is set up: that line goes only with the apply's exit 0.
func TestServerSetupRefusedNeverSaysSetUp(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	out, code := s.run([]string{"PATH=" + pathWithout(t, bin, "tar")}, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || !strings.Contains(out, "devopsy: error: tools: no tar in PATH, which every release needs\n") {
		t.Fatalf("the setup was not refused as set up here (%d):\n%s", code, out)
	}
	if strings.Contains(out, "this server is set up by devopsy now") {
		t.Errorf("a setup a refusal failed (%d) says the server is set up:\n%s", code, out)
	}
}

// A project user's release asks the door whether the firewall is right, quietly, and a door
// that refuses the ask in its own lines (its settings do not read, the space unguarded, no key
// left: exit 2, report.Said) goes on with a debug line of its own, the door's lines said as
// warnings whatever the verbosity, only their level's tag changed: the release goes on, and no
// error or warning of the door's is hidden.
//
// Not parallel: it sets PATH, for a sudo that is a door refusing in devopsy's own lines.
func TestDoorFirewallRefusedInTheDoorsLinesSaysThemAsWarnings(t *testing.T) {
	bin := t.TempDir()
	lines := "devopsy: error: W0014: the server's settings for project users cannot be read, so every project user is refused\ndevopsy: | report W0014 to the server's admin\n"
	write(t, filepath.Join(bin, "said"), lines, 0o644)
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\n"+doorSays(filepath.Join(bin, "said"))+"exit 2\n", 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	var b strings.Builder
	if goesOn := warnDoorFirewallTo(report.New(&b, false, 0), askDoorFirewall); !goesOn {
		t.Error("the release stops on a door that refused the ask")
	}
	if want := strings.Replace(lines, "devopsy: error: ", "devopsy: warning: ", 1); b.String() != want {
		t.Errorf("with no -v, a refused ask says:\n%s\nwant:\n%s", b.String(), want)
	}
}

// A child's first release that syncs says the firewall's W0001 once, the upload's word
// (warnReleaseFirewall): its write of what it inherits, which runs before the upload, runs
// --server-ready's refusals alone (remote.ServerReadyRefuseWord).
func TestFirstReleaseThatSyncsSaysTheFirewallOnce(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	firewallLoaded(t, host, false)
	// Loaded, then wiped (TestServerReadyWarnsOfAWipedFirewall): every release says W0001.
	if err := os.Remove(filepath.Join(host, "fw.iptables.jumps")); err != nil {
		t.Fatal(err)
	}
	s.releaseProd(nil)
	out, code := s.run(nil, "@dev", "--release")
	if n := strings.Count(out, "W0001"); code != 0 || n != 1 {
		t.Errorf("a child's first release that syncs (%d) said W0001 %d times, want once:\n%s", code, n, out)
	}
}

// The ordered shutdown's units: --upgrade never makes their first install, which changes how the
// server's apps stop, and says --server-setup does; --server-setup puts both, links them, starts
// the stop's (no shutdown runs a stop's unit not active), and is then in sync; once there,
// --upgrade puts a unit back and starts the stop's again; a record no start took, with none
// under way, is W0017 in --server-info, and the setup starts the boot's unit to take it.
func TestServerSetupShutdownUnits(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || !strings.Contains(out, "warning: the "+setup.ItemShutdown+"'s units are not installed yet") || fileExists(filepath.Join(host, setup.ShutdownUnitPath)) {
		t.Errorf("--upgrade installed it (%d):\n%s", code, out)
	}
	out, code = s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	stop := readString(filepath.Join(host, setup.ShutdownUnitPath))
	if code != 0 || !strings.Contains(stop, "ExecStop=") || !strings.Contains(stop, " "+remote.ShutdownStepFlag+" stop\n") ||
		!strings.Contains(readString(filepath.Join(host, setup.BootUnitPath)), " "+remote.ShutdownStepFlag+" start\n") || readString(filepath.Join(host, "shutdown-state")) != "active\n" {
		t.Errorf("not installed (%d):\n%s", code, out)
	}
	for _, l := range setup.ShutdownLinks {
		if to, err := os.Readlink(filepath.Join(host, l[0])); err != nil || to != l[1] {
			t.Errorf("%s: %q, %v", l[0], to, err)
		}
	}
	if fi, err := os.Stat(filepath.Join(host, setup.ShutdownGateDir)); err != nil || fi.Mode().Perm() != setup.ShutdownGateDirMode || !ownedByMe(filepath.Join(host, setup.ShutdownGateDir)) {
		t.Errorf("the gate's directory not the deploy user's with its mode: %v", err)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || !strings.Contains(out, "nothing to change") {
		t.Errorf("not in sync once installed (%d):\n%s", code, out)
	}
	write(t, filepath.Join(host, setup.BootUnitPath), "[Unit]\n", 0o644)
	if err := os.Remove(filepath.Join(host, "shutdown-state")); err != nil {
		t.Fatal(err)
	}
	out, code = s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || !strings.Contains(readString(filepath.Join(host, setup.BootUnitPath)), "ExecStart=") || readString(filepath.Join(host, "shutdown-state")) != "active\n" {
		t.Errorf("--upgrade did not keep it in step (%d):\n%s", code, out)
	}
	record := setup.ShutdownRecordPath(filepath.Join(filepath.Dir(s.root), "home", remote.ConfigFile))
	write(t, record, "0123abcd\n", 0o644)
	// A start under way takes it: nothing to say, nothing to start.
	write(t, filepath.Join(host, "boot-state"), "activating\n", 0o644)
	// --server-info's exit is the server's other warnings' (the tools this machine lacks).
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); strings.Contains(out, report.ShutdownLeft.ID) {
		t.Errorf("a start under way said as none:\n%s", out)
	}
	write(t, filepath.Join(host, "boot-state"), "inactive\n", 0o644)
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); !strings.Contains(out, report.ShutdownLeft.Msg()) {
		t.Errorf("a record left not said:\n%s", out)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || readString(filepath.Join(host, "boot-started")) != "start\n" {
		t.Errorf("the boot's unit not started for the record (%d):\n%s", code, out)
	}
	// A gate a stop closed with no start under way, no record left: said, and the boot's unit
	// started to open it.
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(host, "boot-started")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(host, setup.ShutdownGate), "", 0o644)
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); !strings.Contains(out, report.ShutdownLeft.Msg()) || !strings.Contains(out, "hold on new changes is still on") {
		t.Errorf("a gate left closed not said:\n%s", out)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || readString(filepath.Join(host, "boot-started")) != "start\n" {
		t.Errorf("the boot's unit not started for the gate (%d):\n%s", code, out)
	}
	// A project user's own hold left, the gate open: said, and the boot's unit started to open it.
	for _, f := range []string{setup.ShutdownGate, "boot-started"} {
		if err := os.Remove(filepath.Join(host, f)); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(host, setup.ShutdownGate+".devopsy-blog"), "", 0o644)
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); !strings.Contains(out, report.ShutdownLeft.Msg()) || !strings.Contains(out, "devopsy-blog") {
		t.Errorf("a project user's hold left not said:\n%s", out)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || readString(filepath.Join(host, "boot-started")) != "start\n" {
		t.Errorf("the boot's unit not started for a project user's hold (%d):\n%s", code, out)
	}
}

// --server-info names the gate's directory where it is gone, a state of the ordered shutdown's item
// the apply puts right (setup.ShutdownFact's GateDir), and not where it is there; the setup then
// makes it again. Its line is one run with its units', under the item's one key.
func TestServerInfoSaysTheShutdownGatesDirectoryGone(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 {
		t.Fatalf("the setup (%d):\n%s", code, out)
	}
	if n := strings.Count(out, "\n"+setup.ItemShutdown+" "); n != 1 || !strings.Contains(out, setup.ShutdownGateDir+" is missing") {
		t.Errorf("the ordered shutdown's item keyed %d times, its directory's line among them: want once\n%s", n, out)
	}
	dir := filepath.Join(host, setup.ShutdownGateDir)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the setup made no gate's directory: %v", err)
	}
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); strings.Contains(out, setup.ShutdownGateDir) {
		t.Fatalf("the gate's directory named with nothing wrong:\n%s", out)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); !strings.Contains(out, setup.ShutdownGateDir) {
		t.Errorf("the gate's directory gone, and --server-info names it nowhere:\n%s", out)
	}
	// The apply makes it again.
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 {
		t.Fatalf("the setup again (%d):\n%s", code, out)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("the setup did not make the gate's directory again: %v", err)
	}
}
