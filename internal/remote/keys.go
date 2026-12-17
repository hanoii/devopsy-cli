package remote

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// RestrictedKeyOptions is what a CI key gets in authorized_keys, last of its options
// (RestrictedOptions): no pty, no forwarding, no ~/.ssh/rc; any command its file's command=
// allows, a shell's without a pty included, still runs as the deploy user. A sync across servers
// needs none of it: the parent reaches the child with a key of the sync's
// own (SyncKeyLine).
const RestrictedKeyOptions = "restrict"

// RestrictedOptions is a key's options restricted: the file's own, written first, then restrict
// last, since sshd takes a later option over an earlier one (restrict,pty gives a pty back,
// pty,restrict does not). What would give back what restrict takes goes (pty, port-forwarding,
// agent and X11 forwarding, user-rc), and so does a restrict of the file's: a narrower
// command=, from= or expiry-time stays.
func RestrictedOptions(opts string) string {
	var kept []string
	for _, o := range splitOptions(opts) {
		if name := optionName(o); name == "" || name == RestrictedKeyOptions || reenables(name) {
			continue
		}
		kept = append(kept, o)
	}
	return strings.Join(append(kept, RestrictedKeyOptions), ",")
}

// optionName is an authorized_keys option's name, lowercase: sshd reads it in any case.
func optionName(o string) string {
	name, _, _ := strings.Cut(o, "=")
	return strings.ToLower(name)
}

// reenables says whether an option named name (optionName) gives back what restrict takes.
func reenables(name string) bool {
	switch name {
	case "pty", "port-forwarding", "agent-forwarding", "x11-forwarding", "user-rc":
		return true
	}
	return false
}

// splitOptions splits authorized_keys options at their commas, a quoted value's kept whole
// (splitQuoted).
func splitOptions(opts string) []string {
	return splitQuoted(opts, func(c byte) bool { return c == ',' })
}

// splitQuoted splits s at each byte sep says is one, outside a quoted value: the one reading of
// a quote in an authorized_keys line, sshd's and ssh-keygen's (sshkey_advance_past_options), a
// quote opening and closing a value and \" inside one part of it, every other backslash kept as
// it is. A key's line (ParseAuthorizedKey), its options (splitOptions) and the scripts' awk
// (keyBlobAwk) read it so, or a quoted option could hide another key's words and be read as that
// key.
func splitQuoted(s string, sep func(byte) bool) []string {
	var out []string
	var cur strings.Builder
	quoted := false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && quoted && i+1 < len(s) && s[i+1] == '"':
			cur.WriteString(`\"`)
			i++
		case c == '"':
			quoted = !quoted
			cur.WriteByte(c)
		case sep(c) && !quoted:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	return append(out, cur.String())
}

// AuthorizedKey is one line of the deploy user's authorized_keys.
type AuthorizedKey struct {
	Options string // before the key, empty for none
	Type    string // ssh-ed25519, ecdsa-sha2-nistp256, sk-ssh-ed25519@openssh.com...
	Blob    string // the base64 key
	Comment string
}

// Line is the key as authorized_keys has it.
func (k AuthorizedKey) Line() string {
	s := k.Type + " " + k.Blob
	if k.Comment != "" {
		s += " " + k.Comment
	}
	if k.Options != "" {
		s = k.Options + " " + s
	}
	return s
}

// Fingerprint is the key's SHA256 fingerprint, as ssh-keygen -l prints it.
func (k AuthorizedKey) Fingerprint() (string, error) {
	raw, err := base64.StdEncoding.DecodeString(k.Blob)
	if err != nil || len(raw) == 0 {
		return "", errors.New("not a public key")
	}
	sum := sha256.Sum256(raw)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:]), nil
}

// Restricted says whether sshd restricts the key: its options hold restrict
// (RestrictedKeyOptions), in any case, and nothing after it gives back what it takes
// (reenables), as restrict,pty does.
func (k AuthorizedKey) Restricted() bool {
	restricted := false
	for _, o := range splitOptions(k.Options) {
		switch name := optionName(o); {
		case name == RestrictedKeyOptions:
			restricted = true
		case reenables(name):
			restricted = false
		}
	}
	return restricted
}

// isKeyType reports whether a token starts a public key.
func isKeyType(s string) bool {
	return strings.HasPrefix(s, "ssh-") || strings.HasPrefix(s, "ecdsa-") || strings.HasPrefix(s, "sk-")
}

// ParseAuthorizedKey reads one line as sshd does: its options, one field (which may quote
// spaces, splitQuoted), unless the line starts with a key's type, then the type, blob and
// comment. A blank line or a comment is nil.
func ParseAuthorizedKey(line string) (*AuthorizedKey, error) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return nil, nil
	}
	var fields []string
	for _, f := range splitQuoted(line, func(c byte) bool { return c == ' ' || c == '\t' }) {
		if f != "" {
			fields = append(fields, f)
		}
	}
	i := 0
	if !isKeyType(fields[0]) {
		i = 1
	}
	if i+1 >= len(fields) || !isKeyType(fields[i]) {
		return nil, errors.New("not a public key: " + line)
	}
	k := &AuthorizedKey{Options: strings.Join(fields[:i], " "), Type: fields[i], Blob: fields[i+1], Comment: strings.Join(fields[i+2:], " ")}
	if _, err := k.Fingerprint(); err != nil {
		return nil, errors.New("not a public key: " + line)
	}
	return k, nil
}

// ParseAuthorizedKeys reads a whole file, skipping what is not a key.
func ParseAuthorizedKeys(content string) []AuthorizedKey {
	var keys []AuthorizedKey
	for _, line := range strings.Split(content, "\n") {
		if k, err := ParseAuthorizedKey(line); err == nil && k != nil {
			keys = append(keys, *k)
		}
	}
	return keys
}

// AskedAsProjectUser is a --for script's exit when the session's user is a project user,
// whose keys are its deploy user's to edit: the deploy user's name is on stdout.
const AskedAsProjectUser = 5

// askedAsProjectUser exits AskedAsProjectUser, the deploy user's name on stdout (the one the
// server's record names, else the owner of the devopsy it finds, "" when neither tells), when
// the session's user is a project user: what follows is the deploy user's to do. The binary is
// found in a subshell past the session head's devopsy function, which command -v would name.
var askedAsProjectUser = `if id -nG | tr ' ' '\n' | grep -qx ` + DoorGroup + `; then
  ` + deployUserNameShell + `du=$(deploy_user_name "${` + HostRootEnv + `:-}` + setup.DeployUserFile + `")
  case $du in *[[:space:]]*) du= ;; esac
  [ -n "$du" ] || du=$(ls -ld "$(readlink -f "$(unset -f devopsy; command -v devopsy)")" 2>/dev/null | awk '{ print $3 }' || :)
  printf '%s\n' "$du"
  exit ` + fmt.Sprint(AskedAsProjectUser) + `
fi
`

// deployUserNameShell defines deploy_user_name <file>: what the deploy user's record names, its
// lines that are neither blank nor a comment, trimmed, as setup.ParseDeployUser reads them
// (several on lines of their own, which no one name matches; "" with no file), for a script
// that compares it with a name.
const deployUserNameShell = `deploy_user_name() { sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' "$1" 2>/dev/null | grep -v -e '^#' -e '^$' || :; }
`

// deployUserGate stops a --ssh-keys script of a login the server's record does not name, by the
// server's devopsy's check of the login alone (DeployUserCheckFlag), which neither a config nor
// a release root holds up, only where the record is there: only a server's devopsy writes it, so
// one with the check is there too, and a server without it needs nothing new of its devopsy.
// The host's own path is tested whatever the tests' host root says, so a login that set that
// never skips the check.
var deployUserGate = `if [ -e ` + setup.DeployUserFile + ` ] || [ -L ` + setup.DeployUserFile + ` ] || { [ -n "${` + HostRootEnv + `:-}" ] && [ -e "$` + HostRootEnv + `` + setup.DeployUserFile + `" ]; }; then
  devopsy ` + DeployUserCheckFlag + ` || exit 1
fi
`

// keysPrelude is the file whose keys a --ssh-keys script edits: the deploy user's own
// authorized_keys, or with user a project user's keys in the door's directory (DoorKeysFile),
// which the deploy user edits and sshd asks it for (--authorized-keys).
// Its scripts are --ssh-keys', what asked a wait for the keys' lock (AskedEnv, as basePrelude's).
func keysPrelude(user string) string {
	head := `set -eu
umask 077
` + AskedEnv + `=--ssh-keys; export ` + AskedEnv + `
`
	if user == "" {
		return head + deployUserGate + `f=$HOME/.ssh/authorized_keys
kl_name=$f
`
	}
	return head + askedAsProjectUser + deployUserGate + `id -u ` + Quote(user) + ` >/dev/null 2>&1 || { ` + echoLine(report.ErrorLevel, "no project user "+user+" here") + `; exit 1; }
` + doorDirShell + `
f=$door/keys/` + user + `
sf=$door/sync-keys/` + user + `
kl_name=` + Quote(UserKeysName(user)) + `
`
}

// KeysHeld is what a wait for a keys file's lock names as its holder, in a script (keysLock,
// $kl_name) and in Go alike: another edit of the file by its name, a project user's keys by
// that user (UserKeysName), never by their path in the door's directory, which the door would
// say to the project user; the deploy user's own authorized_keys by its path.
func KeysHeld(name string) string { return "another edit of " + name }

// UserKeysName and UserSyncKeysName are a project user's keys and sync keys (DoorKeysFile,
// DoorSyncKeysFile) as a wait for their lock names them (KeysHeld).
func UserKeysName(user string) string { return user + "'s keys" }

// UserSyncKeysName is UserKeysName's for the sync keys.
func UserSyncKeysName(user string) string { return user + "'s sync keys" }

// doorDirShell sets $door to DoorDir in a script that runs without the server's devopsy (the
// --ssh-keys scripts): the same rule, kept in step by TestDoorDirShell.
const doorDirShell = `if [ -n "${DEVOPSY_HOME:-}" ]; then door=$DEVOPSY_HOME/door
elif [ -n "${XDG_CONFIG_HOME:-}" ]; then door=$XDG_CONFIG_HOME/devopsy/door
else door=$HOME/.config/devopsy/door
fi`

// keysLock is a lock beside the file: two edits at once would lose one. The --ssh-keys
// scripts say their lines with echoLine, since they need nothing of the server's devopsy. A wait
// given up is a lock-gave-up note first (act_gave_up), one a signal ended none.
var keysLock = `d=$(dirname "$f")
mkdir -p "$d"
chmod 700 "$d"
exec 9>"$d/.$(basename "$f").lock"
kl_s=0
flock -w 60 9 || kl_s=$?
if [ "$kl_s" != 0 ]; then
  ` + waitEnded("kl_s", activity.LockKeys, KeysHeld("$kl_name"), echoLine(report.ErrorLevel, KeysHeld("$kl_name")+" did not end in a minute"), lockGaveUpExit) + `
fi
`

// keysSettle, under keysLock, finishes what a project user's key's removal or the user's own
// removal began and did not see through (DoorEndingFile, "$f.ending"; DoorRemovingFile,
// "$f.removing"), before anything else of that user's keys: a removal's keys go here, under
// this lock, and the end (EndProjectUserFlag) does the rest, what the door kept for a removal
// included. It runs again until it completes.
//
// A user's --project-users remove --destroy (DoorDestroyingFile, "$f.destroying") is refused
// first: settling would clear the marks it holds until its last step, and a key added would
// let in a user it is removing.
func keysSettle(user, server string) string {
	if user == "" {
		return ""
	}
	return `if [ -e "$f.destroying" ]; then
  ` + echoLine(report.ErrorLevel, "a --project-users remove --destroy of "+user+"'s did not complete: its keys change no more",
		DestroyAgainFix(server, door.ProjectOfUser(user), "")) + `
  exit 1
fi
if [ -e "$f.ending" ] || [ -e "$f.removing" ]; then
  if [ -e "$f.removing" ]; then : >"$f.tmp" && mv -f "$f.tmp" "$f"; fi
  devopsy ` + EndProjectUserFlag + ` ` + Quote(user) + ` || { ` + echoLine(report.ErrorLevel, "the end of "+user+"'s processes a removal began did not complete: ask again") + `; exit 1; }
  rm -f "$f.ending"
fi
`
}

// KeysReadScript prints the keys of user ("" the deploy user), if any. server is the address
// its refusal over a destroy offers the destroy by ("" for words), as the keys scripts' are.
func KeysReadScript(user, server string) string {
	settle := ""
	if user != "" {
		settle = `if [ -e "$f.ending" ] || [ -e "$f.removing" ] || [ -e "$f.destroying" ]; then
` + keysLock + keysSettle(user, server) + `fi
`
	}
	return keysPrelude(user) + settle + `[ ! -f "$f" ] || cat "$f"
`
}

// keyLines is a --ssh-keys script's line of kind for each authorized_keys line on its stdin,
// the deploy user's keys, or with user a project user's (--for its project): optional
// (act_try), so a key's edit is never refused for the log, and the scripts need nothing of the
// server's devopsy for the deploy user's keys. The writer derives each key's fingerprint, comment
// and restrict from the line itself.
func keyLines(kind, user string) string {
	s := "act_try " + ActivityAccessFeature + " line " + kind + " --pid $$ --result " + activity.ResultOK + " --key-line"
	if user != "" {
		s += " --for " + Quote(door.ProjectOfUser(user))
	}
	return s
}

// keyBlobAwk defines the awk function keyblob(line): the blob of an authorized_keys line as
// sshd reads it (ParseAuthorizedKey, its quotes as splitQuoted walks them), "" for a line that
// is no key. The keys' scripts find a key's lines by it, never by its blob's text anywhere in a
// line, which a quoted option may hold.
const keyBlobAwk = `function keyblob(l,   i, n, c, q, f, F, k) {
  sub(/^[ \t]+/, "", l)
  if (l == "" || substr(l, 1, 1) == "#") return ""
  n = 0; q = 0; f = ""
  for (i = 1; i <= length(l); i++) {
    c = substr(l, i, 1)
    if (q && c == "\\" && substr(l, i + 1, 1) == "\"") { f = f c "\""; i++; continue }
    if (c == "\"") q = !q
    if (!q && (c == " " || c == "\t")) { if (f != "") { n++; F[n] = f; f = "" }; continue }
    f = f c
  }
  if (f != "") { n++; F[n] = f }
  k = 1
  if (F[1] !~ /^(ssh-|ecdsa-|sk-)/) k = 2
  if (n > k && F[k] ~ /^(ssh-|ecdsa-|sk-)/) return F[k + 1]
  return ""
}
`

// KeysAddScript appends to user's keys ("" the deploy user's) the authorized_keys line on the
// second line of its stdin, its key's blob on the first, as the operator's devopsy read it
// (ParseAuthorizedKey): a line the script reads another blob of (keyblob) is refused, and so is
// a key there already (exit 1). It prints the file's path, its line in the activity log written
// before it (keyLines).
func KeysAddScript(user, server string) string {
	return keysPrelude(user) + keysLock + keysSettle(user, server) + `IFS= read -r blob || blob=
IFS= read -r line || line=
case $blob in ''|*[!A-Za-z0-9+/=]*) blob= ;; esac
[ -n "$blob" ] && [ "$(printf '%s\n' "$line" | awk '` + keyBlobAwk + `{ print keyblob($0) }')" = "$blob" ] || { ` + echoLine(report.ErrorLevel, "not a public key") + `; exit 1; }
if [ -f "$f" ] && awk -v b="$blob" '` + keyBlobAwk + `keyblob($0) == b { found = 1 } END { exit !found }' "$f"; then
  ` + echoLine(report.ErrorLevel, "that key is authorized already") + `
  exit 1
fi
{ [ ! -f "$f" ] || awk 1 "$f"; printf '%s\n' "$line"; } > "$f.tmp"
mv -f "$f.tmp" "$f"
printf '%s\n' "$line" | ` + keyLines(activity.KindSSHKeyAdded, user) + `
printf '%s\n' "$f"
`
}

// KeysRemoveScript drops from user's keys ("" the deploy user's) the lines whose key is the
// blob on stdin, as sshd reads each (keyblob): none (exit 1). The deploy user's last key stays
// (exit 1: it would lock everyone out); a project user's goes, which is how its logins stop, and its sync keys
// with it (DoorSyncKeysFile). Any removal of a project user's key ends every process it runs
// and its linger (EndProjectUserFlag): a key removed is one no longer trusted, and what it may
// have left running, or set to start at boot, would outlive its logins, and keep the door by
// its group. Each line it drops is a line of the activity log (keyLines), kept before the
// mv and written right after it, before the end and what it prints.
func KeysRemoveScript(user, server string) string {
	last, end := "", ""
	if user == "" {
		last = `if ! ` + keysLeft(`"$f.tmp"`) + `; then
  rm -f "$f.tmp"
  ` + echoLine(report.ErrorLevel, "that is the last key: removing it would lock everyone out") + `
  exit 1
fi
`
	} else {
		// What it left running, its linger and its sync keys, which a leaked key could have
		// added, go as at --project-users remove, in one helper of devopsy's.
		end = `devopsy ` + EndProjectUserFlag + ` ` + Quote(user) + ` || { ` + echoLine(report.ErrorLevel, "the key is gone, and the end of "+user+"'s processes did not complete: ask again, as any edit or listing of its keys does") + `; exit 1; }
rm -f "$f.ending"
`
	}
	mark := ""
	if user != "" {
		mark = `: >"$f.ending"
`
	}
	return keysPrelude(user) + keysLock + keysSettle(user, server) + `blob=$(cat)
[ -f "$f" ] || { ` + echoLine(report.ErrorLevel, "no authorized keys on this server") + `; exit 1; }
kr_gone=$(awk -v b="$blob" '` + keyBlobAwk + `keyblob($0) == b' "$f")
[ -n "$kr_gone" ] || { ` + echoLine(report.ErrorLevel, "that key is not authorized") + `; exit 1; }
awk -v b="$blob" '` + keyBlobAwk + `keyblob($0) != b' "$f" > "$f.tmp"
` + last + mark + `mv -f "$f.tmp" "$f"
printf '%s\n' "$kr_gone" | ` + keyLines(activity.KindSSHKeyRemoved, user) + `
` + end + `printf '%s\n' "$f"
`
}

// KeysLeft says whether file holds a key anyone logs in with: comments and blank lines aside
// (a commented-out key is none), and sync keys (SyncKeyLine), which only do their sync's
// requests. keysLeft is the same test in a script (TestKeysLeftOneRule).
func KeysLeft(file string) bool {
	data, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	for _, k := range ParseAuthorizedKeys(string(data)) {
		if _, sync := SyncKeyID(k); !sync {
			return true
		}
	}
	return false
}

// keysLeft is KeysLeft in a script, file a shell word: the deploy user's last key's guard,
// under its lock, behind the operator's own check by KeysLeft's parse (sshkeys.go). A key's
// blob is base64 and long; a line of words that only names a type is none.
func keysLeft(file string) string {
	return `grep -Ev '^[[:space:]]*(#|$)' ` + file + ` | grep -Ev ' ` + syncKeyPrefix + strings.Trim(SyncIDPattern.String(), "^$") + `$' | grep -Eq '(^|[[:space:]])(ssh-|ecdsa-|sk-)[^[:space:]]+[[:space:]]+[A-Za-z0-9+/]{16,}={0,3}([[:space:]]|$)'`
}

// EndUserArgs are docker's arguments to end what the user of uid, named user, runs or would
// run with no session: devopsy itself (the binary at devopsy, static, mounted read-only) as
// root in UtilImage under the host's pids, which clears its linger and then kills every
// process of the user's at once (EndUIDFlag). No container runs as a project user's uid
// (hostIDs), so it ends none. It runs outside Docker's AppArmor profile: docker-default lets
// a container signal only its own peers, never a host process, so on a host with AppArmor
// on, its kills would reach none of the user's.
func EndUserArgs(uid, user, devopsy string) []string {
	return []string{"run", "--rm", "--pid", "host", "--network", "none", "--read-only", "--cap-drop", "MKNOD", "--security-opt", "no-new-privileges", "--security-opt", "apparmor=unconfined",
		"-v", "/var/lib/systemd/linger:/linger", "-v", devopsy + ":/devopsy:ro", UtilImage, "/devopsy", EndUIDFlag, uid, user}
}

// EndUIDFlag is the hidden flag EndUserArgs runs in its container, root under the host's
// pids: `devopsy --end-uid <uid> <user>`.
const EndUIDFlag = "--end-uid"

// EndProjectUserFlag is the hidden flag that ends a project user once a key of its is gone
// (KeysRemoveScript), as --project-users remove does: its processes and linger
// (EndUserArgs), then its sync keys, under their lock. `devopsy --end-project-user <user>`,
// as the deploy user.
const EndProjectUserFlag = "--end-project-user"

// DoorGroup is the group every project user is in: sshd's Match, the door's sudo rules and
// the firewall rule go by it.
const DoorGroup = "devopsy-projects"

// DoorRunGroup is the group the door runs under, its primary one through sudo's -g: the
// firewall covers every process the door starts on the host by it (firewallJumps), so a registry
// client of compose's or buildx's, which a project's registry answers as it likes, reaches no
// loopback or metadata address. No user is in it.
const DoorRunGroup = "devopsy-door"

// DoorKeysFile is a project user's keys, in the door's directory (DoorDir): what
// --authorized-keys prints for sshd, whose environment for it is its own (HOME, USER, PATH),
// never the login's. keysPrelude finds the same file in a script.
func DoorKeysFile(user string) string {
	return filepath.Join(DoorDir(), "keys", user)
}

// DoorEndingFile marks a project user whose key's removal began the end of its processes
// (EndProjectUserFlag) and did not see it through (a failure, a cut session): written under the
// keys' lock before the key goes, removed once the end completes, and settled by the next
// edit or listing of that user's keys (keysSettle). The door answers no request of the user's
// while it is there: what the removed key left running would otherwise keep the door.
func DoorEndingFile(user string) string {
	return DoorKeysFile(user) + ".ending"
}

// DoorRemovingFile marks a project user whose removal (--project-users remove) did not see
// itself through: written, with the project's name in it, under the keys' lock together with
// the entry's and the keys' removal, and removed last. A key's removal clears only its own
// mark (DoorEndingFile), so this one stays until what it says is done: the keys empty, the
// end, what the door kept for the project (its logins, its record) gone. Whatever settles a
// user (a removal asked again, keysSettle) finishes it, and the door answers the user nothing
// while it is there.
func DoorRemovingFile(user string) string {
	return DoorKeysFile(user) + ".removing"
}

// DoorDestroyingFile marks a project user's --project-users remove --destroy until its last
// step: its project on its first line, written under the keys' lock with the removal's own
// marks, then the user's home and uid while the user can be looked up (home <path>, uid <n>),
// and "host step begun" before its host step deletes the user. While it is there sshd takes
// no key of the user's, the keys scripts refuse the user (keysSettle), add refuses, and a
// plain removal says to run the destroy again: whatever settled the user would clear the marks
// the destroy holds, or let in a user it is removing.
func DoorDestroyingFile(user string) string {
	return DoorKeysFile(user) + ".destroying"
}

// DoorSyncKeysFile is a project user's sync keys (SyncKeyLine), apart from its keys: the
// door writes them for that user's syncs (--sync-key), --authorized-keys prints them after
// its keys, and removing any of its keys drops them all, since a leaked key could have
// added one.
func DoorSyncKeysFile(user string) string {
	return filepath.Join(DoorDir(), "sync-keys", user)
}
