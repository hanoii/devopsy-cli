package remote

import (
	"fmt"
	"maps"
	"path"
	"slices"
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
	return "set -eu\n" + serverPrelude(t, "--project-users") + askedAsProjectUser + devopsyCall("", append([]string{ProjectUsersFlag}, args...), true) + "\n"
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
		deploy + " ALL=(%" + DoorGroup + ") NOPASSWD: DEVOPSY_DOOR_READ\n" +
		"Cmnd_Alias DEVOPSY_DOOR_HOLD = " + devopsy + " --door-hold *\n" +
		"Defaults!DEVOPSY_DOOR_HOLD env_reset, !env_keep, !setenv\n" +
		deploy + " ALL=(%" + DoorGroup + ") NOPASSWD: DEVOPSY_DOOR_HOLD\n"
}

// DoorPiece is one of what --project-users setup puts on the host for the door
// (DoorPiecesScript): a group, a file with its text, or a link with the path it names.
type DoorPiece struct {
	Path, Text, Link, Group string
	// Mode is a file's mode, as put sets it and the read compares it, and Check what put runs on
	// it before it lands ($1 its temporary file).
	Mode, Check string
}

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
		{Path: DoorSudoers, Text: doorSudoers(deploy, devopsy), Mode: "440", Check: `visudo -cqf "$1"`},
		{Path: DoorKeysCommand, Text: doorKeysCommand(devopsy), Mode: "755", Check: `sh -n "$1"`},
		// sshd checks it with the rest of its config once it lands (DoorPiecesScript).
		{Path: DoorSSHDropIn, Text: doorDropIn(deploy), Mode: "644", Check: "true"},
		// A project user's docker is devopsy, which asks the door; the deploy user's goes through
		// it to Docker.
		{Path: DoorDockerLink, Link: devopsy},
		// A project user's login shell is devopsy too (its runDoorShell): static, nothing a
		// login's environment names (LD_PRELOAD from a home's ~/.pam_environment) loads into it,
		// and it hands /bin/sh an environment of its own.
		{Path: DoorShell, Link: devopsy},
	}
}

// DoorPiecesRead prints, as root on the host, one line per piece after its first argument, the
// host root ("" on the host itself), in their order (DoorPiecesArgs): for g:<name> "group" for
// a group the host has, by getent as groupadd's caller judges it (a group a directory serves
// included), else by the group file; for l:<path> a link's "link <what it names>"; for f:<path>
// followed by the text devopsy writes there and its mode "same" for a file with that text and
// mode (through a link, as put leaves one with the same text), "mode" for one in another mode
// (no link, which put replaces) and "file" for one with another text; "other" for something else there (a file where a link
// goes, a directory), and "none" for nothing. A text is compared by cmp, as put does, which
// every server has, where a hash's tool may be missing. Then sshd's line (sshdState), and the
// drop-in's line: its check (dropInTakes) when the second argument is "check", else
// DoorDropInUnasked.
var DoorPiecesRead = modeIs + sshdDump + sshdSaid + dropInTakes + `host_root=$1 check=$2; shift 2
drop_t=
while [ $# -gt 0 ]; do
  a=$1; shift
  p=${a#?:}
  case $a in
    g:*) if getent group "$p" >/dev/null 2>&1 || cut -d: -f1 "$host_root/etc/group" 2>/dev/null | grep -qxF "$p"; then echo group; else echo none; fi ;;
    l:*) if [ -L "$host_root$p" ]; then printf 'link %s\n' "$(readlink "$host_root$p")"
      elif [ -e "$host_root$p" ]; then echo other; else echo none; fi ;;
    *) t=$1 m=$2; shift 2
      if [ -f "$host_root$p" ]; then
        if ! printf '%s' "$t" | cmp -s - "$host_root$p"; then st=file
        elif mode_is "$host_root$p" "$m"; then st=same
        elif [ -L "$host_root$p" ]; then st=file
        else st=mode; fi
      elif [ -e "$host_root$p" ] || [ -L "$host_root$p" ]; then st=other; else st=none; fi
      [ "$p" != ` + DoorSSHDropIn + ` ] || drop_t=$t
      echo "$st" ;;
  esac
done
` + sshdPidFile + `if [ -n "$refused" ]; then
  printf '%s %s\n' ` + Quote(DoorSSHDRefused) + ` "$refused"
elif [ -z "$spf" ]; then
  echo ` + DoorSSHDNone + `
elif behind; then
  echo ` + DoorSSHDBehind + `
else
  echo ` + DoorSSHDRead + `
fi
if [ "$check" != check ]; then echo ` + Quote(DoorDropInUnasked) + `
else
  drop_in_takes "$drop_t" && dt=0 || dt=$?
  case $dt in
    0) echo ` + Quote(DoorDropInTakes) + ` ;;
    1) printf '%s %s\n' ` + Quote(DoorDropInRefused) + ` "$said" ;;
    3) printf '%s %s\n' ` + Quote(DoorDropInConfigRefused) + ` "$said" ;;
    4) echo ` + Quote(DoorDropInSame) + ` ;;
    *) printf '%s %s\n' ` + Quote(DoorDropInUnchecked) + ` "$said" ;;
  esac
fi
`

// sshdPidFile reads sshd's config as sshd -T resolves it (sshd_dump), under $host_root:
// $refused what sshd said when it refuses it (sshd_said), "" when it does not, the host has no
// sshd, or it has no privilege separation directory yet; $spf the pid file of
// the sshd that listens and $spid its pid, $spf "" when it names none, there is none, or its
// pid runs no more (no listener: a socket's sshd not started yet, an sshd stopped); and
// behind, which says whether the door's drop-in is newer than that file: sshd writes it at
// each start and reload, so such a drop-in is one the live sshd has not read, which sshd -T,
// reading the files, cannot tell. A mode changed alone changes no modification time.
var sshdPidFile = `spf= spid= refused=
if command -v sshd >/dev/null 2>&1; then
  if cfg=$(sshd_dump); then
    spf=$(printf '%s\n' "$cfg" | sed -n 's/^pidfile //p')
  else
    case $cfg in
      # OpenSSH refuses with no privilege separation directory, which a socket's sshd not
      # started yet has not made: no sshd listens, and its start makes it.
      *'Missing privilege separation directory'*) ;;
      *) refused=$(printf '%s\n' "$cfg" | sshd_said) ;;
    esac
  fi
fi
case $spf in /*) [ -e "$host_root$spf" ] || spf= ;; *) spf= ;; esac
if [ -n "$spf" ]; then
  spid=$(head -n 1 "$host_root$spf" 2>/dev/null || :)
  case $spid in '' | *[!0-9]*) spf= ;; *) [ -d "$host_root/proc/$spid" ] || spf= ;; esac
fi
behind() { [ -n "$(find "$host_root"` + SSHDConfig + ` "$host_root"` + path.Dir(DoorSSHDropIn) + ` -newer "$host_root$spf" 2>/dev/null)" ]; }
# unread: sshd has not read its config, a drop-in this run wrote whatever the times say.
unread() { [ -n "$spf" ] && { [ -n "${wrote:-}" ] || behind; }; }
`

// modeIs is mode_is <path> <mode>: whether the file at path, through a link, has exactly mode,
// the one judgment of a piece's mode for the read (DoorPiecesRead) and put.
const modeIs = `mode_is() { [ -n "$(find -L "$1" -prune -perm "$2" 2>/dev/null)" ]; }
`

// sshdDump defines sshd_dump, sshd -T with its arguments, each keyword in lowercase whatever
// OpenSSH prints (from 10.4 on it keeps their capitals), values as they are; on a refusal what
// sshd said, and its failure.
const sshdDump = `sshd_dump() {
  _sd=$(sshd -T "$@" 2>&1) || { printf '%s\n' "$_sd"; return 1; }
  printf '%s\n' "$_sd" | awk '{ k = $1; sub(/^[^ ]*/, ""); print tolower(k) $0 }'
}
`

// sshdSaid defines sshd_said, what sshd said, on its stdin, as one line: its last five lines
// joined with "; ", each line's carriage return dropped (OpenSSH ends each line it logs to
// stderr with one), "it said nothing" for none. sshd says its notices as it parses (an option
// it dropped, still in sshd_config) and what ends it last, so the end holds its refusal, never
// one line by its place. And sshd_check, sshd -t: on a refusal $said is what it said.
const sshdSaid = `sshd_said() {
  _ss=$(tr -d '\r' | sed '/^$/d' | tail -n 5 | awk 'NR > 1 { printf "; " } { printf "%s", $0 }')
  printf '%s\n' "${_ss:-it said nothing}"
}
sshd_check() {
  _sc=$(sshd -t 2>&1) && return 0
  said=$(printf '%s\n' "$_sc" | sshd_said)
  return 1
}
`

// dropInTakes defines drop_in_takes <text>: whether sshd takes its config with text as
// devopsy's drop-in, the one judgment of it for the read (DoorPiecesRead) and the pieces' run
// (DoorPiecesScript). It checks by sshd -t in a mount namespace of the run's own (unshare -m, the
// run's SYS_ADMIN, dropInCheck), on a copy of the directory the drop-in lands in, so the host's
// files never change, and the copy goes with the namespace whatever ends the run, a kill
// included. It returns 0 when sshd takes it; 1 when it refuses it and takes the host's config as
// it is, so devopsy's drop-in is what it refuses; 3 when it refuses either; each $said what sshd
// said with the drop-in; 2 when the check could not run, $said why; 4 when nothing is to check:
// no sshd, or the drop-in's text already there, which is all sshd reads of it.
var dropInTakes = `drop_in_takes() {
  command -v sshd >/dev/null 2>&1 || return 4
  [ -z "$1" ] && return 4
  if [ -f "$host_root"` + DoorSSHDropIn + ` ] && printf '%s' "$1" | cmp -s - "$host_root"` + DoorSSHDropIn + `; then
    return 4
  fi
  _dt=$(unshare -m sh -c ` + Quote(dropInCheck) + ` sh "$host_root" "$1" 2>&1) && _ds=0 || _ds=$?
  if printf '%s\n' "$_dt" | grep -qx ` + dropInChecking + `; then
    said=$(printf '%s\n' "$_dt" | awk 'f; $0 == "` + dropInChecking + `" { f = 1 }' | sshd_said)
    case $_ds in
      0) return 0 ;;
      1) return 1 ;;
      4) return 3 ;;
    esac
  fi
  said=$(printf '%s\n' "$_dt" | sshd_said)
  return 2
}
`

// dropInChecking is the line dropInCheck prints once its copy is in place, right before what
// sshd said with it: what follows is sshd's.
const dropInChecking = "devopsy-drop-in-check"

// dropInCheck is drop_in_takes's script in its mount namespace, its arguments the host root and
// the drop-in's text. sshd checks the host's config as it is first. Where it says its privilege
// separation directory is missing (a socket's sshd not started yet), a tmpfs over that
// directory's parent gives it one, and it checks again. Then the directory the drop-in lands
// in, as the host resolves it (a link on the way followed, the drop-in's own directory or, with
// none, /etc/ssh), is copied to a tmpfs, the drop-in written in the copy, the copy bound over
// it, and sshd checks once more: nothing is written but into what the check made, whatever is
// a link. A host with no /etc/ssh (an sshd built to read its config elsewhere) is checked as it
// is, since the drop-in there changes nothing sshd reads. Once it printed what sshd said with
// the drop-in it exits 0 when sshd took the config with it, 1 when it took it only without, 4
// when it took neither; before, any failure means the check could not run. Every mount is
// -n, so a util-linux mount writes nothing of it on the host (/run/mount).
var dropInCheck = `set -e
r=$1
o=$(sshd -t 2>&1) && hs=0 || hs=$?
p=$(printf '%s\n' "$o" | tr -d '\r' | sed -n 's/.*Missing privilege separation directory: *//p' | head -n 1)
if [ -n "$p" ] && [ ! -e "$r$p" ]; then
  mount -n -t tmpfs devopsy-run "$r${p%/*}"
  mkdir -p -m 755 "$r$p"
  o=$(sshd -t 2>&1) && hs=0 || hs=$?
fi
if [ -d "$r` + DoorSSHDropIn + `" ]; then
  echo "` + DoorSSHDropIn + ` is a directory"
  exit 3
fi
if [ -d "$r/etc/ssh" ]; then
  e=` + path.Dir(DoorSSHDropIn) + `
  [ -d "$r$e" ] || e=/etc/ssh
  t=$(cd -P "$r$e" && pwd -P)
  mount -n -t tmpfs devopsy-drop-in "$r/tmp"
  c=$r/tmp/devopsy-ssh
  cp -a "$t" "$c"
  d=` + DoorSSHDropIn + `
  d=$c${d#"$e"}
  mkdir -p "${d%/*}"
  rm -f "$d"
  printf '%s' "$2" >"$d"
  chmod 644 "$d"
  mount -n --bind "$c" "$t"
fi
w=$(sshd -t 2>&1) && ws=0 || ws=$?
echo ` + dropInChecking + `
printf '%s\n' "$w"
[ "$ws" -ne 0 ] || exit 0
[ "$hs" -ne 0 ] || exit 1
exit 4
`

// DoorDropInTakes, DoorDropInRefused, DoorDropInConfigRefused, DoorDropInUnchecked,
// DoorDropInSame and DoorDropInUnasked are DoorPiecesRead's line of the drop-in's check
// (dropInTakes): sshd takes its config with devopsy's drop-in; refuses it with the drop-in only
// (followed by what it said), or without it too (the same); the check could not run (followed by
// why); nothing was to check; or the check was not asked.
const (
	DoorDropInTakes         = "drop-in takes"
	DoorDropInRefused       = "drop-in refused"
	DoorDropInConfigRefused = "drop-in config-refused"
	DoorDropInUnchecked     = "drop-in unchecked"
	DoorDropInSame          = "drop-in same"
	DoorDropInUnasked       = "drop-in unasked"
)

// DropInRefusesMsg says sshd refuses its config with devopsy's drop-in, said what it said.
func DropInRefusesMsg(said string) string {
	return "sshd refuses its config with devopsy's drop-in: " + said
}

// DropInUncheckedMsg says devopsy could not check its drop-in with sshd, said why.
func DropInUncheckedMsg(why string) string {
	return "devopsy could not check its drop-in with sshd: " + why
}

// SSHDConfig is sshd's main config file; behind judges it and sshd_config.d, the directory's
// own time included, which a file removed changes: sshd takes the drop-in only as the rest of
// its config has it (an Include of the directory, no Match ahead of it), which add's fixes edit.
const SSHDConfig = "/etc/ssh/sshd_config"

// SSHDBeside is where a root run puts its files beside sshd's config, never in sshd_config.d,
// whose time behind reads: put's temporary file for the drop-in.
const SSHDBeside = "/etc/ssh/.devopsy-drop-in"

// SSHDBehindMsg says the live sshd has not read its config since it last changed.
const SSHDBehindMsg = "sshd has not read its config since it last changed"

// DoorSSHDBehind, DoorSSHDRead and DoorSSHDNone are DoorPiecesRead's last line: the live sshd
// has not read its config since it last changed (sshd_config, sshd_config.d), it has, or no sshd listens (it reads
// the drop-in at its start); DoorSSHDRefused, followed by what sshd said, when sshd refuses its
// config, which its next reload or start would end on.
const (
	DoorSSHDBehind  = "sshd behind"
	DoorSSHDRead    = "sshd read"
	DoorSSHDNone    = "sshd none"
	DoorSSHDRefused = "sshd refused"
)

// DoorPiecesArgs are DoorPiecesRead's arguments for pieces, on the host whose root is
// hostRoot ("" on the host itself), with the drop-in's check when check is set.
func DoorPiecesArgs(hostRoot string, check bool, pieces []DoorPiece) []string {
	args := []string{hostRoot, ""}
	if check {
		args[1] = "check"
	}
	for _, p := range pieces {
		switch {
		case p.Group != "":
			args = append(args, "g:"+p.Group)
		case p.Link != "":
			args = append(args, "l:"+p.Path)
		default:
			args = append(args, "f:"+p.Path, p.Text, p.Mode)
		}
	}
	return args
}

// DoorHost is what DoorPiecesRead found: the pieces the host has otherwise than devopsy writes
// them, SSHDListens when an sshd listens, SSHDBehind when it has not read its config since it
// last changed, and SSHDRefuses what sshd said when it refuses its config.
type DoorHost struct {
	Stale       []StalePiece
	SSHDListens bool
	SSHDBehind  bool
	SSHDRefuses string
	// DropInTakes: sshd takes its config with devopsy's drop-in, whose text differs on the host;
	// DropInRefuses what sshd said refusing it, DropInAtFault when it takes the host's config as
	// it is, so devopsy's drop-in is what it refuses; DropInUnchecked why the check could not run.
	DropInTakes     bool
	DropInRefuses   string
	DropInAtFault   bool
	DropInUnchecked string
}

// StalePiece is a piece the host has otherwise than devopsy writes it, Missing when it has none,
// ModeOnly when it has its text in another mode, which put sets back with no new text.
type StalePiece struct {
	DoorPiece
	Missing, ModeOnly bool
}

// DoorPiecesStale is what the host has of pieces, from DoorPiecesRead's output for them: those
// it has otherwise than they are, missing ones included, whether sshd read the drop-in, and
// whether it takes devopsy's; an error when the output is not one line per piece, sshd's and the
// drop-in's check.
func DoorPiecesStale(pieces []DoorPiece, read string) (DoorHost, error) {
	lines := strings.Split(strings.TrimSuffix(read, "\n"), "\n")
	sshd, drop := "", ""
	if len(lines) == len(pieces)+2 {
		sshd, drop = lines[len(pieces)], lines[len(pieces)+1]
	}
	var h DoorHost
	switch {
	case drop == DoorDropInTakes:
		h.DropInTakes = true
	case strings.HasPrefix(drop, DoorDropInRefused+" "):
		h.DropInRefuses, h.DropInAtFault = strings.TrimPrefix(drop, DoorDropInRefused+" "), true
	case strings.HasPrefix(drop, DoorDropInConfigRefused+" "):
		h.DropInRefuses = strings.TrimPrefix(drop, DoorDropInConfigRefused+" ")
	case strings.HasPrefix(drop, DoorDropInUnchecked+" "):
		h.DropInUnchecked = strings.TrimPrefix(drop, DoorDropInUnchecked+" ")
	case drop != DoorDropInSame && drop != DoorDropInUnasked:
		return DoorHost{}, fmt.Errorf("the read of the door's pieces gave %d lines for %d pieces, sshd's and the drop-in's check", len(lines), len(pieces))
	}
	refuses, refused := strings.CutPrefix(sshd, DoorSSHDRefused+" ")
	if !refused {
		refuses = ""
	}
	if !refused && sshd != DoorSSHDBehind && sshd != DoorSSHDRead && sshd != DoorSSHDNone {
		return DoorHost{}, fmt.Errorf("the read of the door's pieces gave %d lines for %d pieces, sshd's and the drop-in's check", len(lines), len(pieces))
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
			stale = append(stale, StalePiece{DoorPiece: p, Missing: lines[i] == "none", ModeOnly: lines[i] == "mode"})
		}
	}
	h.Stale, h.SSHDListens, h.SSHDBehind, h.SSHDRefuses = stale, sshd == DoorSSHDBehind || sshd == DoorSSHDRead, sshd == DoorSSHDBehind, refuses
	return h, nil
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

// doorGroups makes the door's groups where getent finds none, each said as DoorSetupGroup when
// say: a groupadd that fails ends the run, so it stands alone, never in an and-or list, where
// set -e ignores it.
func doorGroups(say bool) string {
	s := "for g in " + DoorGroup + " " + DoorRunGroup + "; do\n  if getent group \"$g\" >/dev/null; then continue; fi\n  groupadd --system \"$g\"\n"
	if say {
		s += "  echo \"" + DoorSetupGroup + " $g\"\n"
	}
	return s + "done\n"
}

// The refusals of the door's pieces, as the setup's facts and its root run say them: root or
// the deploy user in the project users' group, whose own keys sshd would then ignore for
// devopsy's, and a real docker where the door's goes, which would put project users on the
// socket.
const (
	DoorInGroupFix    = "take it out first, as root:"
	DoorRealDockerMsg = DoorDockerLink + " is a real docker: project users would reach the socket through it"
	DoorRealDockerFix = "move it to another directory in PATH, since devopsy puts its own docker there"
)

// DoorInGroupMsg is the refusal of user in the project users' group, DoorInGroupCommand its fix.
func DoorInGroupMsg(user string) string {
	return user + " is in " + DoorGroup + ", and sshd would ignore its own keys for devopsy's"
}

// DoorInGroupCommand takes user out of the project users' group.
func DoorInGroupCommand(user string) string { return "gpasswd -d " + user + " " + DoorGroup }

// hostPut is put <file> <mode> <check> <content> [<temp>]: content into file when it differs,
// written first to a temporary file beside it, or starting with temp (on its filesystem, where
// a file beside it would be read: /etc/logrotate.d/), checked before it lands, succeeding only then (a check that refuses ends the run with RootPutRefused,
// a write that fails with RootPutUnwritten); when the text is the same it fails, its mode set
// back first when only that differs and the file is no link, which no caller reads as a new
// text (a reboot, a reload). A link to the same text in the same mode (modeIs) stays as it is;
// to another text or mode, any mode but keep: puts a file of devopsy's in its place, never
// changing the file it names, one devopsy may not own. A mode keep:<mode> keeps the file as its
// admin has it: a link stays, the file it names written; its own mode and owner, <mode>
// (root's) only for a file it makes. Never in a pipeline, whose subshell an exit would leave
// alone.
var hostPut = modeIs + hostPutFunc

// hostPutFunc is put itself, hostPut without the helper it calls.
var hostPutFunc = `put() {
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
  if cmp -s "$tmp" "$pf" 2>/dev/null && case $2 in keep:*) ;; *) [ ! -L "$pf" ] || mode_is "$pf" "$2" ;; esac; then
    rm -f "$tmp"
    # The same text in another mode (a loader that lost its exec bit) takes the mode back, the
    # text unchanged, reporting nothing new.
    case $2 in keep:*) ;; *) mode_is "$pf" "$2" || chmod "$2" "$pf" ;; esac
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
  pm=; [ -L "$host_root$pp" ] || mode_is "$host_root$pp" "$1" || pm=1
  if ! put "$host_root$pp" "$@"; then
    # The same text in another mode: put set the mode back, with no new text.
    [ -z "$pm" ] || [ ! -e "$host_root$pp" ] || echo "` + DoorPieceMode + ` $pp $1"
    return 1
  fi
  echo "` + SetupPut + ` $pp"
}
piece_link() {
  [ "$(readlink "$host_root$2" 2>/dev/null || :)" != "$1" ] || return 0
  ln -sfn "$1" "$host_root$2"
  echo "` + SetupPut + ` $2"
}
`

// DoorPieceMode is DoorPiecesScript's line for a piece whose mode alone it set back, with its
// path and mode.
const DoorPieceMode = "piece-mode"

// SSHDReloadByHand is the fix of an sshd devopsy cannot reload (no systemd, no service of its).
const SSHDReloadByHand = "reload it, as root, or reboot the server at a quiet time"

// DoorSSHDReloaded is DoorPiecesScript's line for sshd reloaded, with its unit, and
// DoorSSHDPending its line for a reload it could not do or confirm, said by the script itself.
const (
	DoorSSHDReloaded = "reloaded"
	DoorSSHDPending  = "pending"
)

// SSHDRefusesFix and SSHDRefusesCommand are the fix of a config sshd refuses, wherever devopsy
// says it.
const (
	SSHDRefusesFix     = "see what it refuses, as root:"
	SSHDRefusesCommand = "sshd -t"
)

// sshdRefusesLine is a root run's error of a config sshd refuses, msg its words, with its fix.
func sshdRefusesLine(msg string) string {
	return echoLine(report.ErrorLevel, msg, report.Fix(SSHDRefusesFix, SSHDRefusesCommand))
}

// SSHDRefusesMsg says sshd refuses its config, said what it said.
func SSHDRefusesMsg(said string) string { return "sshd refuses its config: " + said }

// sshdTake has the live sshd read the door's drop-in where it has not (sshdPidFile): a reload,
// through systemd, of the active service whose main process is the one in sshd's pid file and
// whose command is an sshd, so the distribution's own reload runs, whatever the service is
// named, and sshd's open connections stay; then a wait, said, of up to 10 seconds for sshd to
// write its pid file again, its own sign that it read its config, told by the file's time
// changing from what it was before the reload. sshd -t runs right before
// the reload, the one check before it on a distribution whose unit has none: sshd reloaded on
// a config it refuses exits, and no new login gets in. A config sshd refuses, a reload it
// could not do (no service found, systemd refusing it) or an sshd that did not come back it
// says as an error, exiting RootSaid, one it cannot confirm (sshd still running, its pid file
// not written again) as a warning, each printing DoorSSHDPending; a reload confirmed prints
// DoorSSHDReloaded and the unit. On a host whose init is not systemd it reloads nothing, said
// as a warning, its reload the admin's.
var sshdTake = sdFunc + sshdPidFile + `# pid_same: sshd's pid file has the time it had before the reload, kept on $mark, neither
# newer nor older: one dated ahead of the clock is newer than anything written now.
pid_same() {
  [ -z "$(find "$host_root$spf" -newer "$mark" 2>/dev/null)" ] && [ -z "$(find "$mark" -newer "$host_root$spf" 2>/dev/null)" ]
}
if [ -n "$refused" ]; then
  ` + sshdRefusesLine(SSHDRefusesMsg("$refused")+", so devopsy did not reload it") + `
  echo ` + DoorSSHDPending + `
  exit ` + strconv.Itoa(RootSaid) + `
fi
if unread && [ ! -d "$host_root/run/systemd/system" ]; then
  ` + echoLine(report.WarnLevel, SSHDBehindMsg+": devopsy reloads it only through systemd, which is not this host's init", report.Fix(SSHDReloadByHand)) + `
  echo ` + DoorSSHDPending + `
elif unread; then
  unit=
  if units=$(sd show --type=service --state=active -p Id -p MainPID '*' 2>/dev/null); then
    unit=$(printf '%s\n\n' "$units" | {
      id='' mp='' found=''
      while IFS= read -r l; do
        # Each pattern opens with its parenthesis: inside $(...), bash takes a bare one's
        # closing parenthesis for the substitution's end.
        case $l in
          (Id=*) id=${l#Id=} ;;
          (MainPID=*) mp=${l#MainPID=} ;;
          ('') [ "$mp" != "$spid" ] || found=$id; id='' mp='' ;;
        esac
      done
      printf '%s\n' "$found"
    })
    # A service whose main pid is the one in a pid file left behind, that pid another's now.
    case $(sd show -p ExecStart --value "$unit" 2>/dev/null) in *sshd*) ;; *) unit= ;; esac
  fi
  if [ -z "$unit" ]; then
    ` + echoLine(report.ErrorLevel, "sshd runs under no service devopsy found, so devopsy did not reload it: it reads its config at its next start", report.Fix(SSHDReloadByHand)) + `
    echo ` + DoorSSHDPending + `
    exit ` + strconv.Itoa(RootSaid) + `
  elif ! sshd_check; then
    ` + sshdRefusesLine(SSHDRefusesMsg("$said")+", so devopsy did not reload it ($unit)") + `
    echo ` + DoorSSHDPending + `
    exit ` + strconv.Itoa(RootSaid) + `
  elif ! { trap '[ -z "${mark:-}" ] || rm -f "$mark"' EXIT && trap 'exit 1' HUP INT TERM &&
    mark=$(mktemp "$host_root/run/devopsy-sshd-reload.XXXXXX") && touch -r "$host_root$spf" "$mark"; }; then
    ` + echoLine(report.ErrorLevel, "devopsy could not write the mark its reload of sshd is checked against in /run, so it did not reload it ($unit)", report.Fix(SSHDReloadByHand)) + `
    echo ` + DoorSSHDPending + `
    exit ` + strconv.Itoa(RootSaid) + `
  elif ! said=$(sd reload "$unit" 2>&1); then
    [ -z "$said" ] || printf '%s\n' "$said" >&2
    ` + echoLine(report.ErrorLevel, "systemd did not reload $unit, so "+SSHDBehindMsg, report.Fix("reload it, as root, once what systemd said is fixed:", "systemctl reload $unit")) + `
    echo ` + DoorSSHDPending + `
    exit ` + strconv.Itoa(RootSaid) + `
  else
    n=0
    while [ "$n" -lt 50 ] && { pid_same || [ "$(head -n 1 "$host_root$spf" 2>/dev/null || :)" != "$(sd show -p MainPID --value "$unit" 2>/dev/null || :)" ]; }; do
      if [ "$n" -eq 0 ]; then
        ` + echoLine(report.InfoLevel, "waiting up to 10 seconds for sshd to read its config again ($unit)") + `
      fi
      n=$((n + 1)); sleep 0.2
    done
    rm -f "$mark"; mark=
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

// doorSSHDTakes fails unless sshd takes the drop-in for $user, as it resolves that user's
// settings (sshd -T): devopsy's keys command as the deploy user, and no file of keys. A
// sshd_config with no Include of sshd_config.d, or with it below a Match, parses (sshd -t)
// and leaves the user on its own ~/.ssh/authorized_keys, where a leaked key adds a second one.
// The user stays with no keys: its entry is written only after this script.
func doorSSHDTakes(deploy string) string {
	return sshdDump + `[ -d /run/sshd ] || mkdir -p -m 755 /run/sshd
eff=$(sshd_dump -C "user=$user,host=devopsy,addr=127.0.0.1") || { ` + echoLine(report.ErrorLevel, "sshd -T for $user failed: $eff") + `; exit 1; }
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
// in the project users' group, whose keys sshd would then take from devopsy, a real docker
// where the door's docker goes, which would put project users on the socket, and a drop-in sshd
// would refuse its config with (dropInTakes, checked before anything is written, so nothing is
// ever put back); then it makes the groups, and puts each piece only when missing or different,
// checked before it lands (visudo, sh -n), each said on stdout (DoorSetupGroup, SetupPut), a
// refusal said and exiting RootSaid; then sshd made to read the drop-in where it has not
// (sshdTake).
func DoorPiecesScript(deploy, devopsy string) string {
	drop := doorDropInPiece(deploy, devopsy)
	puts := ""
	dirs := map[string]bool{}
	for _, p := range DoorPieces(deploy, devopsy) {
		switch {
		case p.Group != "", p.Path == DoorSSHDropIn:
		case p.Link != "":
			puts += "piece_link " + Quote(p.Link) + " " + p.Path + "\n"
		default:
			puts += "piece " + p.Path + " " + p.Mode + " " + Quote(p.Check) + " " + Quote(p.Text) + " || :\n"
		}
		if p.Path != "" {
			dirs[path.Dir(p.Path)] = true
		}
	}
	mkdirs := "mkdir -p"
	for _, d := range slices.Sorted(maps.Keys(dirs)) {
		mkdirs += ` "$host_root"` + d
	}
	return `set -eu
umask 022
host_root=$1
for u in root ` + Quote(deploy) + `; do
  if id -nG "$u" 2>/dev/null | tr ' ' '\n' | grep -qx ` + DoorGroup + `; then
    ` + echoLine(report.ErrorLevel, DoorInGroupMsg("$u"), report.Fix(DoorInGroupFix, DoorInGroupCommand("$u"))) + `
    exit ` + strconv.Itoa(RootSaid) + `
  fi
done
if [ ! -L "$host_root"` + DoorDockerLink + ` ] && [ -e "$host_root"` + DoorDockerLink + ` ]; then
  ` + echoLine(report.ErrorLevel, DoorRealDockerMsg, report.Fix(DoorRealDockerFix)) + `
  exit ` + strconv.Itoa(RootSaid) + `
fi
` + sshdDump + sshdSaid + dropInTakes + `drop_in_takes ` + Quote(drop.Text) + ` && dt=0 || dt=$?
case $dt in
  0 | 4) ;;
  1)
    ` + sshdRefusesLine(DropInRefusesMsg("$said")+", so devopsy changed nothing") + `
    exit ` + strconv.Itoa(RootSaid) + ` ;;
  3)
    ` + sshdRefusesLine(SSHDRefusesMsg("$said")+", so devopsy changed nothing") + `
    exit ` + strconv.Itoa(RootSaid) + ` ;;
  *)
    ` + echoLine(report.ErrorLevel, DropInUncheckedMsg("$said")+", so devopsy changed nothing") + `
    exit ` + strconv.Itoa(RootSaid) + ` ;;
esac
` + doorGroups(true) + hostPut + doorPieceSh + mkdirs + `
` + puts + `wrote=
if ` + dropInPiece(drop) + `; then wrote=1; fi
` + sshdTake
}

// doorDropInPiece is sshd's drop-in among the door's pieces (DoorPieces).
func doorDropInPiece(deploy, devopsy string) DoorPiece {
	for _, p := range DoorPieces(deploy, devopsy) {
		if p.Path == DoorSSHDropIn {
			return p
		}
	}
	panic("no drop-in among the door's pieces")
}

// dropInPiece is the call that writes sshd's drop-in, drop (piece), its temporary file beside
// sshd's config (SSHDBeside).
func dropInPiece(drop DoorPiece) string {
	return "piece " + drop.Path + " " + drop.Mode + " " + Quote(drop.Check) + " " + Quote(drop.Text) + ` "$host_root"` + SSHDBeside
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

// DestroyCommand is project's --project-users remove --destroy by server, the address a
// server's command takes (Session.Server, ServerRef on the operator's machine; ServerCommand).
func DestroyCommand(server, project string) report.Offered {
	return ServerCommand(server, "--project-users remove "+QuoteWord(project)+" --destroy")
}

// RemoveCommand is project's user's removal on server, as typed there (ServerCommand).
func RemoveCommand(server, project string) report.Offered {
	return ServerCommand(server, "--project-users remove "+QuoteWord(project))
}

// DestroyAgain is kind (report.Fix or report.Hint) offering project's destroy (DestroyCommand)
// under text: the one way every line that names a project user's destroy offers it.
func DestroyAgain(kind func(string, ...string) report.Remedy, server, project, text string) report.Remedy {
	return report.Offer(kind, text, DestroyCommand(server, project))
}

// DestroyAgainFix is the fix of a refusal over project's destroy that did not complete: run it
// again, which completes it, then what then says ("" for nothing more).
func DestroyAgainFix(server, project, then string) report.Remedy {
	return DestroyAgain(report.Fix, server, project, "run the destroy again, which completes it"+then+":")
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
