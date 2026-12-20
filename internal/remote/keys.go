package remote

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"strings"
	"time"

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

// Fingerprint is the key's SHA256 fingerprint, as ssh-keygen -l prints it and sshd logs it:
// of its key's blob as ssh-keygen writes it (readBlob), whatever form the line holds it in, a
// certificate's the key it certifies.
func (k AuthorizedKey) Fingerprint() (string, error) {
	raw, err := base64.StdEncoding.DecodeString(k.Blob)
	if err != nil || len(raw) == 0 {
		return "", errors.New("not a public key")
	}
	if _, _, print := readBlob(raw); print != nil {
		raw = print
	}
	sum := sha256.Sum256(raw)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:]), nil
}

// Standard says whether the key's blob is the one ssh-keygen writes for its key (readBlob): a
// key sshd reads in another form (another name inside it, an RSA number with zeros before it) is
// one key under two blobs, which devopsy neither lists, adds nor counts.
func (k AuthorizedKey) Standard() bool {
	raw, err := base64.StdEncoding.Strict().DecodeString(k.Blob)
	if err != nil {
		return false
	}
	_, std, _ := readBlob(raw)
	return std != nil && bytes.Equal(std, raw)
}

// NoWayIn says why sshd lets no one in by the key's line at now, the server's Clock, "" when it
// lets someone in: never by a certificate's (sshd takes a certificate only from a client,
// checked against a cert-authority line's key), nor by an ssh-dss or XMSS key's, which OpenSSH
// 10 reads (keyTypes) and lets no one in by; nor by a line whose options sshd refuses
// (parseOptions), nor one whose expiry-time passed (the zero Clock judges none). A cert-authority
// line lets in those its certificates name, and a from= those it names: both are ways in.
func (k AuthorizedKey) NoWayIn(now Clock) string {
	switch kind := keyKind(k.Type); {
	case kind == "":
		return "sshd reads no key of type " + k.Type
	case strings.Contains(kind, "cert"):
		return "it is a certificate, which sshd accepts only from a client and checks against a cert-authority line's key"
	case kind == "dsa", kind == "xmss":
		return "it is an " + k.Type + " key, which OpenSSH 10's sshd no longer reads"
	}
	o, why := parseOptions(k.Options)
	if why != "" {
		return "sshd refuses the line's options: " + why
	}
	for _, e := range o.expiries {
		if e.passed(now) {
			return "its expiry-time, " + e.token() + ", passed by the server's clock"
		}
	}
	return ""
}

// LetsIn says whether sshd lets someone in by the key's line by its type alone (NoWayIn, its
// options and expiry aside): a certificate or an ssh-dss or XMSS key is never a way in.
func (k AuthorizedKey) LetsIn() bool {
	switch kind := keyKind(k.Type); {
	case kind == "", kind == "dsa", kind == "xmss", strings.Contains(kind, "cert"):
		return false
	}
	return true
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
// name), each with the kind of key it names, the first of each kind the name ssh-keygen writes
// inside a blob (standardName): a line's name and the name its blob starts with are one key's
// when their kinds are one (sshkey_read), an ECDSA key's curve part of its kind. Names sshd
// built without some of them (DSA, XMSS) reads as no key are read here still: a line read as a
// key sshd does not take is listed, never one it takes left out. keyBlobAwk holds the same list.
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

// keyShortNames are the short names sshd before 10.0 also read a plain key's name inside its
// blob by, in any case (sshkey_type_from_name's), each with its kind; an ECDSA key's never
// reads, its curve then no name's. keyBlobAwk holds the same list.
var keyShortNames = [][2]string{{"ED25519", "ed25519"}, {"ED25519-SK", "ed25519-sk"}, {"RSA", "rsa"}, {"DSA", "dsa"}, {"XMSS", "xmss"}}

// blobNameKind is the kind of the name inside a blob (keyTypes, keyShortNames), as sshd reads it
// (sshbuf_get_cstring): one NUL at its end taken, any other none; a short name in ASCII's case
// alone, as strcasecmp; "" for no kind.
func blobNameKind(name []byte) string {
	if i := bytes.IndexByte(name, 0); i >= 0 {
		if i != len(name)-1 {
			return ""
		}
		name = name[:i]
	}
	if kind := keyKind(string(name)); kind != "" {
		return kind
	}
	for _, s := range keyShortNames {
		if len(name) == len(s[0]) && bytes.Equal(bytes.ToUpper(name), []byte(s[0])) && !bytes.ContainsFunc(name, func(r rune) bool { return r > 0x7f }) {
			return s[1]
		}
	}
	return ""
}

// standardName is the name ssh-keygen writes inside the blob of a key of kind: its first in
// keyTypes.
func standardName(kind string) string {
	for _, t := range keyTypes {
		if t[1] == kind {
			return t[0]
		}
	}
	return ""
}

// blobCurves are the curve each ECDSA kind's blob names after its name, and the curve sshd checks
// its point on.
var blobCurves = map[string]struct {
	name  string
	curve ecdh.Curve
}{
	"ecdsa-nistp256": {"nistp256", ecdh.P256()},
	"ecdsa-nistp384": {"nistp384", ecdh.P384()},
	"ecdsa-nistp521": {"nistp521", ecdh.P521()},
	"ecdsa-sk":       {"nistp256", ecdh.P256()},
}

// readBlob reads a key's blob as sshd does (sshkey_from_blob): the kind its name names
// (blobNameKind), then its key (readKeyFields), and returns that kind, the blob ssh-keygen writes
// for that key, and the blob its fingerprint hashes, nil for a blob sshd reads as no key. A
// certificate's key comes after its nonce, and the rest, which only a CA's signature vouches
// for, is not read: its blob is written back as it is, its name the standard one, and its
// fingerprint is its key's, as ssh-keygen -l prints it (sshkey_fingerprint hashes a
// certificate's key as a plain key's blob). Every byte of a plain key's blob is read.
func readBlob(raw []byte) (kind string, std, print []byte) {
	b := blobReader(raw)
	name, ok := b.str()
	kind = blobNameKind(name)
	if !ok || kind == "" {
		return "", nil, nil
	}
	plain := strings.Replace(kind, "-cert", "", 1)
	if plain != kind {
		if _, ok := b.str(); !ok {
			return "", nil, nil
		}
	}
	key, ok := readKeyFields(&b, plain)
	switch {
	case !ok:
		return "", nil, nil
	case plain != kind:
		return kind, append(sshString(nil, []byte(standardName(kind))), raw[4+len(name):]...), key
	case len(b) != 0:
		return "", nil, nil
	}
	return kind, key, key
}

// readKeyFields reads a plain key of kind from b, as sshd does, and returns the blob ssh-keygen
// writes for it, its standard name first. An ed25519 key is its 32 bytes; an ECDSA key its curve
// (a C string) and its point, uncompressed and on that curve; an RSA key its e and n, positive
// numbers (zeros before them taken) and n of 1024 bits at least; a security key's then its
// application (a C string). An ssh-dss key is its four numbers and an XMSS key its name and its
// key, read for their fingerprint alone (LetsIn).
func readKeyFields(b *blobReader, kind string) ([]byte, bool) {
	std := sshString(nil, []byte(standardName(kind)))
	switch kind {
	case "ed25519", "ed25519-sk":
		pk, ok := b.str()
		if !ok || len(pk) != ed25519.PublicKeySize {
			return nil, false
		}
		std = sshString(std, pk)
	case "ecdsa-nistp256", "ecdsa-nistp384", "ecdsa-nistp521", "ecdsa-sk":
		c := blobCurves[kind]
		curve, ok := b.cstr()
		point, ok2 := b.str()
		if !ok || !ok2 || string(curve) != c.name {
			return nil, false
		}
		if _, err := c.curve.NewPublicKey(point); err != nil {
			return nil, false
		}
		std = sshString(sshString(std, curve), point)
	case "rsa":
		e, ok := b.mpint()
		n, ok2 := b.mpint()
		if !ok || !ok2 || len(n) == 0 || (len(n)-1)*8+bits.Len8(n[0]) < 1024 {
			return nil, false
		}
		std = mpint(mpint(std, e), n)
	case "dsa":
		for range 4 {
			d, ok := b.mpint()
			if !ok {
				return nil, false
			}
			std = mpint(std, d)
		}
	case "xmss":
		name, ok := b.cstr()
		pk, ok2 := b.str()
		if !ok || !ok2 {
			return nil, false
		}
		std = sshString(sshString(std, name), pk)
	default:
		return nil, false
	}
	if kind == "ed25519-sk" || kind == "ecdsa-sk" {
		app, ok := b.cstr()
		if !ok {
			return nil, false
		}
		std = sshString(std, app)
	}
	return std, true
}

// blobReader reads a blob's fields in turn (readBlob), as sshd's sshbuf does.
type blobReader []byte

// str is the next string, its length first (sshbuf_get_string).
func (b *blobReader) str() ([]byte, bool) {
	if len(*b) < 4 {
		return nil, false
	}
	n := binary.BigEndian.Uint32(*b)
	if uint64(n) > uint64(len(*b)-4) {
		return nil, false
	}
	s := (*b)[4 : 4+n]
	*b = (*b)[4+n:]
	return s, true
}

// cstr is the next string read as a C string (sshbuf_get_cstring): one NUL at its end taken,
// one elsewhere no string.
func (b *blobReader) cstr() ([]byte, bool) {
	s, ok := b.str()
	if i := bytes.IndexByte(s, 0); ok && i >= 0 {
		if i != len(s)-1 {
			return nil, false
		}
		s = s[:i]
	}
	return s, ok
}

// mpint is the next number (sshbuf_get_bignum2): no more than 2048 bytes past a zero before them,
// never negative, its zeros before it taken.
func (b *blobReader) mpint() ([]byte, bool) {
	d, ok := b.str()
	switch {
	case !ok, len(d) > 2049, len(d) == 2049 && d[0] != 0, len(d) > 0 && d[0]&0x80 != 0:
		return nil, false
	}
	return bytes.TrimLeft(d, "\x00"), true
}

// mpint appends the number d (its zeros before it taken) as ssh-keygen writes it: a zero before
// it where its first bit is set, which would make it negative.
func mpint(buf, d []byte) []byte {
	if len(d) > 0 && d[0]&0x80 != 0 {
		d = append([]byte{0}, d...)
	}
	return sshString(buf, d)
}

// blobSpace is what sshd's base64 decoder (b64_pton) skips inside a key's blob besides the
// space and tab that end it: what C's isspace says.
const blobSpace = "\n\v\f\r"

// ParseAuthorizedKey reads one line as sshd does (sshkey_read, behind ssh-keygen -lf too): up to
// its first NUL, sshd reading a C string; a key from the line's start, else one after its
// options (its first field, which may quote spaces, unquoted). A blank line or a comment is nil,
// and a line read as no key an error. A key sshd reads in a form ssh-keygen does not write is
// read (Standard says which), its fingerprint the one sshd logs. What sshd checks beyond a key's
// blob (an ECDSA point's order, its options) is not read: a line whose key or options sshd
// refuses is read as its key, never the other way.
func ParseAuthorizedKey(line string) (*AuthorizedKey, error) {
	if i := strings.IndexByte(line, 0); i >= 0 {
		line = line[:i]
	}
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
// last bits, a key of the same kind (readBlob); the comment after it. nil for none.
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
	raw, err := base64.StdEncoding.Strict().DecodeString(blob.String())
	if read, _, _ := readBlob(raw); kind == "" || err != nil || read != kind {
		return nil
	}
	return &AuthorizedKey{Type: s[:sp], Blob: blob.String(), Comment: strings.TrimRight(strings.TrimLeft(rest[end:], " \t"), " \t"+blobSpace)}
}

// ReadKeys reads what KeysReadScript printed: the server's clock, then the keys file
// (ParseAuthorizedKeys); false for an answer that is none.
func ReadKeys(out string) (keys []AuthorizedKey, odd []OddLine, now Clock, ok bool) {
	first, content, _ := strings.Cut(out, "\n")
	if now, ok = readClock(first); !ok {
		return nil, nil, now, false
	}
	keys, odd = ParseAuthorizedKeys(content)
	return keys, odd, now, true
}

// ParseAuthorizedKeys reads a whole file (ParseAuthorizedKey): its keys as ssh-keygen writes
// them (Standard), and each other line that is neither blank nor a comment.
func ParseAuthorizedKeys(content string) (keys []AuthorizedKey, odd []OddLine) {
	for i, line := range strings.Split(content, "\n") {
		k, err := ParseAuthorizedKey(line)
		switch {
		case err == nil && k == nil:
		case err == nil && k.Standard():
			keys = append(keys, *k)
		default:
			odd = append(odd, OddLine{N: i + 1, ID: LineID(line), Key: k})
		}
	}
	return keys, odd
}

// OddLine is a line of an authorized_keys file that is neither blank, a comment nor a key as
// ssh-keygen writes it (ParseAuthorizedKeys): devopsy removes it by its ID alone.
type OddLine struct {
	N   int            // its number, from 1
	ID  string         // LineID
	Key *AuthorizedKey // the key sshd reads in it, in a form ssh-keygen does not write; nil for none
}

// LineID is a line's id, the start of the SHA-256 of its bytes (its newline aside) in hex: a
// line's removal finds it by the id under the keys' lock (KeysRemoveLineScript, lineIDShell),
// never by its number, which an edit meanwhile moves.
func LineID(line string) string {
	sum := sha256.Sum256([]byte(line))
	return hex.EncodeToString(sum[:])[:lineIDLen]
}

// lineIDLen is how many hex digits a LineID has.
const lineIDLen = 12

// IsLineID says whether word has a LineID's form.
func IsLineID(word string) bool {
	if len(word) != lineIDLen {
		return false
	}
	_, err := hex.DecodeString(word)
	return err == nil && strings.ToLower(word) == word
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

// KeysReadScript prints the server's clock (clockShell), then the keys of user ("" the deploy
// user), if any (ReadKeys). server is the address
// its refusal over a destroy offers the destroy by ("" for words), as the keys scripts' are.
// The deploy user's ~/.ssh/authorized_keys2, which sshd reads too unless its AuthorizedKeysFile
// says otherwise, is warned about when it holds a line neither blank nor a comment: devopsy
// neither lists nor edits it. A project user's sshd reads no file of its own home
// (AuthorizedKeysFile none, doorDropIn).
func KeysReadScript(user, server string) string {
	settle, second := "", ""
	if user != "" {
		settle = `if [ -e "$f.ending" ] || [ -e "$f.removing" ] || [ -e "$f.destroying" ]; then
` + keysLock + keysSettle(user, server) + `fi
`
	} else {
		second = `if grep -q '^[[:blank:]]*[^#[:space:]]' "$HOME/.ssh/authorized_keys2" 2>/dev/null; then
  ` + echoDetailed(report.WarnLevel, "~/.ssh/authorized_keys2 holds keys too", []string{"sshd reads that file as well, and --ssh-keys neither lists nor removes the keys in it"},
			report.Fix("on the server, move the keys into ~/.ssh/authorized_keys, then remove ~/.ssh/authorized_keys2")) + `
fi
`
	}
	return keysPrelude(user) + settle + second + clockShell + `[ ! -f "$f" ] || cat "$f"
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
// ParseAuthorizedKey reads it, step for step (keyline cutting the line at its first NUL, readKey
// as keyread, keyKind as keykind over keyTypes, readBlob's name as keyb64, keyname and keykind with short names,
// by a blob's whole quads, with no ^, which busybox's awk may lack), "" for a line that is no
// key, and keyline(line), the line up to its first NUL. A blob's text alone, never its body, is
// read: only a blob as ssh-keygen writes it is a key to devopsy, which the operator's devopsy
// checks, and a script compares a line's blob with such a blob's text. The keys' scripts find a
// key's lines by it, never by its blob's text anywhere in a line, which a quoted option may hold.
// mawk and gawk keep a NUL in a line, and the BSD awk cuts the line there.
var keyBlobAwk = `function keyline(l,   z, i) {
  z = sprintf("%c", 0)
  if (z != "" && (i = index(l, z))) l = substr(l, 1, i - 1)
  return l
}
function keykind(t, short,   s, i) {
  if (t == "" || t ~ /[ =]/) return ""
  s = "` + keyKindsAwk() + `"
  if (short && !index(s, " " t "=")) {
    s = "` + keyShortNamesAwk() + `"
    t = toupper(t)
  }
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
  if (len > 0 && by[4 + len] == 0) len--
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
  if (t == "" || !keyb64(b) || keykind(keyname(b), 1) != t) return ""
  return b
}
function keyblob(l,   i, c, q) {
  l = keyline(l)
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
func keyKindsAwk() string { return awkPairs(keyTypes) }

// keyShortNamesAwk is keyShortNames for keykind in keyBlobAwk, its short names, as keyKindsAwk.
func keyShortNamesAwk() string { return awkPairs(keyShortNames) }

// awkPairs is pairs as " name=kind" each, then a space.
func awkPairs(pairs [][2]string) string {
	s := ""
	for _, t := range pairs {
		s += " " + t[0] + "=" + t[1]
	}
	return s + " "
}

// keysAsked reads a --ssh-keys script's stdin, lines whose values the script passes on in
// "$f.in", never as an argument (a key's blob, the ways in, any number of them, would pass
// Linux's bound on one): each line named by vars read whole, its newline included, or the
// script refuses, nothing changed (exit 1). A line cut short, by a session that dropped while
// sending it, never reads as fewer ways in.
func keysAsked(vars ...string) string {
	reads := make([]string, len(vars))
	for i, v := range vars {
		reads[i] = "IFS= read -r " + v
	}
	return `if ! { ` + strings.Join(reads, " && ") + `; }; then
  ` + echoLine(report.ErrorLevel, "what devopsy sent was cut short") + `
  ` + echoLine(report.InfoLevel, "nothing changed") + `
  exit 1
fi
`
}

// awkCheck refuses an edit where the server's awk reads a NUL as a line's end (busybox's), before
// anything changes (exit 1): the scripts rewrite the file through awk, which would then split a
// line there, and its rest, which sshd never reads, could become a key's line. mawk and gawk
// keep a NUL in a line, and the BSD awk cuts the line there.
var awkCheck = `[ "$(printf 'a\000b\n' | awk 'END { print NR }')" = 1 ] || { ` + echoLine(report.ErrorLevel, "this server's awk ends a line at a NUL byte: devopsy edits keys with mawk or gawk") + `; exit 1; }
`

// tokensCheck refuses $kr_blobs, tokens read from stdin (keyToken), space-separated, when it
// holds none or what is no token, and $kr_ways when it is no tokens (exit 1): keyblob is "" for
// every line that is no key.
var tokensCheck = `case $kr_blobs in *[A-Za-z0-9+/=]*) ;; *) ` + echoLine(report.ErrorLevel, "not a public key") + `; exit 1 ;; esac
case $kr_blobs$kr_ways in *[!A-Za-z0-9+/=:\ ]*) ` + echoLine(report.ErrorLevel, "not a public key") + `; exit 1 ;; esac
`

// keysAskedAwk reads "$f.in", the first file an awk of the keys' scripts is given, as the script
// wrote it (keysAsked): the server's clock on its first line (clockShell), then the tokens its
// second line names (keyToken, or a line's numbers) in gone and expired, those of them whose
// expiry-time passed (keyexpired), and the third's that have not in way. The tokens and their
// line are checked before (tokensCheck).
const keysAskedAwk = `function keyexpired(e) {
  if (e ~ /Z$/) return substr(e, 1, length(e) - 1) + 0 < ut + 0
  return e + 0 < lt + 0
}
FNR == NR {
  if (FNR == 1) { lt = $1; ut = $2; next }
  kn = split($0, kw, " ")
  for (ki = 1; ki <= kn; ki++) {
    km = split(kw[ki], kt, ":")
    kx = 0
    for (kj = 2; kj <= km; kj++) if (keyexpired(kt[kj])) kx = 1
    if (FNR == 2) { gone[kt[1]] = 1; if (kx) expired[kt[1]] = 1 }
    else if (FNR == 3 && !kx) way[kt[1]] = 1
  }
  next
}
`

// keysClockIn writes "$f.in" for keysAskedAwk: the server's clock, then the shell words given,
// a line each, as they are.
func keysClockIn(words ...string) string {
	return `{ ` + strings.TrimSuffix(clockShell, "\n") + `; printf '%s\n' ` + strings.Join(words, " ") + `; } >"$f.in"
`
}

// KeysAddScript appends to user's keys ("" the deploy user's) the authorized_keys line on the
// second line of its stdin, its key's token on the first (KeysAddInput), as the operator's
// devopsy read it (ParseAuthorizedKey): a line the script reads another blob of (keyblob) is
// refused, and so are a key whose expiry-time passed by the server's clock and a key there
// already (exit 1). It prints the file's path, its line in the activity log written before it
// (keyLines).
func KeysAddScript(user, server string) string {
	return keysPrelude(user) + keysLock + keysSettle(user, server) + `kr_ways=
` + keysAsked("kr_blobs", "line") + tokensCheck + `[ "$(printf '%s\n' "$line" | awk '` + keyBlobAwk + `{ print keyblob($0) }')" = "${kr_blobs%%:*}" ] || { ` + echoLine(report.ErrorLevel, "not a public key") + `; exit 1; }
` + awkCheck + keysClockIn(`"$kr_blobs"`) + `if awk '` + keysAskedAwk + `END { for (b in expired) x = 1; exit !x }' "$f.in"; then
  rm -f "$f.in"
  ` + echoDetailed(report.ErrorLevel, "sshd would let no one in by the key", []string{"its expiry-time passed by the server's clock"}) + `
  exit 1
fi
if [ -f "$f" ] && awk '` + keyBlobAwk + keysAskedAwk + `(keyblob($0) in gone) { found = 1 } END { exit !found }' "$f.in" "$f"; then
  rm -f "$f.in"
  ` + echoLine(report.ErrorLevel, "that key is authorized already") + `
  exit 1
fi
rm -f "$f.in"
{ [ ! -f "$f" ] || awk 1 "$f"; printf '%s\n' "$line"; } > "$f.tmp"
mv -f "$f.tmp" "$f"
printf '%s\n' "$line" | ` + keyLines(activity.KindSSHKeyAdded, user) + `
printf '%s\n' "$f"
`
}

// KeysRemoveInput is KeysRemoveScript's stdin: the key's lines to remove (gone), then the ways in
// the operator read (WaysIn), each line their tokens (keyToken), space-separated.
func KeysRemoveInput(gone, ways []AuthorizedKey) string {
	tokens := func(keys []AuthorizedKey) string {
		t := make([]string, len(keys))
		for i, k := range keys {
			t[i] = keyToken(k)
		}
		return strings.Join(t, " ")
	}
	return tokens(gone) + "\n" + tokens(ways) + "\n"
}

// KeysAddInput is KeysAddScript's stdin for k: its token (keyToken), then its line.
func KeysAddInput(k AuthorizedKey) string {
	return keyToken(k) + "\n" + k.Line() + "\n"
}

// keyToken is k as a keys script reads it (keysAskedAwk): its blob, then each expiry-time of its
// options, a colon before each (expiry.token), which the script judges by the server's clock
// again when it acts (keyexpired): a key that expired since the operator's read is no way in.
func keyToken(k AuthorizedKey) string {
	t := k.Blob
	o, _ := parseOptions(k.Options)
	for _, e := range o.expiries {
		t += ":" + e.token()
	}
	return t
}

// KeysRemoveScript drops from user's keys ("" the deploy user's) the lines whose key is one of
// the tokens on stdin's first line (KeysRemoveInput), as sshd reads each (keyblob): none (exit
// 1). The deploy user's last way in stays (exit 1: it would lock everyone out), the ways in the
// operator read (WaysIn) on stdin's second line, each judged again by the server's clock: a key
// that is none goes whatever is left. A project user's last key goes, which is how its logins
// stop, and its sync keys with it (DoorSyncKeysFile). Any removal of a project user's key ends
// every process it runs and its linger (EndProjectUserFlag): a key removed is one no longer
// trusted, and what it may have left running, or set to start at boot, would outlive its
// logins, and keep the door by its group. Each line it drops is a line of the activity log
// (keyLines), kept before the mv and written right after it, before the end and what it prints.
func KeysRemoveScript(user, server string) string {
	last := ""
	if user == "" {
		last = `if awk '` + keysAskedAwk + `END { for (b in gone) if (b in way) x = 1; exit !x }' "$f.in" && ! ` + keysLeft(`"$f.in"`, `"$f.tmp"`) + `; then
  rm -f "$f.tmp" "$f.in" "$f.gone"
  ` + echoLine(report.ErrorLevel, "that is the last key: removing it would lock everyone out") + `
  exit 1
fi
`
	}
	return keysPrelude(user) + keysLock + keysSettle(user, server) + keysAsked("kr_blobs", "kr_ways") + tokensCheck + `[ -f "$f" ] || { ` + echoLine(report.ErrorLevel, "no authorized keys on this server") + `; exit 1; }
` + awkCheck + keysClockIn(`"$kr_blobs"`, `"$kr_ways"`) + `awk '` + keyBlobAwk + keysAskedAwk + `{ b = keyblob($0) } b != "" && (b in gone) { print keyline($0) }' "$f.in" "$f" >"$f.gone"
[ -s "$f.gone" ] || { rm -f "$f.in" "$f.gone"; ` + echoLine(report.ErrorLevel, "that key is not authorized") + `; exit 1; }
awk '` + keyBlobAwk + keysAskedAwk + `{ b = keyblob($0) } b == "" || !(b in gone)' "$f.in" "$f" > "$f.tmp"
` + last + `rm -f "$f.in"
` + keysDrop(user, server)
}

// KeysRemoveLineScript drops from user's keys ("" the deploy user's) the lines whose LineID is
// the one on stdin (lineIDShell), under the keys' lock: none (exit 1). Only a line the operator
// read as an OddLine has one asked: devopsy reads no way in there, so no guard stands, and a
// project user's goes as KeysRemoveScript's do (keysDrop). It prints the numbers of the lines it
// dropped, space-separated, on a line before the file's path. sed drops them by their numbers,
// as the shell counted them (an awk may count a line with a NUL as two records), and the file
// ends in a newline, as an awk's rewrite of it does.
func KeysRemoveLineScript(user, server string) string {
	return keysPrelude(user) + keysLock + keysSettle(user, server) + keysAsked("kr_id") + `case $kr_id in ''|*[!0-9a-f]*) ` + echoLine(report.ErrorLevel, "not a line's id") + `; exit 1 ;; esac
[ ${#kr_id} = ` + fmt.Sprint(lineIDLen) + ` ] || { ` + echoLine(report.ErrorLevel, "not a line's id") + `; exit 1; }
[ -f "$f" ] || { ` + echoLine(report.ErrorLevel, "no authorized keys on this server") + `; exit 1; }
` + lineIDShell + `kr_at=
kr_i=1
kr_n=$(wc -l <"$f")
[ -z "$(tail -c 1 "$f")" ] || kr_n=$((kr_n + 1))
while [ "$kr_i" -le "$kr_n" ]; do
  [ "$(line_id "$kr_i")" != "$kr_id" ] || kr_at="$kr_at $kr_i"
  kr_i=$((kr_i + 1))
done
[ -n "$kr_at" ] || { ` + echoLine(report.ErrorLevel, "no line of that id: it changed or went since it was listed") + `; exit 1; }
for kr_i in $kr_at; do printf '%sp\n' "$kr_i"; done >"$f.in"
sed -n -f "$f.in" "$f" >"$f.gone"
for kr_i in $kr_at; do printf '%sd\n' "$kr_i"; done >"$f.in"
sed -f "$f.in" "$f" >"$f.tmp"
[ -z "$(tail -c 1 "$f.tmp")" ] || echo >>"$f.tmp"
rm -f "$f.in"
printf '%s\n' "${kr_at# }"
` + keysDrop(user, server)
}

// lineIDShell defines line_id <n>: the LineID of line n of $f, its bytes as they are (a NUL
// included), its newline aside. Line n past the last is the last again.
var lineIDShell = `line_id() { head -n "$1" "$f" | tail -n 1 | tr -d '\n' | sha256sum | cut -c1-` + fmt.Sprint(lineIDLen) + `; }
`

// keysDrop is the end of a removal from $f, its new content in $f.tmp and the lines it drops in
// $f.gone, as they were (a NUL kept, which a shell's variable would drop): a project user's marked ending first, the move, the activity log's lines (keyLines),
// then the end of a project user's processes, and the file's path printed.
func keysDrop(user, server string) string {
	if user == "" {
		return `mv -f "$f.tmp" "$f"
` + keyLines(activity.KindSSHKeyRemoved, user) + ` <"$f.gone"
rm -f "$f.gone"
printf '%s\n' "$f"
`
	}
	// What it left running, its linger and its sync keys, which a leaked key could have added,
	// go as at --project-users remove, in one helper of devopsy's.
	return `: >"$f.ending"
mv -f "$f.tmp" "$f"
` + keyLines(activity.KindSSHKeyRemoved, user) + ` <"$f.gone"
rm -f "$f.gone"
devopsy ` + EndProjectUserFlag + ` ` + Quote(user) + ` || { ` + echoLine(report.ErrorLevel, "the key is gone, and the end of "+user+"'s processes did not complete: ask again, as any edit or listing of its keys does") + `; exit 1; }
rm -f "$f.ending"
printf '%s\n' "$f"
`
}

// WaysIn are the keys of keys sshd lets someone in by at now, the server's Clock (NoWayIn), a
// sync's key (SyncKeyID) aside, which only does its sync's requests.
func WaysIn(keys []AuthorizedKey, now Clock) []AuthorizedKey {
	var ways []AuthorizedKey
	for _, k := range keys {
		if _, sync := SyncKeyID(k); k.NoWayIn(now) == "" && !sync {
			ways = append(ways, k)
		}
	}
	return ways
}

// KeysLeft says whether file holds a way in now (WaysIn), on the server whose clock judges it: a
// key as ssh-keygen writes it (ParseAuthorizedKeys), comments, blank lines and odd lines aside (a
// commented-out key is none). keysLeft is the same test in a script, given the ways in the
// operator read (TestKeysLeftOneRule).
func KeysLeft(file string) bool {
	data, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	keys, _ := ParseAuthorizedKeys(string(data))
	return len(WaysIn(keys, ClockAt(time.Now()))) > 0
}

// keysLeft is KeysLeft in a script, in and file shell words, in the ways in the operator read
// (WaysIn) on its third line (keysAskedAwk), those whose expiry-time passed by the server's clock
// aside: the deploy user's last key's guard, under its lock, behind the operator's own check
// (sshkeys.go). A line is a way in when its blob, read by keyblob, is one of them: the awk reads
// no key's body nor its options, which the operator's devopsy did.
func keysLeft(in, file string) string {
	return `awk '` + keyBlobAwk + keysAskedAwk + `{ b = keyblob($0) } b != "" && (b in way) { found = 1 } END { exit !found }' ` + in + ` ` + file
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

// DoorRunsDir is where the door records its own processes serving the project user user, one
// file each, named by its pid and holding its start (doorRuns): the deploy user's alone, so a
// project user never names a process its end then ends.
func DoorRunsDir(user string) string {
	return filepath.Join(DoorDir(), "runs", user)
}
