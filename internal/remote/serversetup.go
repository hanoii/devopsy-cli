package remote

import (
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// RootPutRefused and RootPutUnwritten are a root script's exits when a put's check refused its
// file, or the script refused what it would put, said, and when a write failed (hostPut): read
// by the setup's devopsy (scriptExit), between devopsy's pieces only.
const (
	RootPutRefused   = 4
	RootPutUnwritten = 5
)

// RootSaid is a root run's exit once a step failed, each failure said by the run (the activity
// log's, --project-users setup's): no tool's own, since such a run catches every tool's failure
// into its step's, so a tool's exit never reaches the run's and passes for a failure the run
// worded.
const RootSaid = 90

// ServerSetupFlag is the hidden flag behind --server-setup, run by its sessions on the server
// as the deploy user: facts (read-only) and apply. A server without it refuses, naming the
// upgrade.
const ServerSetupFlag = "--server-setup-step"

// ServerReadyFlag is the hidden flag an upload calls first (UploadScript), with the server
// as an address names it: what every release needs of the server (the release root, tar and
// flock), checked by stats and path lookups alone.
const ServerReadyFlag = "--server-ready"

// ServerReadyRefuseWord, after ServerReadyFlag's server, runs every refusal of it and no
// warning, the upload's one word on the setup (the firewall's): a first release's inherited
// variables are written before its upload, which says it.
const ServerReadyRefuseWord = "refuse"

// RestartWaitEnv bounds the wait for Docker's restart, in seconds, for tests.
const RestartWaitEnv = "DEVOPSY_INTERNAL_RESTART_WAIT"

// HostRootEnv roots every path the server's setup reads and writes on the host ("" for /),
// for tests: the facts read there, and the root script gets it as its first argument.
const HostRootEnv = "DEVOPSY_INTERNAL_HOST_ROOT"

// ServerSetupScript runs ServerSetupFlag with args on the server, after the prelude's checks,
// refusing a project user (askedAsProjectUser): the server's setup is its deploy user's.
func ServerSetupScript(t *Target, args []string) string {
	return "set -eu\n" + serverPrelude(t, "--server-setup") + askedAsProjectUser + devopsyCall("", append([]string{ServerSetupFlag}, args...), true) + "\n"
}

// sysctlWords is setup.Sysctls as the root script's loop reads them, <key>=<min> each.
func sysctlWords() string {
	w := make([]string, len(setup.Sysctls))
	for i, c := range setup.Sysctls {
		w[i] = c.Key + "=" + strconv.FormatInt(c.Min, 10)
	}
	return strings.Join(w, " ")
}

// The lines SetupRootScript prints on stdout, one per change.
const (
	SetupPut      = "put"         // put <path>
	SetupMade     = "made"        // made <root>
	SetupGave     = "gave"        // gave <root>
	SetupRaised   = "raised"      // raised <key> to <value>
	SetupMarked   = "marked"      // the restart marker and flag raised
	SetupAsked    = "asked"       // the marker written, Docker's restart about to be asked
	SetupQueued   = "queued"      // Docker's restart queued
	SetupNoSystem = "nosystemctl" // systemctl refused from the chroot: marked instead
	// SetupOther: other <user> <evidence>, the deploy user's record not made, the server showing
	// another deploy user (a docker member's setup record, a release root of another's), and
	// nothing else applied (exit RootPutRefused).
	SetupOther = "other"
	// SetupUnread: unread\t<why>, the deploy user's record there and not readable, nothing else
	// applied (exit RootPutRefused).
	SetupUnread = "unread"
)

// DeployUserOtherFlag is the hidden flag the setup's root run asks, as root, before it makes the
// deploy user's record: what shows the login may not be recorded (cmd/devopsy's otherDeployUser),
// the one judgment of it, which the facts read too.
const DeployUserOtherFlag = "--deploy-user-other"

// DeployUserCheckFlag is the hidden flag a script with no prelude asks for the deploy user's
// check of its login alone (the --ssh-keys scripts, deployUserGate).
const DeployUserCheckFlag = "--deploy-user-check"

// hostDropIn puts the mounts drop-in, $dropin ("" to leave it), under $host_root, says so and
// sets reload: --server-setup's root run and --project-users setup's (ProjectUsersSetupScript)
// both keep it.
var hostDropIn = `if [ -n "$dropin" ]; then
  mkdir -p "$host_root` + path.Dir(setup.MountsDropIn) + `"
  if put "$host_root` + setup.MountsDropIn + `" 644 true "$dropin"; then
    echo "` + SetupPut + ` ` + setup.MountsDropIn + `"
    reload=1
  fi
fi
`

// SetupRootScript is what an apply runs as root on the host, through the util image chrooted
// into it (the system's files under $host_root, the release root as given), in this order:
// the release root made and given to the deploy user; the sysctl file, the live kernel settings
// raised only when lower, the mounts drop-in; daemon.json, by dockerd's own check with the
// unit's flags, last, since a put its check refuses ends the run; each file put only when it
// differs and passes its check; then Docker restarted (the marker written first, on a daemon.json dockerd takes,
// daemon-reload, the restart queued with --no-block), or, when daemon.json changed, the
// marker written and the system's restart flag raised. Its arguments, in order: the host
// root, the deploy user's uid:gid, 1 to make or give the root, the root, daemon.json's text,
// the sysctl file's, the drop-in's (each "" to leave it), 1 to raise the kernel settings, restart
// (now) or mark (the marker and flag, whatever changed; "" marks only when daemon.json
// changed), the InvocationID for the marker, the unit's dockerd flags, one a line, and the
// run's own token, which a restart's marker carries after the id: the id is what pending
// compares, the token which run asked the restart; then the deploy user's record's text ("" to
// leave it), put first of all, the server's devopsy that judges it (devopsy in PATH when
// ""), and the level its failures are said at (failLine: warning under --upgrade, else error).
var SetupRootScript = `set -eu
umask 022
host_root=$1 owner=$2 give=$3 root=$4 daemon=$5 sysctl=$6 dropin=$7 raise=$8 after=$9 id=${10}
dockerd_flags=${11:-} token=${12:-} deploy_user=${13:-} devopsy_bin=${14:-devopsy} fail_level=${15:-}
export dockerd_flags
` + hostPut + hostRestartFlag + `# dockerd's own check of a daemon.json ($1) with the flags docker.service starts it with (one
# a line), as Docker starts on it: saying only what it refuses.
validate='set -f; IFS="
"; out=$(dockerd --validate --config-file "$1" $dockerd_flags 2>&1) || { printf "%s\n" "$out" >&2; exit 1; }'
changed=
# The deploy user's record, put only where the server's devopsy, asked as root under this run's
# own write (DeployUserOtherFlag), finds nothing against it: a record naming another user, one
# it cannot read, or with none yet a server that shows another deploy user, each said on its
# line, nothing else applied (exit RootPutRefused), whatever the facts read before (another user's setup at
# once, a home the login could not see). A missing one is made by a link of a whole file, which
# fails where a run at once made it first, then asked again.
if [ -n "$deploy_user" ]; then
  du=$host_root` + setup.DeployUserFile + `
  mkdir -p "${du%/*}"
  ` + deployUserNameShell + `du_check() {
    du_said=$(` + HostRootEnv + `=$host_root "$devopsy_bin" ` + DeployUserOtherFlag + ` "$du_want" "${owner%%:*}" "$root") || du_said="` + SetupUnread + `	the server's devopsy could not tell"
    [ -z "$du_said" ] || { printf '%s\n' "$du_said"; exit ` + strconv.Itoa(RootPutRefused) + `; }
  }
  du_want=$(printf '%s' "$deploy_user" | deploy_user_name /dev/stdin)
  du_check
  # The whole file only once nothing is against it, so no refusal leaves it behind.
  du_made=
  if [ ! -e "$du" ] && [ ! -L "$du" ]; then
    du_tmp=$(mktemp "$du.XXXXXX")
    if printf '%s' "$deploy_user" >"$du_tmp" && chmod 644 "$du_tmp" && ln "$du_tmp" "$du" 2>/dev/null; then du_made=1; fi
    rm -f "$du_tmp"
  fi
  du_check
  if [ -n "$du_made" ] || put "$du" 644 true "$deploy_user"; then echo "` + SetupPut + ` ` + setup.DeployUserFile + `"; fi
fi
if [ -n "$give" ]; then
  p=$root
  if [ ! -e "$p" ]; then install -d -m 755 "$p"; echo "` + SetupMade + ` $root"; fi
  if [ -n "$(find -H "$p" -maxdepth 0 -user 0)" ]; then chown "$owner" "$p"; echo "` + SetupGave + ` $root"; fi
fi
if [ -n "$sysctl" ]; then
  mkdir -p "$host_root` + path.Dir(setup.SysctlFile) + `"
  if put "$host_root` + setup.SysctlFile + `" 644 true "$sysctl"; then echo "` + SetupPut + ` ` + setup.SysctlFile + `"; fi
fi
if [ -n "$raise" ]; then
  for kv in ` + sysctlWords() + `; do
    k=${kv%=*} min=${kv#*=}
    v=$(cat "$host_root/proc/sys/$(echo "$k" | tr . /)" 2>/dev/null || echo 0)
    case $v in ''|*[!0-9]*) v=0 ;; esac
    if [ "$v" -lt "$min" ] && sysctl -qw "$k=$min"; then echo "` + SetupRaised + ` $k to $min"; fi
  done
fi
reload=
` + hostDropIn + `if [ -n "$reload" ]; then
  # systemd's view of docker.service, so it never says a drop-in changed on disk, whatever
  # follows (a restart the daemon.json put after it may stop); a reload refused waits for
  # the next boot.
  SYSTEMD_IGNORE_CHROOT=1 systemctl daemon-reload || :
fi
# daemon.json last of the puts: its check (dockerd's) is the one that refuses, and a put it
# refuses ends the run with what came before put.
if [ -n "$daemon" ]; then
  mkdir -p "$host_root` + path.Dir(setup.DaemonFile) + `"
  if put "$host_root` + setup.DaemonFile + `" keep:644 "$validate" "$daemon"; then
    changed=1
    echo "` + SetupPut + ` ` + setup.DaemonFile + `"
  fi
fi
mark() {
  restart_flag ` + setup.RestartMarker + ` "$id"
  echo ` + SetupMarked + `
}
case $after in
  restart)
    # A file Docker refuses would keep it down: never restarted on one, whoever wrote it.
    if [ -e "$host_root` + setup.DaemonFile + `" ] && ! sh -c "$validate" sh "$host_root` + setup.DaemonFile + `"; then
      ` + failLine("dockerd refuses "+setup.DaemonFile+", so Docker would not start again: not restarted", report.Fix("correct the file, then run --server-setup again")) + `
      exit ` + strconv.Itoa(RootPutRefused) + `
    fi
    # The marker first, with the InvocationID read before the run: a restart that comes ends
    # it by its new id, and one that does not leaves Docker pending, whatever reaches the
    # caller of a run the restart cuts.
    printf '%s\n' "$id${token:+ $token}" >"$host_root` + setup.RestartMarker + `"
    echo ` + SetupAsked + `
    # The unit's start counter cleared: docker.service allows a few starts a minute
    # (StartLimitBurst), a fresh server's install and restarts by hand count, and a restart
    # someone asked for is no crash loop. Its failure changes nothing of the restart.
    SYSTEMD_IGNORE_CHROOT=1 systemctl reset-failed docker.service || :
    if SYSTEMD_IGNORE_CHROOT=1 systemctl daemon-reload && SYSTEMD_IGNORE_CHROOT=1 systemctl restart --no-block docker.service; then
      echo ` + SetupQueued + `
    else
      ` + echoLine(report.WarnLevel, "systemctl could not restart Docker from devopsy's container") + `
      echo ` + SetupNoSystem + `
      mark
    fi ;;
  mark) mark ;;
  *) [ -z "$changed" ] || mark ;;
esac
`

// The lines ActivityRootScript prints on stdout, one per change.
const (
	ActivityMadeDir       = "made-dir"       // the log's directory made
	ActivityOwnedDir      = "owned-dir"      // its owner, group and mode put back
	ActivityMadeLog       = "made-log"       // the log made
	ActivityOwnedLog      = "owned-log"      // its owner, group and mode put back
	ActivityFlagged       = "flagged"        // the log made append-only
	ActivityJoined        = "joined"         // the deploy user added to the adm group
	ActivityMadeProjects  = "made-projects"  // the projects' files' directory made
	ActivityOwnedProjects = "owned-projects" // its owner, group and mode put back
	ActivityPutRotate     = "put-rotate"     // the rotation's file put
	ActivityLogFailed     = "failed log"     // the log's step failed, said: none of it is judged again
	ActivityRotateFailed  = "failed rotate"  // the rotation's put failed, said
)

// ActivityRootScript makes the activity log as root on the host, through the util image
// chrooted into it (the system's files under $host_root), with CAP_LINUX_IMMUTABLE for its
// flag and nothing else: the directory root's, the deploy user's group's to enter (0751); the
// log the deploy user's in its group (adm, else the deploy user's own), 0640, append-only; the
// projects' files' directory beside it the deploy user's alone (0700); the deploy user in adm,
// so it reads the rotated files; the rotation's file put by logrotate's own
// check, its temporary file outside /etc/logrotate.d/. Its arguments: the host root, the
// deploy user's uid:gid and name, the log's group's gid ("" for the deploy user's), the
// rotation's text ("" to leave it), what to do of the log, as words (dir, log, flag, join,
// projects),
// and the level its failures are said at (warning under --upgrade, else error). It first
// judges again what the facts judged (activityRead), and touches nothing unless the log's
// directory and everything above it are no other user's to change (safe_path), the directory,
// if there, is root's and no one else's to write, and the log, if there, is a file with no
// other name: past that, no one but root can swap a part. A file with the flag has it lifted
// before its owner is put back (no chown passes it) and set again. A failure in the log's step
// is said and leaves what of the log comes after it, the deploy user's join to adm and the
// rotation going on; the script then exits
// RootSaid. Under a host root (the tests'), root is the user it runs as, as devopsy judges it.
var ActivityRootScript = `set -u
umask 022
host_root=$1 owner=$2 name=$3 group=$4 rotate=$5 actions=$6 fail_level=${7:-}
` + hostPut + safePath + `d=$host_root` + activity.Dir + ` f=$host_root` + activity.Path + ` p=$host_root` + activity.ProjectsDir + `
grp=${group:-${owner#*:}} ruid=0 failed= logfailed=
[ -z "$host_root" ] || ruid=$(id -u)
has() { case " $actions " in *" $1 "*) return 0 ;; esac; return 1; }
# refuse is a path refused before anything changed: the run stops there.
refuse() { ` + failLine("$1: devopsy did not touch the activity log") + `; echo ` + ActivityLogFailed + `; exit ` + strconv.Itoa(RootSaid) + `; }
# logfail is a failure in the log's step, said: what of the log comes after it is left, the
# join and the rotation go.
logfail() { ` + failLine("$1") + `; [ -n "$logfailed" ] || echo ` + ActivityLogFailed + `; logfailed=1 failed=1; }
space=$d
safe_path || refuse "$d, or a directory above it, could be changed by another user"
if [ -e "$d" ] || [ -L "$d" ]; then
  set -- $(ls -ldn "$d")
  case $1 in d*) ;; *) refuse "$d is not root's directory" ;; esac
  [ "$3" = "$ruid" ] || refuse "$d is not root's directory"
  ! others_write "$1" || refuse "$d is writable by others than root"
fi
if [ -e "$f" ] || [ -L "$f" ]; then
  set -- $(ls -ldn "$f")
  [ -f "$f" ] && [ ! -L "$f" ] && [ "$2" = 1 ] || refuse "$f is no file of its own"
fi
if has dir; then
  if [ ! -e "$d" ]; then
    mkdir -p "${d%/*}" && mkdir -m ` + fmt.Sprintf("%o", setup.ActivityDirMode) + ` "$d" && chown "$ruid:${owner#*:}" "$d" && echo ` + ActivityMadeDir + ` ||
      logfail "devopsy could not make $d"
  else
    chown "$ruid:${owner#*:}" "$d" && chmod ` + fmt.Sprintf("%o", setup.ActivityDirMode) + ` "$d" && echo ` + ActivityOwnedDir + ` ||
      logfail "devopsy could not give $d back to root"
  fi
fi
if has log && [ -z "$logfailed" ]; then
  if [ ! -e "$f" ]; then
    install -m ` + fmt.Sprintf("%o", setup.ActivityFileMode) + ` -o "${owner%%:*}" -g "$grp" /dev/null "$f" && echo ` + ActivityMadeLog + ` ||
      logfail "devopsy could not make $f"
  else
    chattr -a "$f" 2>/dev/null || :
    chown "${owner%%:*}:$grp" "$f" && chmod ` + fmt.Sprintf("%o", setup.ActivityFileMode) + ` "$f" && echo ` + ActivityOwnedLog + ` ||
      logfail "devopsy could not give $f back to the deploy user"
  fi
fi
if has flag && [ -z "$logfailed" ]; then
  chattr +a "$f" && echo ` + ActivityFlagged + ` || logfail "devopsy could not make $f append-only"
fi
# The projects' files' directory, the deploy user's alone, never a link: the door writes in it.
if has projects && [ -z "$logfailed" ]; then
  if [ -L "$p" ] || { [ -e "$p" ] && [ ! -d "$p" ]; }; then
    logfail "$p is a symbolic link or no directory"
  elif [ ! -e "$p" ]; then
    mkdir -m ` + fmt.Sprintf("%o", setup.ProjectsDirMode) + ` "$p" && chown "$owner" "$p" && echo ` + ActivityMadeProjects + ` ||
      logfail "devopsy could not make $p"
  else
    chown "$owner" "$p" && chmod ` + fmt.Sprintf("%o", setup.ProjectsDirMode) + ` "$p" && echo ` + ActivityOwnedProjects + ` ||
      logfail "devopsy could not give $p back to the deploy user"
  fi
fi
# The group reads the rotated files whatever became of the log.
if has join; then
  usermod -aG ` + setup.AdmGroup + ` "$name" && echo ` + ActivityJoined + ` || logfail "devopsy could not add $name to the ` + setup.AdmGroup + ` group"
fi
if [ -n "$rotate" ]; then
  mkdir -p "$host_root` + path.Dir(setup.LogrotateFile) + `"
  pe=0
  ( put "$host_root` + setup.LogrotateFile + `" 644 'logrotate -d "$1"' "$rotate" "$host_root` + setup.LogrotateTemp + `" ) || pe=$?
  case $pe in 0) echo ` + ActivityPutRotate + ` ;; 1) ;; *) echo ` + ActivityRotateFailed + `; failed=1 ;; esac
fi
[ -z "$failed" ] || exit ` + strconv.Itoa(RootSaid) + `
`

// hostRestartFlag is restart_flag <marker> <content>: the marker of what waits for a restart,
// holding content, and the system's restart flag raised with devopsy in its .pkgs, once. Its paths are under $host_root, unset on the host itself.
var hostRestartFlag = `restart_flag() {
  printf '%s\n' "$2" >"${host_root:-}$1"
  touch "${host_root:-}` + RebootRequired + `"
  grep -qx devopsy "${host_root:-}` + RebootRequired + `.pkgs" 2>/dev/null || echo devopsy >>"${host_root:-}` + RebootRequired + `.pkgs"
}
`

// RebootRequired is the system's restart flag, which unattended-upgrades takes at its reboot
// time (devopsy-server's DEVOPSY_AUTO_REBOOT_TIME), its .pkgs naming what asked for it.
const RebootRequired = "/run/reboot-required"
