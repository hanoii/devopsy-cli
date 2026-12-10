package setup

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Header is the first line of every file devopsy writes whole, each at a path of its
// own; devopsy writes or removes no other file.
const Header = "# Written by devopsy (--server-setup)."

// SysctlFile sets the kernel settings at every boot.
const SysctlFile = "/etc/sysctl.d/90-devopsy-net.conf"

// A Sysctl is a kernel setting devopsy wants at Min or more: a lower live value is
// raised, a higher one never lowered.
type Sysctl struct {
	Key string
	Min int64
}

// Sysctls are the kernel settings, in SysctlFile's order:
//   - the socket buffers' maximum, at what a QUIC connection asks for, which runs on the
//     kernel's default with a warning otherwise;
//   - binding an IPv4 address the host does not have yet, so a container published on one
//     (a private network's, a VPN's) starts with Docker at boot, the address coming up
//     after: Docker never starts again a container whose start failed.
var Sysctls = []Sysctl{
	{"net.core.rmem_max", 7500000},
	{"net.core.wmem_max", 7500000},
	{"net.ipv4.ip_nonlocal_bind", 1},
}

// SysctlText is SysctlFile's text.
func SysctlText() string {
	s := Header + "\n"
	for _, c := range Sysctls {
		s += c.Key + " = " + strconv.FormatInt(c.Min, 10) + "\n"
	}
	return s
}

// SysctlPath is key's file under /proc/sys.
func SysctlPath(key string) string {
	return "/proc/sys/" + strings.ReplaceAll(key, ".", "/")
}

// Met reports whether a live value (a /proc/sys file's text) is c.Min or more.
func (c Sysctl) Met(live string) (bool, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(live), 10, 64)
	if err != nil {
		return false, err
	}
	return n >= c.Min, nil
}

// MountsDropIn makes Docker wait at boot for the release root's mounts, and the door's
// space's: containers started before them write their bind mounts to the disk under them.
const MountsDropIn = "/etc/systemd/system/docker.service.d/devopsy-mounts.conf"

// MountsDropInText is MountsDropIn's text for paths (the release root, then the door's space
// where there is one), whatever they are on: on / the dependency is -.mount, always there. A
// path systemd cannot read in a unit file (a control character, not UTF-8) is an error.
func MountsDropInText(paths ...string) (string, error) {
	words := make([]string, len(paths))
	for i, root := range paths {
		p, err := systemdPath(filepath.Clean(root))
		if err != nil {
			return "", err
		}
		words[i] = p
	}
	return Header + "\n[Unit]\nRequiresMountsFor=" + strings.Join(words, " ") + "\n", nil
}

// systemdPath is p as a unit file's path list takes it, read back as p: a separator, a
// quote or a backslash escaped by a backslash, a % doubled, since systemd splits the
// value into words, unquoting them, then expands specifiers.
func systemdPath(p string) (string, error) {
	if !utf8.ValidString(p) {
		return "", fmt.Errorf("%q: not UTF-8, which a unit file must be", p)
	}
	var b strings.Builder
	for _, r := range p {
		switch {
		case r < 0x20 || r == 0x7f:
			return "", fmt.Errorf("%q: a control character, which a unit file cannot hold", p)
		case r == '%':
			b.WriteString("%%")
		case r == ' ' || r == '\\' || r == '"' || r == '\'':
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String(), nil
}
