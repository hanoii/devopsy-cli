package remote

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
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

// splitOptions splits authorized_keys options at their commas outside a quoted value
// (unquoted).
func splitOptions(opts string) []string {
	var out []string
	from := 0
	for _, i := range unquoted(opts, func(c byte) bool { return c == ',' }) {
		out = append(out, opts[from:i])
		from = i + 1
	}
	return append(out, opts[from:])
}

// unquoted is the index of each byte of s that sep says is one, outside a quoted value, as
// sshd and ssh-keygen walk a key's options (sshkey_advance_past_options): a quote opens and
// closes a value, and \" is skipped whole, inside a value or not. A key's line
// (ParseAuthorizedKey, its options' end) and its options (splitOptions) are walked so, and the
// scripts' awk (keyBlobAwk) walks a line the same way.
func unquoted(s string, sep func(byte) bool) []int {
	var at []int
	quoted := false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && i+1 < len(s) && s[i+1] == '"':
			i++
		case c == '"':
			quoted = !quoted
		case !quoted && sep(c):
			at = append(at, i)
		}
	}
	return at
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

// keyTypes are the names sshd reads a key's type by, OpenSSH's (its sshkey.c's keyimpls, as
// sshkey_type_from_name matches them: plain keys, certificates, security keys and WebAuthn's
// name), each with the kind of key it names: a line's name and the name its blob starts with
// are one key's when their kinds are one (sshkey_read), an ECDSA key's curve part of its kind.
// Names sshd built without some of them (DSA, XMSS) reads as no key are read here still: a line
// read as a key sshd does not take is listed, never one it takes left out. keyBlobAwk holds the
// same list.
var keyTypes = [][2]string{
	{"ssh-ed25519", "ed25519"},
	{"ssh-ed25519-cert-v01@openssh.com", "ed25519-cert"},
	{"sk-ssh-ed25519@openssh.com", "ed25519-sk"},
	{"sk-ssh-ed25519-cert-v01@openssh.com", "ed25519-sk-cert"},
	{"ecdsa-sha2-nistp256", "ecdsa-nistp256"},
	{"ecdsa-sha2-nistp256-cert-v01@openssh.com", "ecdsa-cert-nistp256"},
	{"ecdsa-sha2-nistp384", "ecdsa-nistp384"},
	{"ecdsa-sha2-nistp384-cert-v01@openssh.com", "ecdsa-cert-nistp384"},
	{"ecdsa-sha2-nistp521", "ecdsa-nistp521"},
	{"ecdsa-sha2-nistp521-cert-v01@openssh.com", "ecdsa-cert-nistp521"},
	{"sk-ecdsa-sha2-nistp256@openssh.com", "ecdsa-sk"},
	{"sk-ecdsa-sha2-nistp256-cert-v01@openssh.com", "ecdsa-sk-cert"},
	{"webauthn-sk-ecdsa-sha2-nistp256@openssh.com", "ecdsa-sk"},
	{"ssh-dss", "dsa"},
	{"ssh-dss-cert-v01@openssh.com", "dsa-cert"},
	{"ssh-rsa", "rsa"},
	{"ssh-rsa-cert-v01@openssh.com", "rsa-cert"},
	{"rsa-sha2-256", "rsa"},
	{"rsa-sha2-256-cert-v01@openssh.com", "rsa-cert"},
	{"rsa-sha2-512", "rsa"},
	{"rsa-sha2-512-cert-v01@openssh.com", "rsa-cert"},
	{"ssh-xmss@openssh.com", "xmss"},
	{"ssh-xmss-cert-v01@openssh.com", "xmss-cert"},
}

// keyKind is the kind of key name names (keyTypes), "" for none.
func keyKind(name string) string {
	for _, t := range keyTypes {
		if t[0] == name {
			return t[1]
		}
	}
	return ""
}

// blobSpace is what sshd's base64 decoder (b64_pton) skips inside a key's blob besides the
// space and tab that end it: what C's isspace says.
const blobSpace = "\n\v\f\r"

// ParseAuthorizedKey reads one line as sshd does (sshkey_read, behind ssh-keygen -lf too): a
// key from the line's start, else one after its options (its first field, which may quote
// spaces, unquoted). A blank line or a comment is nil, and a line read as no key an error.
// What sshd checks beyond the key's kind (its body, its options) is not read: a line whose
// body or options sshd refuses is read as its key, never the other way.
func ParseAuthorizedKey(line string) (*AuthorizedKey, error) {
	l := strings.TrimLeft(line, " \t")
	if strings.Trim(l, " \t"+blobSpace) == "" || l[0] == '#' {
		return nil, nil
	}
	if k := readKey(l); k != nil {
		return k, nil
	}
	if ends := unquoted(l, isBlank); len(ends) > 0 {
		if k := readKey(strings.TrimLeft(l[ends[0]:], " \t")); k != nil {
			k.Options = l[:ends[0]]
			return k, nil
		}
	}
	return nil, errors.New("not a public key: " + strings.TrimSpace(line))
}

// isBlank says whether c ends a field of a key's line, as sshd's strcspn(" \t") does.
func isBlank(c byte) bool { return c == ' ' || c == '\t' }

// readKey is the key s starts with, as sshkey_read reads one: a type of keyTypes, its blob up
// to a space or tab, the blobSpace in it skipped, base64 with its padding and nothing in its
// last bits, whose own type name is of the same kind; the comment after it. nil for none.
func readKey(s string) *AuthorizedKey {
	sp := strings.IndexAny(s, " \t")
	if sp < 0 {
		return nil
	}
	rest := strings.TrimLeft(s[sp:], " \t")
	end := strings.IndexAny(rest, " \t")
	if end < 0 {
		end = len(rest)
	}
	var blob strings.Builder
	for i := 0; i < end; i++ {
		if !strings.ContainsRune(blobSpace, rune(rest[i])) {
			blob.WriteByte(rest[i])
		}
	}
	kind := keyKind(s[:sp])
	if kind == "" || blobKind(blob.String()) != kind {
		return nil
	}
	return &AuthorizedKey{Type: s[:sp], Blob: blob.String(), Comment: strings.TrimRight(strings.TrimLeft(rest[end:], " \t"), " \t"+blobSpace)}
}

// blobKind is the kind (keyKind) of the type name a key's blob starts with, "" when the blob is
// no strict base64 (b64_pton's) or names none.
func blobKind(blob string) string {
	raw, err := base64.StdEncoding.Strict().DecodeString(blob)
	if err != nil || len(raw) < 4 {
		return ""
	}
	n := binary.BigEndian.Uint32(raw)
	if uint64(n) > uint64(len(raw)-4) {
		return ""
	}
	return keyKind(string(raw[4 : 4+n]))
}

// ParseAuthorizedKeys reads a whole file: its keys, and the number of each line that is
// neither blank, a comment nor a key (ParseAuthorizedKey), counted from 1.
func ParseAuthorizedKeys(content string) (keys []AuthorizedKey, unread []int) {
	for i, line := range strings.Split(content, "\n") {
		k, err := ParseAuthorizedKey(line)
		switch {
		case err != nil:
			unread = append(unread, i+1)
		case k != nil:
			keys = append(keys, *k)
		}
	}
	return keys, unread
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
// ParseAuthorizedKey reads it, step for step (readKey as keyread, keyKind as keykind over
// keyTypes, blobKind as keyb64 and keyname, by a blob's whole quads, with no ^, which
// busybox's awk may lack), "" for a line that is no key, the line's comment left in keycomment. The keys' scripts find a key's lines by it, never by its blob's text
// anywhere in a line, which a quoted option may hold.
var keyBlobAwk = `function keykind(t,   s, i) {
  s = "` + keyKindsAwk() + `"
  if (t == "" || t ~ /[ =]/) return ""
  i = index(s, " " t "=")
  if (!i) return ""
  s = substr(s, i + length(t) + 2)
  return substr(s, 1, index(s, " ") - 1)
}
function keyb64(b,   n) {
  n = length(b)
  if (!n || n % 4 || b !~ "^[A-Za-z0-9+/]+(=|==)?$") return 0
  if (b ~ /==$/) return index("AQgw", substr(b, n - 2, 1)) > 0
  if (b ~ /=$/) return index("AEIMQUYcgkosw048", substr(b, n - 1, 1)) > 0
  return 1
}
function keyname(b,   i, j, c, v, n, by, len, s) {
  n = 0
  for (i = 1; i + 3 <= length(b) && n < 80; i += 4) {
    v = 0
    for (j = 0; j < 4; j++) {
      c = substr(b, i + j, 1)
      v = v * 64 + (c == "=" ? 0 : index("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/", c) - 1)
    }
    by[++n] = int(v / 65536); by[++n] = int(v / 256) % 256; by[++n] = v % 256
  }
  if (n < 4) return ""
  len = ((by[1] * 256 + by[2]) * 256 + by[3]) * 256 + by[4]
  if (len > 64 || n < 4 + len) return ""
  s = ""
  for (i = 5; i <= 4 + len; i++) {
    if (by[i] < 33 || by[i] > 126) return ""
    s = s sprintf("%c", by[i])
  }
  return s
}
function keyread(l,   n, t, b) {
  n = match(l, /[ \t]/)
  if (!n) return ""
  t = keykind(substr(l, 1, n - 1))
  l = substr(l, n)
  sub(/^[ \t]+/, "", l)
  n = match(l, /[ \t]/)
  b = n ? substr(l, 1, n - 1) : l
  gsub(/[\n\v\f\r]/, "", b)
  if (t == "" || !keyb64(b) || keykind(keyname(b)) != t) return ""
  keycomment = n ? substr(l, n) : ""
  sub(/^[ \t]+/, "", keycomment)
  sub(/[ \t\n\v\f\r]+$/, "", keycomment)
  return b
}
function keyblob(l,   i, c, q) {
  keycomment = ""
  sub(/^[ \t]+/, "", l)
  if (l ~ /^[ \t\n\v\f\r]*$/ || substr(l, 1, 1) == "#") return ""
  c = keyread(l)
  if (c != "") return c
  q = 0
  for (i = 1; i <= length(l); i++) {
    c = substr(l, i, 1)
    if (c == "\\" && substr(l, i + 1, 1) == "\"") i++
    else if (c == "\"") q = !q
    else if (!q && (c == " " || c == "\t")) break
  }
  if (i > length(l)) return ""
  l = substr(l, i)
  sub(/^[ \t]+/, "", l)
  return keyread(l)
}
`

// keyKindsAwk is keyTypes for keykind in keyBlobAwk: " name=kind" for each, then a space.
func keyKindsAwk() string {
	s := ""
	for _, t := range keyTypes {
		s += " " + t[0] + "=" + t[1]
	}
	return s + " "
}

// blobCheck refuses a blob read from stdin into $blob that is empty or no base64 (exit 1):
// keyblob is "" for every line that is no key, which an empty blob would match.
var blobCheck = `case $blob in ''|*[!A-Za-z0-9+/=]*) ` + echoLine(report.ErrorLevel, "not a public key") + `; exit 1 ;; esac
`

// KeysAddScript appends to user's keys ("" the deploy user's) the authorized_keys line on the
// second line of its stdin, its key's blob on the first, as the operator's devopsy read it
// (ParseAuthorizedKey): a line the script reads another blob of (keyblob) is refused, and so is
// a key there already (exit 1). It prints the file's path, its line in the activity log written
// before it (keyLines).
func KeysAddScript(user, server string) string {
	return keysPrelude(user) + keysLock + keysSettle(user, server) + `IFS= read -r blob || blob=
IFS= read -r line || line=
` + blobCheck + `[ "$(printf '%s\n' "$line" | awk '` + keyBlobAwk + `{ print keyblob($0) }')" = "$blob" ] || { ` + echoLine(report.ErrorLevel, "not a public key") + `; exit 1; }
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
` + blobCheck + `[ -f "$f" ] || { ` + echoLine(report.ErrorLevel, "no authorized keys on this server") + `; exit 1; }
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
	keys, _ := ParseAuthorizedKeys(string(data))
	for _, k := range keys {
		if _, sync := SyncKeyID(k); !sync {
			return true
		}
	}
	return false
}

// keysLeft is KeysLeft in a script, file a shell word: the deploy user's last key's guard,
// under its lock, behind the operator's own check by KeysLeft's parse (sshkeys.go). It reads
// each line by keyblob, and a key whose comment is a sync's is none (SyncKeyID).
func keysLeft(file string) string {
	return `awk '` + keyBlobAwk + `keyblob($0) != "" { print "#" keycomment }' ` + file + ` | grep -qEvx '#` + syncKeyPrefix + strings.Trim(SyncIDPattern.String(), "^$") + `'`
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
