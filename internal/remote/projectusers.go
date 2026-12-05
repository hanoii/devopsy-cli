package remote

import (
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// ProjectUsersFlag is the hidden flag behind --project-users, run by its session on the
// server as the deploy user: a server without it refuses, naming the upgrade.
const ProjectUsersFlag = "--project-users-step"

// ProjectUsersScript runs ProjectUsersFlag with args on the server, after the prelude's checks,
// refusing a project user (askedAsProjectUser): project users are their deploy user's.
func ProjectUsersScript(t *Target, args []string) string {
	return "set -eu\n" + serverPrelude(t) + askedAsProjectUser + devopsyCall("", append([]string{ProjectUsersFlag}, args...), true) + "\n"
}

// DoorSSHDropIn, DoorKeysCommand and DoorSudoers are what devopsy puts on a host for its
// project users, all of them devopsy's own interface: written by --project-users setup.
const (
	DoorSSHDropIn   = "/etc/ssh/sshd_config.d/devopsy.conf"
	DoorKeysCommand = "/usr/local/libexec/devopsy-authorized-keys"
	DoorShell       = "/usr/local/libexec/devopsy-shell"
	DoorSudoers     = "/etc/sudoers.d/devopsy-projects"
	DoorDockerLink  = "/usr/local/bin/docker"
)

// doorLogin are the drop-in's login settings, written by doorDropIn and checked by
// doorSSHDTakes as sshd -T prints them: nothing of the home runs at a login (~/.ssh/rc), which
// a leaked key would leave for the next login of a key kept, and nothing is forwarded, devopsy
// forwarding nothing for a project user: a process a leaked key left could use an operator's
// forwarded agent. DisableForwarding is not enough alone: sshd before OpenSSH 10.0 still
// forwarded X11 and an agent with it, and before 10.4 a tunnel.
var doorLogin = [][2]string{
	{"PermitUserRC", "no"},
	{"DisableForwarding", "yes"},
	{"AllowAgentForwarding", "no"},
	{"X11Forwarding", "no"},
	{"PermitTunnel", "no"},
	{"AllowTcpForwarding", "no"},
	{"AllowStreamLocalForwarding", "no"},
}

// doorDropIn is sshd's part: a project user's keys are its deploy user's, asked of devopsy,
// never its own ~/.ssh/authorized_keys, then doorLogin. A Match ends with its included file.
func doorDropIn(deploy string) string {
	s := "# Written by devopsy (devopsy @<server> --project-users setup): a project user's keys are\n" +
		"# its deploy user's, asked of devopsy, never its own ~/.ssh/authorized_keys.\n" +
		"Match Group " + DoorGroup + "\n" +
		"\tAuthorizedKeysFile none\n" +
		"\tAuthorizedKeysCommand " + DoorKeysCommand + " %u\n" +
		"\tAuthorizedKeysCommandUser " + deploy + "\n"
	for _, kv := range doorLogin {
		s += "\t" + kv[0] + " " + kv[1] + "\n"
	}
	return s
}

// doorLoginTaken is doorLogin as sshd -T prints it, one quoted word each, for a shell's for.
func doorLoginTaken() string {
	w := make([]string, len(doorLogin))
	for i, kv := range doorLogin {
		w[i] = Quote(strings.ToLower(kv[0]) + " " + kv[1])
	}
	return strings.Join(w, " ")
}

// doorKept are the variables the door's sudo rule keeps: the session's address in its two
// forms, for the hints the door says (SessionFrom), and not the operator's command, which
// no hint of the door's gives; and the token its client hands it (ProofEnv), which the door
// takes only as 32 hex digits, only to prove its own lines, before it reads anything else.
var doorKept = []string{AddressEnv, HintAddressEnv, ProofEnv}

// doorKeysCommand is the root-owned script sshd runs, since it refuses a command root does
// not own, and the binary is the deploy user's so that it upgrades itself.
func doorKeysCommand(devopsy string) string {
	return "#!/bin/sh\n# Written by devopsy (devopsy @<server> --project-users setup): sshd's\n" +
		"# AuthorizedKeysCommand for project users.\nexec " + Quote(devopsy) + " --authorized-keys \"$1\"\n"
}

// doorSudoers is the door's two rules: a project user asks its deploy user, which reads a
// project's tree as that project's user. Neither sudo keeps a variable of its caller's,
// whatever the server's sudoers keeps for others: Go's runtime reads some (GODEBUG) before the
// door clears its environment, and a read runs as the project user, who reads its
// environment through /proc. The door's keeps only what a session carries for its hints and
// the session's token its client hands it (doorKept), by name, which the door reads, checks and
// clears before anything else. The
// Defaults are the command's, which sudo applies after every user's, group's and run-as
// user's, wherever those are written. The door's runs on its caller's terminal, with no
// pseudo-terminal of sudo's own (!use_pty, on in Ubuntu's sudoers): sudo-rs (0.2.13) hands
// its pty's foreground to its child alone, so docker's compose plugin, a grandchild, is
// stopped as it starts on it and never resumed, and with it every compose call a project
// user makes from a terminal. use_pty keeps a less trusted target from typing into its
// caller's terminal, and the door's target is the deploy user; the read's, the project user,
// keeps it, though a read runs in a session of its own with no terminal (doorRead).
func doorSudoers(deploy, devopsy string) string {
	return "# Written by devopsy (devopsy @<server> --project-users setup): the door's rules.\n" +
		"Cmnd_Alias DEVOPSY_DOOR = " + devopsy + " --door *\n" +
		"Defaults!DEVOPSY_DOOR env_reset, !env_keep, env_keep = \"" + strings.Join(doorKept, " ") + "\", !setenv, !use_pty\n" +
		"%" + DoorGroup + " ALL=(" + deploy + " : " + DoorRunGroup + ") NOPASSWD: DEVOPSY_DOOR\n" +
		"Cmnd_Alias DEVOPSY_DOOR_READ = " + devopsy + " --door-read *\n" +
		"Defaults!DEVOPSY_DOOR_READ env_reset, !env_keep, !setenv\n" +
		deploy + " ALL=(%" + DoorGroup + ") NOPASSWD: DEVOPSY_DOOR_READ\n"
}

// DoorPiece is one of what --project-users setup puts on the host for the door
// (DoorPiecesScript): a group, a file with its text, or a link with the path it names.
type DoorPiece struct{ Path, Text, Link, Group string }

// Name is how devopsy names p in what it says: its path, or the group's name for a group.
func (p DoorPiece) Name() string {
	if p.Group != "" {
		return "the group " + p.Group
	}
	return p.Path
}

// DoorPieces are the door's host pieces as this devopsy writes them, the one list
// --project-users setup writes and judges, --server-info and add compare the host's with
// (DoorPiecesStale): a server upgraded keeps what an older devopsy wrote until a setup writes
// them again.
func DoorPieces(deploy, devopsy string) []DoorPiece {
	return []DoorPiece{
		{Group: DoorGroup},
		{Group: DoorRunGroup},
		{Path: DoorSudoers, Text: doorSudoers(deploy, devopsy)},
		{Path: DoorKeysCommand, Text: doorKeysCommand(devopsy)},
		{Path: DoorSSHDropIn, Text: doorDropIn(deploy)},
		{Path: DoorDockerLink, Link: devopsy},
		{Path: DoorShell, Link: devopsy},
	}
}

// DoorPiecesRead prints, as root on the host, one line per argument after the first, the host
// root ("" on the host itself), in their order: an argument g:<name> "group" for a group in the
// group file, l:<path> a link's "link <what it names>", f:<path> followed by the text devopsy
// writes there "same" for a file with that text (through a link, as put leaves one with the
// same text) and "file" for one with another, "other" for something else there (a file where
// a link goes, a directory), and "none" for nothing: compared by cmp, as put does, which every
// server has, where a hash's tool may be missing. Only the
// sudo rule needs root (0440), the others read the same way.
const DoorPiecesRead = `host_root=$1; shift
while [ $# -gt 0 ]; do
  a=$1; shift
  p=${a#?:}
  case $a in
    g:*) if cut -d: -f1 "$host_root/etc/group" 2>/dev/null | grep -qxF "$p"; then echo group; else echo none; fi ;;
    l:*) if [ -L "$host_root$p" ]; then printf 'link %s\n' "$(readlink "$host_root$p")"
      elif [ -e "$host_root$p" ]; then echo other; else echo none; fi ;;
    *) t=$1; shift
      if [ -f "$host_root$p" ]; then
        if printf '%s' "$t" | cmp -s - "$host_root$p"; then echo same; else echo file; fi
      elif [ -e "$host_root$p" ] || [ -L "$host_root$p" ]; then echo other; else echo none; fi ;;
  esac
done
` + sshdPidFile + `if [ -z "$spf" ]; then
  echo ` + DoorSSHDNone + `
elif behind; then
  echo ` + DoorSSHDBehind + `
else
  echo ` + DoorSSHDRead + `
fi
`

// sshdPidFile sets $spf to the pid file of the sshd that listens, as sshd -T names it, "" when it
// names none or there is none (no listener: a socket's sshd not started yet, one per
// connection), under $host_root, and defines behind, which says whether the door's drop-in is
// newer than it: sshd writes it at each start and reload, so such a drop-in is one the live
// sshd has not read, which sshd -T, reading the files, cannot tell. A mode changed alone
// changes no modification time.
const sshdPidFile = `spf=$(sshd -T 2>/dev/null | sed -n 's/^pidfile //p') || spf=
case $spf in /*) [ -e "$host_root$spf" ] || spf= ;; *) spf= ;; esac
behind() { [ -n "$(find "$host_root"` + DoorSSHDropIn + ` -prune -newer "$host_root$spf" 2>/dev/null)" ]; }
`

// DoorSSHDBehind, DoorSSHDRead and DoorSSHDNone are DoorPiecesRead's last line: the live sshd
// has not read the door's drop-in since it changed, it has, or no sshd listens (it reads the
// drop-in at its start).
const (
	DoorSSHDBehind = "sshd behind"
	DoorSSHDRead   = "sshd read"
	DoorSSHDNone   = "sshd none"
)

// DoorPiecesArgs are DoorPiecesRead's arguments for pieces, on the host whose root is
// hostRoot ("" on the host itself).
func DoorPiecesArgs(hostRoot string, pieces []DoorPiece) []string {
	args := []string{hostRoot}
	for _, p := range pieces {
		switch {
		case p.Group != "":
			args = append(args, "g:"+p.Group)
		case p.Link != "":
			args = append(args, "l:"+p.Path)
		default:
			args = append(args, "f:"+p.Path, p.Text)
		}
	}
	return args
}

// DoorHost is what DoorPiecesRead found: the pieces the host has otherwise than devopsy writes
// them, SSHDListens when an sshd listens, and SSHDBehind when it has not read the door's
// drop-in since it changed.
type DoorHost struct {
	Stale       []StalePiece
	SSHDListens bool
	SSHDBehind  bool
}

// StalePiece is a piece the host has otherwise than devopsy writes it, Missing when it has none.
type StalePiece struct {
	DoorPiece
	Missing bool
}

// DoorPiecesStale is what the host has of pieces, from DoorPiecesRead's output for them: those
// it has otherwise than they are, missing ones included, and whether sshd read the drop-in; an
// error when the output is not one line per piece and sshd's.
func DoorPiecesStale(pieces []DoorPiece, read string) (DoorHost, error) {
	lines := strings.Split(strings.TrimSuffix(read, "\n"), "\n")
	sshd := ""
	if len(lines) == len(pieces)+1 {
		sshd = lines[len(pieces)]
	}
	if sshd != DoorSSHDBehind && sshd != DoorSSHDRead && sshd != DoorSSHDNone {
		return DoorHost{}, fmt.Errorf("the read of the door's pieces gave %d lines for %d pieces and sshd's", len(lines), len(pieces))
	}
	var stale []StalePiece
	for i, p := range pieces {
		want := "link " + p.Link
		switch {
		case p.Group != "":
			want = "group"
		case p.Link == "":
			want = "same"
		}
		if lines[i] != want {
			stale = append(stale, StalePiece{DoorPiece: p, Missing: lines[i] == "none"})
		}
	}
	return DoorHost{Stale: stale, SSHDListens: sshd != DoorSSHDNone, SSHDBehind: sshd == DoorSSHDBehind}, nil
}

// doorTreeCheck refuses a tree that is there and not the user's ($1 the user, $2 the tree): it
// would hand that user what another made there, whose entries it could then rename. A link
// there is never the user's.
var doorTreeCheck = `if [ -n "$2" ] && { [ -e "$2" ] || [ -L "$2" ]; }; then
  if [ -L "$2" ] || [ -z "$(find "$2" -maxdepth 0 -user "$1" 2>/dev/null)" ]; then
    ` + echoLine(report.ErrorLevel, "$2 is there already, and not $1's: move it aside first, since a project user gets only a tree --project-users add made") + `
    exit 1
  fi
fi
`

// doorUserCheck refuses a Unix user that is there and no project user ($1 the user): one add
// made is in the group, remove keeping it there, while any other is someone's account (the
// deploy user's, named devopsy-<project>), which the group would take from sshd's own keys
// and put behind the firewall, its home handed to the door.
var doorUserCheck = `if id -u "$1" >/dev/null 2>&1 && ! id -nG "$1" | tr ' ' '\n' | grep -qx ` + DoorGroup + `; then
  ` + echoLine(report.ErrorLevel, "a Unix user $1 is there already, and no project user: a project user is one --project-users add made") + `
  exit 1
fi
`

// hostGroup makes the project users' group when it is not there yet.
var hostGroup = "getent group " + DoorGroup + " >/dev/null || groupadd --system " + DoorGroup + "\n" +
	"getent group " + DoorRunGroup + " >/dev/null || groupadd --system " + DoorRunGroup + "\n"

// hostPut is put <file> <mode> <check> <content> [<temp>]: content into file when it differs,
// written first to a temporary file beside it, or starting with temp (on its filesystem, where
// a file beside it would be read: /etc/logrotate.d/), checked before it lands, succeeding only then (a check that refuses ends the run with RootPutRefused,
// a write that fails with RootPutUnwritten); when the text is the same it fails, its mode set
// back first when only that differs and the file is no link, which no caller reads as a new
// text (a reboot, a reload). A link with the same text stays as it is; with another, any mode
// but keep: puts a file of devopsy's in its place. A mode keep:<mode> keeps the file as its
// admin has it: a link stays, the file it names written; its own mode and owner, <mode>
// (root's) only for a file it makes. Never in a pipeline, whose subshell an exit would leave
// alone.
var hostPut = `put() {
  pf=$1
  case $2 in
    keep:*)
      pn=0
      while [ -L "$pf" ] && [ "$pn" -lt 40 ]; do
        pl=$(readlink "$pf")
        case $pl in /*) pf=$pl ;; *) pf=$(dirname "$pf")/$pl ;; esac
        pn=$((pn + 1))
      done ;;
  esac
  # Called in an if, set -e holds nothing here: each step's failure (a full disk, a
  # read-only file system) fails the run itself, never reads as the same text.
  tmp=$(mktemp "${5:-$pf}.XXXXXX") || { ` + failLine("$1 could not be written") + `; exit ` + strconv.Itoa(RootPutUnwritten) + `; }
  # The text first, while the file is mktemp's, 600 and root's, then its mode: a mode with no
  # owner's write (sudoers' 440) would refuse the text to any user but root.
  case $2 in
    keep:*) if [ -e "$pf" ]; then cp -p "$pf" "$tmp"; fi ;;
  esac || { rm -f "$tmp"; ` + failLine("$1 could not be written") + `; exit ` + strconv.Itoa(RootPutUnwritten) + `; }
  printf '%s' "$4" >"$tmp" || { rm -f "$tmp"; ` + failLine("$1 could not be written") + `; exit ` + strconv.Itoa(RootPutUnwritten) + `; }
  case $2 in
    keep:*) [ -e "$pf" ] || chmod "${2#keep:}" "$tmp" ;;
    *) chmod "$2" "$tmp" ;;
  esac || { rm -f "$tmp"; ` + failLine("$1 could not be written") + `; exit ` + strconv.Itoa(RootPutUnwritten) + `; }
  if cmp -s "$tmp" "$pf" 2>/dev/null; then
    rm -f "$tmp"
    # The same text in another mode (a loader that lost its exec bit) takes the mode back, the
    # text unchanged, reporting nothing new; a link's file keeps its mode, a file devopsy may
    # not own.
    case $2 in keep:*) ;; *) [ -L "$pf" ] || [ -z "$(find "$pf" -prune ! -perm "$2")" ] || chmod "$2" "$pf" ;; esac
    return 1
  fi
  # The check's own words only when it refuses: a tool that says it passed (sudo-rs's visudo,
  # even with -q) would show raw among devopsy's lines.
  if ! pc=$(sh -c "$3" sh "$tmp" 2>&1); then
    [ -z "$pc" ] || printf '%s\n' "$pc" >&2
    rm -f "$tmp"; ` + failLine("$1 did not pass its check") + `; exit ` + strconv.Itoa(RootPutRefused) + `
  fi
  mv -f "$tmp" "$pf" || { rm -f "$tmp"; ` + failLine("$1 could not be written") + `; exit ` + strconv.Itoa(RootPutUnwritten) + `; }
}
`

// doorPieceSh is piece <path> <mode> <check> <content>, put for a door piece (DoorPieces), and
// piece_link <target> <link>, a link to target: each under $host_root, written only when missing
// or different, and said on stdout as SetupPut and its path when written.
var doorPieceSh = `piece() {
  pp=$1; shift
  put "$host_root$pp" "$@" || return 1
  echo "` + SetupPut + ` $pp"
}
piece_link() {
  [ "$(readlink "$host_root$2" 2>/dev/null || :)" != "$1" ] || return 0
  ln -sfn "$1" "$host_root$2"
  echo "` + SetupPut + ` $2"
}
`

// DoorSSHDReloaded is DoorPiecesScript's line for sshd reloaded, with its unit, and
// DoorSSHDPending its line for a reload it could not do or confirm, said by the script itself.
const (
	DoorSSHDReloaded = "reloaded"
	DoorSSHDPending  = "pending"
)

// sshdTake has the live sshd read the door's drop-in where it has not (sshdPidFile): a reload,
// through systemd, of the active service whose main process is the one in sshd's pid file, so
// the distribution's own reload runs (its sshd -t on some), whatever the service is named, and
// sshd's open connections stay; then a wait of up to 10 seconds for sshd to write its pid file
// again, its own sign that it read its config. It runs right after the drop-in's sshd -t, the
// one check before a reload on a distribution whose unit has none: sshd reloaded on a config
// it refuses exits, and no new login gets in. A reload it could not do (no service found,
// systemd refusing it) or an sshd that did not come back it says as an error, exiting
// RootSaid, one it cannot confirm (sshd still running, its pid file not written again) as a
// warning, each printing DoorSSHDPending; a reload confirmed prints DoorSSHDReloaded and the
// unit. A service that
// runs no sshd (a pid file left, its pid another's now) is not reloaded.
var sshdTake = `sd() { SYSTEMD_IGNORE_CHROOT=1 systemctl "$@"; }
` + sshdPidFile + `if [ -n "$spf" ] && behind; then
  pid=$(head -n 1 "$host_root$spf" 2>/dev/null || :)
  unit=
  case $pid in
    '' | *[!0-9]*) ;;
    *)
      if units=$(sd show --type=service --state=active -p Id -p MainPID '*' 2>/dev/null); then
        unit=$(printf '%s\n\n' "$units" | {
          id='' mp='' found=''
          while IFS= read -r l; do
            # Each pattern opens with its parenthesis: inside $(...), bash takes a bare one's
            # closing parenthesis for the substitution's end.
            case $l in
              (Id=*) id=${l#Id=} ;;
              (MainPID=*) mp=${l#MainPID=} ;;
              ('') [ "$mp" != "$pid" ] || found=$id; id='' mp='' ;;
            esac
          done
          printf '%s\n' "$found"
        })
        case $(sd show -p ExecStart --value "$unit" 2>/dev/null) in *sshd*) ;; *) unit= ;; esac
      fi ;;
  esac
  if [ -z "$unit" ]; then
    ` + echoLine(report.ErrorLevel, "sshd runs under no service devopsy found, so devopsy did not reload it: it reads "+DoorSSHDropIn+" at its next start", report.Fix("reload it, as root, or reboot the server at a quiet time")) + `
    echo ` + DoorSSHDPending + `
    exit ` + strconv.Itoa(RootSaid) + `
  elif ! said=$(sd reload "$unit" 2>&1); then
    [ -z "$said" ] || printf '%s\n' "$said" >&2
    ` + echoLine(report.ErrorLevel, "systemd did not reload $unit, so sshd has not read "+DoorSSHDropIn, report.Fix("reload it, as root, once what systemd said is fixed:", "systemctl reload $unit")) + `
    echo ` + DoorSSHDPending + `
    exit ` + strconv.Itoa(RootSaid) + `
  else
    n=0
    while [ "$n" -lt 50 ] && { behind || [ "$(head -n 1 "$host_root$spf" 2>/dev/null || :)" != "$(sd show -p MainPID --value "$unit" 2>/dev/null || :)" ]; }; do
      n=$((n + 1)); sleep 0.2
    done
    if [ "$n" -lt 50 ]; then
      echo "` + DoorSSHDReloaded + ` $unit"
    elif [ "$(sd show -p ActiveState --value "$unit" 2>/dev/null || :)" != active ]; then
      ` + echoLine(report.ErrorLevel, "sshd did not come back from its reload ($unit): no new login gets in until it runs again, and open sessions stay", report.Fix("check its config, then start it, as root:", "sshd -t && systemctl restart $unit")) + `
      echo ` + DoorSSHDPending + `
      exit ` + strconv.Itoa(RootSaid) + `
    else
      ` + echoLine(report.WarnLevel, "devopsy cannot tell whether sshd read "+DoorSSHDropIn+": $unit did not write its pid file again within 10 seconds", report.Fix("reload it, as root:", "systemctl reload $unit")) + `
      echo ` + DoorSSHDPending + `
    fi
  fi
fi
`

// RebootRequired is the system's restart flag, which unattended-upgrades takes at its reboot
// time (devopsy-server's DEVOPSY_AUTO_REBOOT_TIME), its .pkgs naming what asked for it.
const RebootRequired = "/run/reboot-required"

// doorSSHDTakes fails unless sshd takes the drop-in for $user, as it resolves that user's
// settings (sshd -T): devopsy's keys command as the deploy user, and no file of keys. A
// sshd_config with no Include of sshd_config.d, or with it below a Match, parses (sshd -t)
// and leaves the user on its own ~/.ssh/authorized_keys, where a leaked key adds a second one.
// The user stays with no keys: its entry is written only after this script.
func doorSSHDTakes(deploy string) string {
	return `[ -d /run/sshd ] || mkdir -p -m 755 /run/sshd
eff=$(sshd -T -C "user=$user,host=devopsy,addr=127.0.0.1" 2>&1) || { ` + echoLine(report.ErrorLevel, "sshd -T for $user failed: $eff") + `; exit 1; }
if ! { printf '%s\n' "$eff" | grep -qx 'authorizedkeysfile none' &&
  printf '%s\n' "$eff" | grep -qxF 'authorizedkeyscommand ` + DoorKeysCommand + ` %u' &&
  printf '%s\n' "$eff" | grep -qxF 'authorizedkeyscommanduser '` + Quote(deploy) + `; }; then
  ` + echoLine(report.ErrorLevel, "sshd does not take "+DoorSSHDropIn+" for $user, which would log in by its own ~/.ssh/authorized_keys", report.Fix("include it in /etc/ssh/sshd_config, at its top, before any Match:", "Include /etc/ssh/sshd_config.d/*.conf")) + `
  exit 1
fi
# sshd takes each setting's first value: a Match ahead of devopsy's could leave the user's
# ~/.ssh/rc running at a login, or forward it an agent or a port.
for want in ` + doorLoginTaken() + `; do
  printf '%s\n' "$eff" | grep -qx "$want" || {
    ` + echoLine(report.ErrorLevel, "sshd does not take "+DoorSSHDropIn+"'s $want for $user: another value comes first", report.Fix("drop that setting from the Match or the file sshd reads before it, for the "+DoorGroup+" group")) + `
    exit 1
  }
done
`
}

// DoorDevopsyPath refuses a path of devopsy's that sudoers would read as more than a path: it
// has no quoting, and a space, a comma, a colon, an equals sign or a backslash mean something,
// a glob's characters (* ? [ ]) match other paths, # starts a comment and ! negates.
func DoorDevopsyPath(p string) error {
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, " \t,:=\\\n\"'*?[]#!") {
		return fmt.Errorf("devopsy is at %s, which sudo's rules cannot name: put it at a path with none of space , : = \\ * ? [ ] # ! or quotes", p)
	}
	return nil
}

// DoorPiecesScript is --project-users setup's root run for the door's pieces (DoorPieces), as
// root on the host through the util image chrooted into it, its system paths under its one
// argument, the host root ("" on the host itself): it refuses while root or the deploy user is
// in the project users' group, whose keys sshd would then take from devopsy, and a real docker
// where the door's docker goes, which would put project users on the socket; then it makes the
// groups, and puts each piece only when missing or different, checked before it lands (visudo,
// sh -n, sshd -t, the drop-in there before put back on a refusal), each said on stdout
// (DoorSetupGroup, SetupPut), a refusal said and exiting RootSaid; then sshd made to read the
// drop-in where it has not (sshdTake).
func DoorPiecesScript(deploy, devopsy string) string {
	return `set -eu
umask 022
host_root=$1
for u in root ` + Quote(deploy) + `; do
  if id -nG "$u" 2>/dev/null | tr ' ' '\n' | grep -qx ` + DoorGroup + `; then
    ` + echoLine(report.ErrorLevel, "$u is in "+DoorGroup+", and sshd would ignore its own keys for devopsy's", report.Fix("take it out first:", "gpasswd -d $u "+DoorGroup)) + `
    exit ` + strconv.Itoa(RootSaid) + `
  fi
done
# A project user's docker is devopsy, which asks the door; the deploy user's goes through it to
# Docker. A real docker there would put the project users on the socket.
if [ ! -L "$host_root"` + DoorDockerLink + ` ] && [ -e "$host_root"` + DoorDockerLink + ` ]; then
  ` + echoLine(report.ErrorLevel, DoorDockerLink+" is a real docker: project users would reach the socket through it") + `
  exit ` + strconv.Itoa(RootSaid) + `
fi
for g in ` + DoorGroup + ` ` + DoorRunGroup + `; do
  getent group "$g" >/dev/null || { groupadd --system "$g" && echo "` + DoorSetupGroup + ` $g"; }
done
` + hostPut + doorPieceSh + `mkdir -p "$host_root"` + path.Dir(DoorSudoers) + ` "$host_root"` + path.Dir(DoorKeysCommand) + ` "$host_root"` + path.Dir(DoorSSHDropIn) + ` "$host_root"` + path.Dir(DoorDockerLink) + `
piece_link ` + Quote(devopsy) + ` ` + DoorDockerLink + `
piece ` + DoorSudoers + ` 440 'visudo -cqf "$1"' ` + Quote(doorSudoers(deploy, devopsy)) + ` || :
piece ` + DoorKeysCommand + ` 755 'sh -n "$1"' ` + Quote(doorKeysCommand(devopsy)) + ` || :
# A project user's login shell is devopsy too (its runDoorShell): static, nothing a login's
# environment names (LD_PRELOAD from a home's ~/.pam_environment) loads into it, and it hands
# /bin/sh an environment of its own.
piece_link ` + Quote(devopsy) + ` ` + DoorShell + `
# sshd -t refuses with no privilege separation directory, which a socket's sshd not started
# yet has not made (Debian's).
[ -d "$host_root/run/sshd" ] || mkdir -p -m 755 "$host_root/run/sshd"
old=$(cat "$host_root"` + DoorSSHDropIn + ` 2>/dev/null || :)
if piece ` + DoorSSHDropIn + ` 644 true ` + Quote(doorDropIn(deploy)) + `; then
  if ! sshd -t; then
    if [ -n "$old" ]; then printf '%s\n' "$old" >"$host_root"` + DoorSSHDropIn + `; else rm -f "$host_root"` + DoorSSHDropIn + `; fi
    ` + echoLine(report.ErrorLevel, "sshd refused "+DoorSSHDropIn+": put back as it was") + `
    exit ` + strconv.Itoa(RootSaid) + `
  fi
fi
` + sshdTake
}

// DoorHostScript is what --project-users add does as root on the host, through the util
// image (chroot into /host), once the door's pieces are as this devopsy writes them
// (DoorPiecesScript, --project-users setup's): the user, its home and its tree. Its arguments:
// the user, the tree to make ("" for the home's default), the release root the project user's
// own config names ("" for none), and the id a user made here takes, uid and gid ("" when the
// user is there).
func DoorHostScript(deploy string) string {
	return `set -eu
umask 022
user=$1 tree=$2 root=$3 id=$4
group=` + DoorGroup + `
(set -- "$user" "$tree"
` + doorUserCheck + doorTreeCheck + `)
made=
if ! id -u "$user" >/dev/null 2>&1; then
  # Its uid and its group's gid one id of the project users' range, which no container of the
  # door's runs as, given once (the deploy user's record): a user made later never takes the
  # uid of a container already running, nor of what a removed user left on the host.
  case $id in
    '' | *[!0-9]*)
      ` + echoLine(report.ErrorLevel, "no id given for $user, which a user made here takes") + `
      exit 1 ;;
  esac
  # A group of its name a cut add left (or an admin's userdel on a host that keeps a user's
  # group) is taken when it is that id's with no member (addProjectUser gives its gid then),
  # else refused: a group of another's would be handed to the door.
  if g=$(getent group "$user"); then
    if [ "$(printf '%s\n' "$g" | cut -d: -f3)" != "$id" ] || [ -n "$(printf '%s\n' "$g" | cut -d: -f4)" ]; then
      ` + echoLine(report.ErrorLevel, "a group $user is there already, and no project user's left: a project user's group is one --project-users add made") + `
      exit 1
    fi
  else
    groupadd -g "$id" "$user"
  fi
  useradd -K SUB_UID_COUNT=0 -K SUB_GID_COUNT=0 -u "$id" -g "$id" --create-home --shell ` + DoorShell + ` --groups "$group" "$user"
  usermod -p '*' "$user"
  made=1
fi
# No subordinate ids: with newuidmap on the host, a user namespace mapping them takes a process
# of the user's out of its groups, and so past the firewall, which goes by its group.
uid=$(id -u "$user")
for f in /etc/subuid /etc/subgid; do
  [ ! -f "$f" ] || sed -i -e "/^$user:/d" -e "/^$uid:/d" "$f"
done
id -nG "$user" | tr ' ' '\n' | grep -qx "$group" || usermod -aG "$group" "$user"
` + doorSSHDTakes(deploy) + `# No cron or at job of the project user's: it runs with no session, so a leaked key's job
# would outlive the key's removal. A cron.allow the admin keeps does not list it anyway.
for f in /etc/cron.deny /etc/at.deny; do
  grep -qxF "$user" "$f" 2>/dev/null || printf '%s\n' "$user" >>"$f"
done
# Nor a user manager of its own lingering with no session, for the same reason, nor one at all:
# pam_systemd starts it at every login, and it runs the units of the home, the user's to write.
rm -f "/var/lib/systemd/linger/$user"
mkdir -p /etc/systemd/system
ln -sfn /dev/null "/etc/systemd/system/user@$uid.service"
# Its login shell reads nothing of the home (DoorShell, devopsy's), a user made before included.
[ "$(getent passwd "$user" | cut -d: -f7)" = ` + DoorShell + ` ] || usermod -s ` + DoorShell + ` "$user"
home=$(getent passwd "$user" | cut -d: -f6)
chmod 750 "$home"
[ -z "$tree" ] || [ -e "$tree" ] || install -d -m 750 -o "$user" -g "$user" "$tree"
# The project user's own releases root, so its devopsy releases into that tree: written as
# that user, whose home it is, and only when the user is new.
if [ -n "$made" ] && [ -n "$root" ]; then
  runuser -u "$user" -- sh -c 'mkdir -p "$HOME/.config/devopsy" && printf "releases:\n  root: %s\n" "$1" >"$HOME/.config/devopsy/config.yaml"' sh "$root"
fi
`
}

// DestroyAgain is kind (report.Fix or report.Hint) offering project's --project-users remove
// --destroy under text by server, the address a server's command takes (Session.Server,
// ServerRef on the operator's machine), or words alone when there is none: the one way every
// line that names a project user's destroy offers it.
func DestroyAgain(kind func(string, ...string) report.Remedy, server, project, text, words string) report.Remedy {
	if server == "" || !ValidName(project) {
		return kind(words)
	}
	return kind(text, "devopsy @"+server+" --project-users remove "+project+" --destroy")
}

// DestroyAgainFix is the fix of a refusal over project's destroy that did not complete: run it
// again, which completes it, then what then says ("" for nothing more).
func DestroyAgainFix(server, project, then string) report.Remedy {
	return DestroyAgain(report.Fix, server, project, "run its destroy again, which completes it"+then+":", "run its destroy again (--project-users remove with --destroy), which completes it"+then)
}

// DoorUserDeleteScript is a --project-users remove --destroy's host step, as root on the host
// through the util image (chroot into /host), once nothing is left under the project's names:
// the user's user manager's mask (DoorHostScript's), the user itself with its home (userdel
// -r, only while it is there and a project user, for a rerun, what it says shown only when it
// fails), the group of its name it left,
// then the tree its entry names
// and the home by the path the destroy's mark kept, should userdel have been cut after it
// dropped the user and before the home went. Its arguments: the user, its uid, the tree ("" for
// none: the home's <home>/<project>, which userdel takes) and the home ("" for none known). A
// tree or a home is removed only when it is a directory, never through a link, and rm -rf
// follows none inside it.
var DoorUserDeleteScript = `set -eu
user=$1 uid=$2 tree=$3 home=$4
unit=/etc/systemd/system/user@$uid.service
if [ -n "$uid" ] && [ -L "$unit" ] && [ "$(readlink "$unit")" = /dev/null ]; then rm -f "$unit"; fi
if id -u "$user" >/dev/null 2>&1; then
  if ! id -nG "$user" | tr ' ' '\n' | grep -qx ` + DoorGroup + `; then
    ` + echoLine(report.ErrorLevel, "$user is no project user, not in "+DoorGroup+": left as it is") + `
    exit 1
  fi
  # userdel says things that are no failure (a mail spool not found): its words show only
  # when it fails, with its exit.
  if said=$(userdel -r "$user" 2>&1 >/dev/null); then :; else
    code=$?
    printf '%s\n' "$said" >&2
    exit "$code"
  fi
fi
# The user's group, should userdel have left it (a host that keeps a user's group, a cut after
# the user went): only when it is provably the project user's left, in the project users' range
# with no member, since an add takes it back only then.
if g=$(getent group "$user"); then
  gid=$(printf '%s\n' "$g" | cut -d: -f3)
  if [ -z "$(printf '%s\n' "$g" | cut -d: -f4)" ] && [ "$gid" -ge ` + strconv.Itoa(door.ProjectIDMin) + ` ] 2>/dev/null && [ "$gid" -le ` + strconv.Itoa(door.ProjectIDMax) + ` ]; then
    groupdel "$user"
  else
    ` + echoLine(report.WarnLevel, "a group $user is there, with members or out of the project users' range: left as it is") + `
  fi
fi
gone() {
  if [ -L "$1" ]; then
    ` + echoLine(report.ErrorLevel, "$1 is a link, left: a directory is what devopsy made there") + `
    exit 1
  fi
  [ ! -d "$1" ] || rm -rf -- "$1"
  if [ -e "$1" ]; then
    ` + echoLine(report.ErrorLevel, "$1 is there, and no directory: left") + `
    exit 1
  fi
}
[ -z "$tree" ] || gone "$tree"
[ -z "$home" ] || gone "$home"
`
