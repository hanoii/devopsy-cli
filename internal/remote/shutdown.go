package remote

import (
	"fmt"
	"path"
	"strconv"

	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// ShutdownStepFlag is the hidden flag the server's shutdown units run as the deploy user: stop
// at the system's shutdown, before Docker stops; start after each start of Docker.
const ShutdownStepFlag = "--shutdown-step"

// ShutdownGateFlag <user> is the hidden flag a script runs, as the deploy user or a project user, to
// wait while the shutdown's gate, or its user's own hold beside it, is closed (setup.ShutdownGate) before it takes an environment's
// release lock again (releaseLock).
const ShutdownGateFlag = "--shutdown-gate"

// gateClosed is the shell's test of the shutdown's gate closed, or of the hold beside it of the
// user the script runs as (setup.ShutdownGate.<user>), on the host, or a test's.
var gateClosed = `{ [ -e "${` + HostRootEnv + `:-}` + setup.ShutdownGate + `" ] || [ -e "${` + HostRootEnv + `:-}` + setup.ShutdownGate + `.$(id -un)" ]; }`

// The lines ShutdownInstall prints on stdout, one per change, besides SetupPut's.
const (
	ShutdownLinked  = "linked"  // linked <link>
	ShutdownStarted = "started" // the stop's unit started, active until the next shutdown
	ShutdownQueued  = "queued"  // the start's unit queued, for a record no start took
)

// ShutdownInstall is what --server-setup does for the ordered shutdown as root, chrooted into
// the host with its pids, the host's files under its first argument ("" on the host itself, a
// test's directory): each unit's file put when it differs (its text the second and third
// arguments, "" to leave it), each link made when it names no unit or another, systemd's units
// reloaded on any change, the stop's unit started unless active, and, with the fourth argument
// 1, the start's unit queued (--no-block) to take a record or a gate no start took; the gate's
// directory made its sixth argument's, the deploy user's uid, with its mode. Its failures are said
// at the level its fifth argument names (failLine), then it exits RootSaid; a put not written
// exits as hostPut does.
var ShutdownInstall = `set -eu
umask 022
host_root=$1 stop=$2 start=$3 boot=$4 fail_level=${5:-} deploy=${6:-}
` + hostPut + sdFunc + `reload=
mkdir -p "$host_root` + path.Dir(setup.ShutdownUnitPath) + `"
if [ -n "$stop" ] && put "$host_root` + setup.ShutdownUnitPath + `" 644 true "$stop"; then echo "` + SetupPut + ` ` + setup.ShutdownUnitPath + `"; reload=1; fi
if [ -n "$start" ] && put "$host_root` + setup.BootUnitPath + `" 644 true "$start"; then echo "` + SetupPut + ` ` + setup.BootUnitPath + `"; reload=1; fi
` + shutdownLinks() + `gate="$host_root` + setup.ShutdownGateDir + `"
gate_ok=
if [ -d "$gate" ] && [ ! -L "$gate" ]; then
  # ls -n, not GNU stat: the mode as ls writes it (an ACL's or a label's mark after it), the uid.
  set -- $(ls -ldn "$gate")
  case $1 in drwxr-xr-x*) [ "$3" = "$deploy" ] && gate_ok=1 ;; esac
fi
if [ -n "$deploy" ] && [ -z "$gate_ok" ]; then
  rm -f "$gate" 2>/dev/null || :
  install -d -o "$deploy" -m ` + fmt.Sprintf("%o", setup.ShutdownGateDirMode) + ` "$gate"
  chown "$deploy" "$gate" && chmod ` + fmt.Sprintf("%o", setup.ShutdownGateDirMode) + ` "$gate"
  echo "` + SetupPut + ` ` + setup.ShutdownGateDir + `"
fi
if [ -n "$reload" ] && ! sd daemon-reload >&2; then
  ` + failLine("systemd could not reload its units, so the ordered shutdown is not in place until the next boot") + `
  exit ` + strconv.Itoa(RootSaid) + `
fi
if ! sd is-active --quiet ` + setup.ShutdownUnit + `; then
  if sd start ` + setup.ShutdownUnit + ` >&2; then echo ` + ShutdownStarted + `; else
    ` + failLine("systemd did not start "+setup.ShutdownUnit+", so no shutdown stops the projects in order until the next boot", report.Hint("to see what the unit said, as root:", "journalctl -u "+setup.ShutdownUnit)) + `
    exit ` + strconv.Itoa(RootSaid) + `
  fi
fi
if [ "$boot" = 1 ]; then
  if sd start --no-block ` + setup.BootUnit + ` >&2; then echo ` + ShutdownQueued + `; else
    ` + failLine("systemd did not start "+setup.BootUnit+", so what the last shutdown stopped is still down", report.Hint("to see what the unit said, as root:", "journalctl -u "+setup.BootUnit)) + `
    exit ` + strconv.Itoa(RootSaid) + `
  fi
fi
`

// shutdownLinks makes each of setup.ShutdownLinks where it names no unit or another, saying it.
func shutdownLinks() string {
	var s string
	for _, l := range setup.ShutdownLinks {
		s += `mkdir -p "$host_root` + path.Dir(l[0]) + `"
if [ "$(readlink "$host_root` + l[0] + `" 2>/dev/null || :)" != ` + l[1] + ` ]; then
  ln -sfn ` + l[1] + ` "$host_root` + l[0] + `"
  echo "` + ShutdownLinked + ` ` + l[0] + `"
  reload=1
fi
`
	}
	return s
}
