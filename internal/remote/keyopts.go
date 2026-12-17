package remote

import (
	"strconv"
	"strings"
	"time"
)

// Clock is a server's time as sshd judges a key's expiry-time by it (auth_authorise_keyopts):
// its wall clock in the server's zone and in UTC, YYYYMMDDHHMMSS each. An expiry-time is the
// server's wall clock, or UTC with a Z, so only the server's clock judges it, never the
// operator's. The zero Clock judges no expiry.
type Clock struct{ Local, UTC string }

// clockLayout is a Clock's form, as date +%Y%m%d%H%M%S writes it.
const clockLayout = "20060102150405"

// ClockAt is t as a Clock: its wall clock in its zone and in UTC.
func ClockAt(t time.Time) Clock {
	return Clock{Local: t.Format(clockLayout), UTC: t.UTC().Format(clockLayout)}
}

// clockShell prints the server's Clock on one line, its wall clock then UTC (readClock).
const clockShell = `printf '%s %s\n' "$(date +%Y%m%d%H%M%S)" "$(date -u +%Y%m%d%H%M%S)"
`

// readClock is the Clock a line of clockShell's says, false for a line that is none.
func readClock(line string) (Clock, bool) {
	f := strings.Fields(line)
	if len(f) != 2 || !isClock(f[0]) || !isClock(f[1]) {
		return Clock{}, false
	}
	return Clock{Local: f[0], UTC: f[1]}, true
}

// isClock says whether s has a Clock's form: 14 digits.
func isClock(s string) bool {
	return len(s) == len(clockLayout) && strings.Trim(s, "0123456789") == ""
}

// expiry is an expiry-time as sshd reads it (parse_absolute_time): its wall clock, normalized as
// mktime normalizes it, YYYYMMDDHHMMSS, and whether it is UTC's (a Z or UTC after it).
type expiry struct {
	wall string
	utc  bool
}

// passed says whether e passed at now, as sshd decides it, the expiry before now to the second;
// never at the zero Clock. sshd takes a wall clock in the server's zone as standard time
// (mktime with no daylight saving), so under daylight saving it expires an hour after this says.
func (e expiry) passed(now Clock) bool {
	at := now.Local
	if e.utc {
		at = now.UTC
	}
	return at != "" && e.wall < at
}

// token is e as a script reads it beside a blob (keyexpired): its wall clock, then Z for UTC's.
func (e expiry) token() string {
	if e.utc {
		return e.wall + "Z"
	}
	return e.wall
}

// parseExpiry reads an expiry-time's value as sshd does (parse_absolute_time): YYYYMMDD,
// YYYYMMDDHHMM or YYYYMMDDHHMMSS, digits only, with Z or UTC after it in any case for UTC, each
// field in strptime's range (a day up to 31 in any month, a second up to 61), the time after
// 1970's start. A field with a space or a sign before it, which glibc's strptime takes too, is
// read as none: a line sshd takes is then one devopsy says it refuses, never the other way.
func parseExpiry(v string) (expiry, bool) {
	var e expiry
	switch u := strings.ToUpper(v); {
	case len(v) > 1 && strings.HasSuffix(u, "Z"):
		v, e.utc = v[:len(v)-1], true
	case len(v) > 3 && strings.HasSuffix(u, "UTC"):
		v, e.utc = v[:len(v)-3], true
	}
	if (len(v) != 8 && len(v) != 12 && len(v) != 14) || strings.Trim(v, "0123456789") != "" {
		return e, false
	}
	n := func(from, to int) int {
		if to > len(v) {
			return 0
		}
		d, _ := strconv.Atoi(v[from:to])
		return d
	}
	y, mo, d, h, mi, s := n(0, 4), n(4, 6), n(6, 8), n(8, 10), n(10, 12), n(12, 14)
	if y < 1970 || mo < 1 || mo > 12 || d < 1 || d > 31 || h > 23 || mi > 59 || s > 61 {
		return e, false
	}
	t := time.Date(y, time.Month(mo), d, h, mi, s, 0, time.UTC)
	if e.utc && t.Unix() <= 0 {
		return e, false
	}
	e.wall = t.Format(clockLayout)
	return e, true
}

// keyOptions is what sshd reads in a key's options that decides whether it lets anyone in by
// the line (parseOptions).
type keyOptions struct {
	certAuthority bool
	principals    bool
	expiries      []expiry
}

// keyFlags are sshd's options with no value (sshauthopt_parse's opt_flag), in the order it tries
// them, each with whether a no- before it is read too.
var keyFlags = []struct {
	name   string
	negate bool
}{{"restrict", false}, {"cert-authority", false}, {"port-forwarding", true}, {"agent-forwarding", true}, {"x11-forwarding", true}, {"touch-required", true}, {"verify-required", true}, {"pty", true}, {"user-rc", true}}

// keyValued are sshd's options with a quoted value (opt_match, opt_dequote), in its order.
var keyValued = []string{"command", "principals", "from", "expiry-time", "environment", "permitopen", "permitlisten", "tunnel"}

// keyOptionsMax are sshd's bounds on how many environment and permit options a line holds
// (SSH_AUTHOPT_ENV_MAX, SSH_AUTHOPT_PERMIT_MAX): one past them refuses the line.
const (
	keyEnvMax    = 1024
	keyPermitMax = 4096
)

// parseOptions reads a key's options as sshd does (sshauthopt_parse): a closed list of names in
// any case, each a flag (keyFlags, a no- before one that takes it) or a name= with a quoted
// value (keyValued, \" a quote within it), checked as sshd checks it, then a comma or their
// end; a comma at their end or one after another passes, as in sshd. It returns why sshd
// refuses them, "" for none. A permit's port by a service's name is read as none, sshd's
// /etc/services being the server's: a line sshd takes is then one devopsy says it refuses,
// never the other way.
func parseOptions(opts string) (keyOptions, string) {
	var o keyOptions
	seen := map[string]bool{}
	envs := map[string]bool{}
	permits := map[string]int{}
	for p := 0; p < len(opts); {
		start, matched := p, false
		for _, f := range keyFlags {
			r := opts[p:]
			if f.negate && hasPrefixFold(r, "no-") {
				r = r[3:]
			}
			if hasPrefixFold(r, f.name) {
				p += len(opts[p:]) - len(r) + len(f.name)
				o.certAuthority = o.certAuthority || (f.name == "cert-authority")
				matched = true
				break
			}
		}
		for _, name := range keyValued {
			if matched || !hasPrefixFold(opts[p:], name+"=") {
				continue
			}
			matched = true
			v, n, ok := dequote(opts[p+len(name)+1:])
			if !ok {
				return o, name + "= needs a value in quotes"
			}
			p += len(name) + 1 + n
			switch name {
			case "command", "principals", "from":
				if seen[name] {
					return o, name + "= appears twice"
				}
				seen[name] = true
				o.principals = o.principals || name == "principals"
			case "expiry-time":
				e, ok := parseExpiry(v)
				if !ok {
					return o, "expiry-time=" + strconv.Quote(v) + " is not a time sshd reads"
				}
				o.expiries = append(o.expiries, e)
			case "environment":
				if len(envs) > keyEnvMax {
					return o, "environment= appears more than " + strconv.Itoa(keyEnvMax) + " times"
				}
				name, _, ok := strings.Cut(v, "=")
				if !ok || name == "" || strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_") != "" {
					return o, "environment=" + strconv.Quote(v) + " is not a variable sshd reads"
				}
				envs[name] = true
			case "permitopen", "permitlisten":
				if permits[name] > keyPermitMax {
					return o, name + "= appears more than " + strconv.Itoa(keyPermitMax) + " times"
				}
				permits[name]++
				if !permitValue(v, name == "permitlisten") {
					return o, name + "=" + strconv.Quote(v) + " is not a host and port sshd reads"
				}
			case "tunnel":
				if !strings.EqualFold(v, "any") && !strtonum(v, 0x7fffffff-2) {
					return o, "tunnel=" + strconv.Quote(v) + " is not a device sshd reads"
				}
			}
		}
		if p == len(opts) {
			break
		}
		if opts[p] != ',' {
			word := opts[start:]
			if ends := unquoted(word, func(c byte) bool { return c == ',' }); len(ends) > 0 {
				word = word[:ends[0]]
			}
			return o, word + " is not an option sshd knows"
		}
		p++
	}
	if o.principals && !o.certAuthority {
		return o, "principals= is only for a cert-authority line"
	}
	return o, ""
}

// hasPrefixFold says whether s starts with prefix in any ASCII case, as strncasecmp.
func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// dequote reads a quoted value at the start of s as sshd does (opt_dequote): a quote, the value,
// in which \" is a quote, then a quote; the value and how many bytes of s it took, false for
// none.
func dequote(s string) (string, int, bool) {
	if s == "" || s[0] != '"' {
		return "", 0, false
	}
	var v strings.Builder
	for i := 1; i < len(s); i++ {
		switch {
		case s[i] == '\\' && i+1 < len(s) && s[i+1] == '"':
			v.WriteByte('"')
			i++
		case s[i] == '"':
			return v.String(), i + 1, true
		default:
			v.WriteByte(s[i])
		}
	}
	return "", 0, false
}

// permitValue says whether sshd reads v as a permitopen's or a permitlisten's host and port
// (handle_permit): a host, in brackets or up to a colon or a slash, then a port, * or a number
// from 1 to 65535; a permitlisten's port alone is any host's.
func permitValue(v string, listen bool) bool {
	if listen && !strings.Contains(v, ":") {
		v = "*:" + v
	}
	host, port := v, ""
	if strings.HasPrefix(v, "[") {
		i := strings.IndexByte(v, ']')
		if i < 0 {
			return false
		}
		host, port = v[:i+1], v[i+1:]
		if port == "" {
			return false
		}
		if port[0] != ':' && port[0] != '/' {
			return false
		}
		port = port[1:]
	} else {
		i := strings.IndexAny(v, ":/")
		if i < 0 {
			return false
		}
		host, port = v[:i], v[i+1:]
	}
	return len(host) < 1025 && (port == "*" || (strtonum(port, 65535) && strings.TrimLeft(strings.TrimLeft(port, " \t\n\v\f\r+-"), "0") != ""))
}

// strtonum says whether s is a number from 0 to max as OpenSSH's strtonum reads it (strtoll in
// base 10: spaces and a sign before it, digits only after).
func strtonum(s string, max int64) bool {
	s = strings.TrimLeft(s, " \t\n\v\f\r")
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(strings.TrimPrefix(s, "-"), "+")
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if neg {
		return err == nil && n == 0
	}
	return err == nil && n <= max
}
