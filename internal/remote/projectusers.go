package remote

import (
	"crypto/sha256"
	"encoding/hex"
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

// DoorRebootMarker says sshd has not taken the door's drop-in yet: /run is emptied at boot,
// so it goes by itself with the reboot that takes it.
const DoorRebootMarker = "/run/devopsy-door-reboot"

// DoorSSHDropIn, DoorKeysCommand and DoorSudoers are what devopsy puts on a host for its
// project users, all of them devopsy's own interface: written by --project-users add.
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
	s := "# Written by devopsy (devopsy @<server> --project-users add): a project user's keys are\n" +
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
	return "#!/bin/sh\n# Written by devopsy (devopsy @<server> --project-users add): sshd's\n" +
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
	return "# Written by devopsy (devopsy @<server> --project-users add): the door's rules.\n" +
		"Cmnd_Alias DEVOPSY_DOOR = " + devopsy + " --door *\n" +
		"Defaults!DEVOPSY_DOOR env_reset, !env_keep, env_keep = \"" + strings.Join(doorKept, " ") + "\", !setenv, !use_pty\n" +
		"%" + DoorGroup + " ALL=(" + deploy + " : " + DoorRunGroup + ") NOPASSWD: DEVOPSY_DOOR\n" +
		"Cmnd_Alias DEVOPSY_DOOR_READ = " + devopsy + " --door-read *\n" +
		"Defaults!DEVOPSY_DOOR_READ env_reset, !env_keep, !setenv\n" +
		deploy + " ALL=(%" + DoorGroup + ") NOPASSWD: DEVOPSY_DOOR_READ\n"
}

// DoorPiece is one of what --project-users add puts on the host for the door (DoorHostScript):
// a file with its text, or a link with the path it names.
type DoorPiece struct{ Path, Text, Link string }

// DoorPieces are the door's host pieces as this devopsy writes them, the one list --server-info
// compares the host's with (DoorPiecesStale): a server upgraded keeps what an older add wrote
// until an add writes them again.
func DoorPieces(deploy, devopsy string) []DoorPiece {
	return []DoorPiece{
		{Path: DoorSudoers, Text: doorSudoers(deploy, devopsy)},
		{Path: DoorKeysCommand, Text: doorKeysCommand(devopsy)},
		{Path: DoorSSHDropIn, Text: doorDropIn(deploy)},
		{Path: DoorDockerLink, Link: devopsy},
		{Path: DoorShell, Link: devopsy},
	}
}

// DoorPiecesRead prints, as root on the host, one line per argument, in their order: an
// argument l:<path> a link's "link <what it names>", f:<path> a file's "file <its sha256>"
// (through a link, as put leaves one with the same text), and "none" for neither. Only the
// sudo rule needs root (0440), the others read the same way.
const DoorPiecesRead = `for a in "$@"; do
  p=${a#?:}
  case $a in
    l:*) if [ -L "$p" ]; then printf 'link %s\n' "$(readlink "$p")"; else echo none; fi ;;
    *) if [ -f "$p" ]; then printf 'file %s\n' "$(sha256sum <"$p" | cut -d' ' -f1)"; else echo none; fi ;;
  esac
done
`

// DoorPiecesArgs are DoorPiecesRead's arguments for pieces.
func DoorPiecesArgs(pieces []DoorPiece) []string {
	args := make([]string, len(pieces))
	for i, p := range pieces {
		kind := "f:"
		if p.Link != "" {
			kind = "l:"
		}
		args[i] = kind + p.Path
	}
	return args
}

// DoorPiecesStale are the paths of pieces the host has otherwise than they are, missing ones
// included, from DoorPiecesRead's output for them; an error when the output is not one line
// per piece.
func DoorPiecesStale(pieces []DoorPiece, read string) ([]string, error) {
	lines := strings.Split(strings.TrimSuffix(read, "\n"), "\n")
	if len(lines) != len(pieces) {
		return nil, fmt.Errorf("the read of the door's pieces gave %d lines for %d pieces", len(lines), len(pieces))
	}
	var stale []string
	for i, p := range pieces {
		want := "link " + p.Link
		if p.Link == "" {
			sum := sha256.Sum256([]byte(p.Text))
			want = "file " + hex.EncodeToString(sum[:])
		}
		if lines[i] != want {
			stale = append(stale, p.Path)
		}
	}
	return stale, nil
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
  case $2 in
    keep:*) if [ -e "$pf" ]; then cp -p "$pf" "$tmp"; else chmod "${2#keep:}" "$tmp"; fi ;;
    *) chmod "$2" "$tmp" ;;
  esac || { rm -f "$tmp"; ` + failLine("$1 could not be written") + `; exit ` + strconv.Itoa(RootPutUnwritten) + `; }
  printf '%s' "$4" >"$tmp" || { rm -f "$tmp"; ` + failLine("$1 could not be written") + `; exit ` + strconv.Itoa(RootPutUnwritten) + `; }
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
// piece_link <target> <link>, a link to target: each written only when missing or different,
// and one that was there before said on stdout as "updated <path>" (DoorUpdatedPrefix), for add
// to tell what an older devopsy wrote and this one changed.
var doorPieceSh = `piece() {
  pw=
  if [ -e "$1" ] || [ -L "$1" ]; then pw=1; fi
  put "$@" || return 1
  [ -z "$pw" ] || echo "` + DoorUpdatedPrefix + `$1"
}
piece_link() {
  [ "$(readlink "$2" 2>/dev/null || :)" != "$1" ] || return 0
  pw=
  if [ -e "$2" ] || [ -L "$2" ]; then pw=1; fi
  ln -sfn "$1" "$2"
  [ -z "$pw" ] || echo "` + DoorUpdatedPrefix + `$2"
}
`

// DoorUpdatedPrefix starts DoorHostScript's line for a piece it wrote again (doorPieceSh), and
// DoorRebootLine is its line when sshd takes the door at the next reboot.
const (
	DoorUpdatedPrefix = "updated "
	DoorRebootLine    = "reboot"
)

// RebootRequired is the system's restart flag, which unattended-upgrades takes at its reboot
// time (devopsy-server's DEVOPSY_AUTO_REBOOT_TIME), its .pkgs naming what asked for it.
const RebootRequired = "/run/reboot-required"

// hostRestartFlag is restart_flag <marker> [<content>]: the marker of what waits for a
// restart, empty or holding content, and the system's restart flag raised with devopsy in its
// .pkgs, once. Its paths are under $host_root, unset on the host itself.
var hostRestartFlag = `restart_flag() {
  if [ $# -gt 1 ]; then printf '%s\n' "$2" >"${host_root:-}$1"; else touch "${host_root:-}$1"; fi
  touch "${host_root:-}` + RebootRequired + `"
  grep -qx devopsy "${host_root:-}` + RebootRequired + `.pkgs" 2>/dev/null || echo devopsy >>"${host_root:-}` + RebootRequired + `.pkgs"
}
`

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

// DoorHostScript is what --project-users add does as root on the host, through the util
// image (chroot into /host): the door's pieces when missing or different, each checked before
// it lands (visudo, sshd -t), then the user, its home and its tree. Its arguments: the user,
// the tree to make ("" for the home's default), the release root the project user's own
// config names ("" for none), and the id a user made here takes, uid and gid ("" when the user
// is there). The deploy user and root are never in the
// group: sshd would then ignore their own keys. A drop-in written says DoorRebootLine on
// stdout, and a piece written again DoorUpdatedPrefix and its path (doorPieceSh).
func DoorHostScript(deploy, devopsy string) string {
	return `set -eu
umask 022
user=$1 tree=$2 root=$3 id=$4
group=` + DoorGroup + `
` + hostGroup + `for u in root ` + Quote(deploy) + `; do
  if id -nG "$u" | tr ' ' '\n' | grep -qx "$group"; then
    ` + echoLine(report.ErrorLevel, "$u is in $group, and sshd would ignore its own keys for devopsy's", report.Fix("take it out first:", "gpasswd -d $u $group")) + `
    exit 1
  fi
done
(set -- "$user" "$tree"
` + doorUserCheck + doorTreeCheck + `)
` + hostPut + hostRestartFlag + doorPieceSh + `# A project user's docker is devopsy, which asks the door; the deploy user's goes through it to
# Docker. A real docker there would put the project users on the socket.
if [ ! -L ` + DoorDockerLink + ` ] && [ -e ` + DoorDockerLink + ` ]; then
  ` + echoLine(report.ErrorLevel, DoorDockerLink+" is a real docker: project users would reach the socket through it") + `
  exit 1
fi
piece_link ` + Quote(devopsy) + ` ` + DoorDockerLink + `
mkdir -p ` + path.Dir(DoorKeysCommand) + ` ` + path.Dir(DoorSSHDropIn) + `
piece ` + DoorSudoers + ` 440 'visudo -cqf "$1"' ` + Quote(doorSudoers(deploy, devopsy)) + ` || :
piece ` + DoorKeysCommand + ` 755 'sh -n "$1"' ` + Quote(doorKeysCommand(devopsy)) + ` || :
# A project user's login shell is devopsy too (its runDoorShell): static, nothing a login's
# environment names (LD_PRELOAD from a home's ~/.pam_environment) loads into it, and it hands
# /bin/sh an environment of its own.
piece_link ` + Quote(devopsy) + ` ` + DoorShell + `
old=$(cat ` + DoorSSHDropIn + ` 2>/dev/null || :)
if piece ` + DoorSSHDropIn + ` 644 true ` + Quote(doorDropIn(deploy)) + `; then
  if ! sshd -t; then
    if [ -n "$old" ]; then printf '%s\n' "$old" >` + DoorSSHDropIn + `; else rm -f ` + DoorSSHDropIn + `; fi
    ` + echoLine(report.ErrorLevel, "sshd refused "+DoorSSHDropIn+": put back as it was") + `
    exit 1
  fi
  restart_flag ` + DoorRebootMarker + `
  echo ` + DoorRebootLine + `
fi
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
