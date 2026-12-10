package remote

import (
	"bufio"
	"bytes"
	"cmp"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// SSHDestination splits a target's host (ParseServer) into ssh's user,
// host and port, the port "" for ssh's own.
func SSHDestination(server string) (user, host, port string) {
	dest, port, _ := ParseServer(server)
	if i := strings.LastIndex(dest, "@"); i >= 0 {
		return dest[:i], dest[i+1:], port
	}
	return "", dest, port
}

// SSHArgs are ssh's arguments for a server: -p and its port when it names
// one, then [user@]host, an IPv6 address without its brackets.
func SSHArgs(server string) []string {
	dest, port, ok := ParseServer(server)
	if !ok {
		return []string{server}
	}
	if port != "" {
		return []string{"-p", port, dest}
	}
	return []string{dest}
}

// ParseServer splits a server into [user@]host and its port ("" for
// none, else as a number, 022 giving 22): [user@]host, [user@]host:port,
// an IPv6 address alone ([user@]2001:db8::1) or in brackets, which a port
// needs ([user@][2001:db8::1]:port). ok is false for anything else, a
// user or host starting with - (ssh would take it for an option) or
// holding a shell's special characters included.
func ParseServer(server string) (dest, port string, ok bool) {
	user, rest := "", server
	if i := strings.LastIndex(server, "@"); i >= 0 {
		user, rest = server[:i+1], server[i+1:]
		if i == 0 {
			return "", "", false
		}
	}
	host, hasPort := rest, false
	switch {
	case strings.HasPrefix(rest, "["):
		var after string
		host, after, ok = strings.Cut(rest[1:], "]")
		if !ok || !isIPv6(host) {
			return "", "", false
		}
		if after != "" {
			if port, hasPort = strings.CutPrefix(after, ":"); !hasPort {
				return "", "", false
			}
		}
	case strings.Count(rest, ":") > 1:
		if !isIPv6(rest) {
			return "", "", false
		}
	default:
		host, port, hasPort = strings.Cut(rest, ":")
	}
	if host == "" || user != "" && !LoginName(strings.TrimSuffix(user, "@")) || strings.HasPrefix(host, "-") || hasControl(rest) ||
		strings.ContainsAny(host, "[]/"+shellSpecial) || hasPort && !validPort(port) {
		return "", "", false
	}
	if hasPort {
		n, _ := strconv.Atoi(port)
		port = strconv.Itoa(n)
	}
	return user + host, port, true
}

// LoginName says whether s is a login an address takes before its @ (ParseServer): not empty,
// not starting with - (ssh would take it for an option), and holding no @, no character of a
// shell's or an address's own, and no control character, so a command naming it parses.
func LoginName(s string) bool {
	return s != "" && !strings.HasPrefix(s, "-") && !strings.ContainsAny(s, "@[]/:"+shellSpecial) && !hasControl(s)
}

// shellSpecial are the characters no user or host holds, which a shell
// would read in a hint or a script.
const shellSpecial = " \t'\"`$\\;&|<>(){}*?!#~,="

// hasControl says whether s holds a control character, which no user, host or command to
// copy holds: a line said of it would be cut or redrawn at it.
func hasControl(s string) bool {
	return strings.ContainsFunc(s, unicode.IsControl)
}

func isIPv6(s string) bool {
	a, err := netip.ParseAddr(s)
	return err == nil && a.Is6()
}

func validPort(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n > 0 && n < 65536 && strings.Trim(s, "0123456789") == ""
}

// ServerError refuses a server ParseServer does not take (for example
// ssh://..., vm1:prod), and is nil for any other or none.
func ServerError(server string) error {
	if err := placeholderError(fmt.Sprintf("server %q:", server), server, "write"); err != nil {
		return err
	}
	if _, _, ok := ParseServer(server); ok || server == "" {
		return nil
	}
	return &report.Failure{
		Msg:      fmt.Sprintf("server %q: not [user@]host[:port]", server),
		Details:  []string{"an IPv6 address goes alone (2001:db8::1), or in brackets with a port ([2001:db8::1]:22)"},
		Remedies: []report.Remedy{report.Fix("the server as [user@]host[:port], or a Host of ~/.ssh/config")},
	}
}

// PortError refuses a server whose port ssh would not connect to, which
// ssh -G resolves to another: a -p or Port in DEVOPSY_SSH_COMMAND, whose
// options come first on the command line, and ssh keeps the first value.
// Nil for a server without a port, or when ssh -G says none.
func PortError(server string) error {
	_, port, ok := ParseServer(server)
	if !ok || port == "" {
		return nil
	}
	eff, err := SSHEffective(server)
	if err != nil || eff["port"] == "" || eff["port"] == port {
		return nil
	}
	return &report.Failure{
		Msg:      fmt.Sprintf("server %q names port %s, and ssh would connect to %s", server, port, eff["port"]),
		Details:  []string{"DEVOPSY_SSH_COMMAND's and --ssh-option's options come first, and ssh keeps the first value of each: a port there applies to every server a command reaches"},
		Remedies: []report.Remedy{report.Fix("take the port out of DEVOPSY_SSH_COMMAND or --ssh-option, or out of the server")},
	}
}

// SSHEffective is ssh's resolved configuration for a destination, ssh -G
// (through DEVOPSY_SSH_COMMAND, whose options count): read on this machine,
// it never connects. Keys are lowercase, as ssh prints them. Replaceable in
// tests.
var SSHEffective = func(dest string) (map[string]string, error) {
	// Once per destination and ssh (DEVOPSY_SSH_COMMAND, else PATH's): a
	// sync asks for its two servers' several times (the ports, sameHost,
	// ChildAddress).
	key := os.Getenv("DEVOPSY_SSH_COMMAND") + "\x00" + os.Getenv(SSHOptionsEnv) + "\x00" + os.Getenv("PATH") + "\x00" + dest
	if m, ok := sshEffective.Load(key); ok {
		return m.(map[string]string), nil
	}
	out, err := SSHCommand(append([]string{"-G"}, SSHArgs(dest)...)...).Output()
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			continue
		}
		// Repeated keys (identityfile, localforward): the first is enough here.
		if _, seen := m[k]; !seen {
			m[k] = v
		}
	}
	sshEffective.Store(key, m)
	return m, nil
}

var sshEffective sync.Map

// KeyFiles are the names in ~/.ssh a project user's key is looked for by, the server's own
// first: <user>@<host> for one server alone (host as the address names it, SSHDestination's),
// then <user>, shared across servers.
func KeyFiles(user, host string) []string { return []string{user + "@" + host, user} }

// UserKeys is what --ssh-config gives an address's project user: its login, the names in ~/.ssh
// its key is looked for by (KeyFiles), and those of them found, in that order.
type UserKeys struct {
	User         string
	Names, Found []string
}

// KeysFor is the UserKeys of server's (Target.Host) project user, found by found from the
// names; nil when the address names none (door.IsProjectUser).
func KeysFor(server string, found func(names []string) []string) *UserKeys {
	user, host, _ := SSHDestination(server)
	if !door.IsProjectUser(user) {
		return nil
	}
	names := KeyFiles(user, host)
	return &UserKeys{User: user, Names: names, Found: found(names)}
}

// Missing says that none of k's files was found, for the commented-out Match block and the
// line --ssh-config says with it.
func (k *UserKeys) Missing() string {
	return "no key file for " + k.User + " in ~/.ssh (" + strings.Join(k.Names, ", ") + ")"
}

// OfferedByItself is a key that needs no Match block, for the same two.
const OfferedByItself = "a key ssh offers by itself (ssh-agent's, ~/.ssh/id_*)"

// DefaultLogin is the login of an address on server (Target.Host) that names none: the User of
// its Host block (SSHConfig), and the deploy user's login a hint names. It is the address's own
// unless a project user's (door.IsProjectUser), written even when it is login, since it was
// typed; else ssh -G's for the server (effective, nil when it failed) unless a project user's,
// or login, the operator's own, which ssh gives when nothing sets one; else "".
func DefaultLogin(server string, effective map[string]string, login string) string {
	if user, _, _ := SSHDestination(server); user != "" && !door.IsProjectUser(user) {
		return user
	}
	if user := effective["user"]; user != "" && user != login && !door.IsProjectUser(user) {
		return user
	}
	return ""
}

// sshConfigHead says where the blocks go and what devopsy passes itself, after the line naming
// the address.
const sshConfigHead = `# These blocks go above any "Host *" in ~/.ssh/config: ssh keeps the first
# value of each setting, so a User or an IdentitiesOnly there, or at the top
# before any Host line, would win over these.
# devopsy passes these itself, whatever this file says:
# ClearAllForwardings=yes, ForwardAgent=no, PasswordAuthentication=no unless
# ` + SSHAllowPasswordEnv + ` is set, and a bound on each connection and on
# its silence.
`

// SSHConfig is the ~/.ssh/config blocks devopsy suggests for t's server: its Host block, where
// it connects from the address and effective (ssh -G's answer for the server without the
// address's login, nil when it failed), its User DefaultLogin's, then connection sharing,
// commented out; and for an address naming a project user, a Match block giving that user the
// key files found in ~/.ssh and no other key (keys, KeysFor's, nil for an address naming none),
// or with none found, the same block commented out. login is the operator's own. ssh expands
// tokens in Hostname and IdentityFile, so a % there (an IPv6 address's zone) is written %%.
func SSHConfig(t *Target, effective map[string]string, login string, keys *UserKeys) string {
	_, host, port := SSHDestination(t.Host)
	hostname := cmp.Or(effective["hostname"], host)
	port = cmp.Or(effective["port"], port)
	deploy := DefaultLogin(t.Host, effective, login)
	escape := func(s string) string { return strings.ReplaceAll(s, "%", "%%") }

	var b strings.Builder
	address := "@" + TypedAddress(t)
	if !strings.HasPrefix(TypedAddress(t), t.Host+":") {
		address += " (" + t.Host + ")"
	}
	fmt.Fprintf(&b, "# For %s, by devopsy --ssh-config.\n%s", address, sshConfigHead)
	fmt.Fprintf(&b, "Host %s\n  Hostname %s\n", host, escape(hostname))
	if deploy != "" {
		fmt.Fprintf(&b, "  # The login of an address that names none: the deploy user.\n  User %s\n", deploy)
	}
	if port != "" && port != "22" {
		fmt.Fprintf(&b, "  Port %s\n", port)
	}
	exit := "  # with: ssh -O exit " + host + "\n"
	if keys != nil {
		exit += "  # and " + keys.User + "'s with: ssh -O exit " + keys.User + "@" + host + "\n"
	}
	fmt.Fprintf(&b, `
  # Faster releases and commands: sessions reuse one open connection instead
  # of a new handshake each (seconds through a jump host or VPN; a release
  # opens several). It stays open 10 minutes after the last one; close it
%s  #ControlMaster auto
  #ControlPath ~/.ssh/cm-%%C
  #ControlPersist 10m
`, exit)
	if keys == nil {
		return b.String()
	}
	match := "Match host " + hostname + " user " + keys.User + "\n"
	if len(keys.Found) == 0 {
		fmt.Fprintf(&b, "\n# %s:\n# %s needs none of this.\n", upperFirst(keys.Missing()), OfferedByItself)
		b.WriteString("# With one in a file of its own, take the first # off each line below.\n")
		fmt.Fprintf(&b, "#%s#  IdentityFile ~/.ssh/%s\n#  IdentitiesOnly yes\n#  #AddKeysToAgent yes\n", match, escape(keys.Names[len(keys.Names)-1]))
		return b.String()
	}
	these := "this key"
	if len(keys.Found) > 1 {
		these = "these keys"
	}
	fmt.Fprintf(&b, "\n# %s on this server logs in with %s and no other:\n", keys.User, these)
	b.WriteString("# without IdentitiesOnly ssh offers the agent's other keys too.\n" + match)
	for _, k := range keys.Found {
		fmt.Fprintf(&b, "  IdentityFile ~/.ssh/%s\n", escape(k))
	}
	b.WriteString(`  IdentitiesOnly yes
  # A key with a passphrase is asked for at every session; with this line
  # once, and the agent keeps it.
  #AddKeysToAgent yes
`)
	return b.String()
}

// upperFirst is s with its first letter a capital, for a sentence that starts a comment.
func upperFirst(s string) string {
	return strings.ToUpper(s[:1]) + s[1:]
}

// ChildAddress is where a parent's server reaches a child's host for a
// sync: the user, hostname and port ssh -G gives on the operator's
// machine. A host behind a ProxyCommand or ProxyJump is out of the
// parent's reach: a relay through this machine is not supported yet.
func ChildAddress(host string) (user, hostname, port string, err error) {
	eff, err := SSHEffective(host)
	if err != nil {
		return "", "", "", fmt.Errorf("ssh -G %s: %w", host, err)
	}
	for _, k := range []string{"proxycommand", "proxyjump"} {
		if v := eff[k]; v != "" && v != "none" {
			return "", "", "", fmt.Errorf("%s is reached through a %s (%s): the parent's server cannot reach it directly; a relay through "+vocab.Operator.Noun+" is not supported yet", host, map[string]string{"proxycommand": "ProxyCommand", "proxyjump": "ProxyJump"}[k], v)
		}
	}
	user, hostname, port = eff["user"], eff["hostname"], eff["port"]
	if hostname == "" {
		return "", "", "", fmt.Errorf("ssh -G %s gives no hostname", host)
	}
	return user, hostname, port, nil
}
