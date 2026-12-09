package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A server goes to ssh as [user@]host, an IPv6 address without its
// brackets, after -p and its port when it names one.
func TestSSHArgs(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"vm1":                       "vm1",
		"devopsy@vm1.example.org":   "devopsy@vm1.example.org",
		"devopsy@vm1:5369":          "-p 5369 devopsy@vm1",
		"vm1:022":                   "-p 22 vm1",
		"2001:db8::1":               "2001:db8::1",
		"devopsy@::1":               "devopsy@::1",
		"devopsy@[2001:db8::1]":     "devopsy@2001:db8::1",
		"[2001:db8::1]:5369":        "-p 5369 2001:db8::1",
		"devopsy@[fe80::1%eth0]:22": "-p 22 devopsy@fe80::1%eth0",
	} {
		if got := strings.Join(SSHArgs(in), " "); got != want {
			t.Errorf("%s: %s", in, got)
		}
		if ServerError(in) != nil {
			t.Errorf("%s refused", in)
		}
	}
	// A port as ssh -G prints it, a number, which PortError compares.
	if user, host, port := SSHDestination("devopsy@[::1]:0022"); user != "devopsy" || host != "::1" || port != "22" {
		t.Errorf("SSHDestination: %q %q %q", user, host, port)
	}
}

// What a parse cannot show (TestSSHConfigAsSSHReadsIt shows the rest): the header naming the
// address as typed, its server in a parenthesis only when the address does not name it, and
// what devopsy passes itself; the comments; connection sharing commented out, with a second
// ssh -O exit for a project user's connection; no keepalive lines, which devopsy's own options
// would override; with no key file, the Match block commented out, naming the shared file; and
// a login like a project user's that is none gets no Match block.
func TestSSHConfig(t *testing.T) {
	t.Parallel()
	eff := map[string]string{"hostname": "203.0.113.5", "port": "22", "user": "devopsy"}
	got := SSHConfig(&Target{Name: "prod", Typed: "prod", Host: "devopsy-shop@vm1"}, eff, "me", keysOf("devopsy-shop@vm1", "devopsy-shop"))
	for _, want := range []string{
		"# For @prod (devopsy-shop@vm1), by devopsy --ssh-config.\n# These blocks go above any \"Host *\" in ~/.ssh/config",
		"# ClearAllForwardings=yes, ForwardAgent=no, PasswordAuthentication=no unless\n# DEVOPSY_SSH_ALLOW_PASSWORD is set, and a bound on each connection",
		"  # The login of an address that names none: the deploy user.\n  User devopsy\n",
		"  # with: ssh -O exit vm1\n  # and devopsy-shop's with: ssh -O exit devopsy-shop@vm1\n  #ControlMaster auto\n  #ControlPath ~/.ssh/cm-%C\n  #ControlPersist 10m\n",
		"\n# devopsy-shop on this server logs in with this key and no other:\n# without IdentitiesOnly ssh offers the agent's other keys too, before these.\n",
		"  IdentitiesOnly yes\n  # A key with a passphrase is asked for at every session; with this line\n  # once, and the agent keeps it.\n  #AddKeysToAgent yes\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "ServerAlive") {
		t.Errorf("keepalive lines, which devopsy's own options override:\n%s", got)
	}

	// Typed naming the server: no parenthesis; a server alone is named as it is typed. No
	// project user: one ssh -O exit, no Match block.
	for _, c := range []struct {
		t    *Target
		want string
	}{
		{&Target{Name: "prod", Typed: "devopsy@vm1:prod", Host: "devopsy@vm1"}, "# For @devopsy@vm1:prod, by"},
		{&Target{Host: "vm1"}, "# For @vm1:, by"},
		{&Target{Name: "prod", Alias: "shop-prod", Host: "devopsy@vm1"}, "# For @shop-prod (devopsy@vm1), by"},
	} {
		got := SSHConfig(c.t, eff, "me", keysOf(c.t.Host))
		if !strings.HasPrefix(got, c.want) || strings.Contains(got, "Match") || strings.Count(got, "ssh -O exit") != 1 {
			t.Errorf("%+v:\n%s", c.t, got)
		}
	}

	// No key file: the block commented out, naming the files looked for and the shared one.
	got = SSHConfig(&Target{Host: "devopsy-shop@vm1"}, eff, "me", keysOf("devopsy-shop@vm1"))
	want := "\n# No key file for devopsy-shop in ~/.ssh (devopsy-shop@vm1, devopsy-shop):\n" +
		"# a key ssh offers by itself (an agent's, ~/.ssh/id_*) needs none of this.\n" +
		"# With one in a file of its own, take the first # off each line below.\n" +
		"#Match host 203.0.113.5 user devopsy-shop\n#  IdentityFile ~/.ssh/devopsy-shop\n#  IdentitiesOnly yes\n#  #AddKeysToAgent yes\n"
	if !strings.HasSuffix(got, want) {
		t.Errorf("no key file:\n%s", got)
	}
	// Two files: these keys.
	if got := SSHConfig(&Target{Host: "devopsy-shop@vm1"}, eff, "me", keysOf("devopsy-shop@vm1", "devopsy-shop@vm1", "devopsy-shop")); !strings.Contains(got, "logs in with these keys") {
		t.Errorf("two keys:\n%s", got)
	}
	// devopsy-Shop is no project user's name: a deploy user's, its User, no Match.
	if got := SSHConfig(&Target{Host: "devopsy-Shop@vm1"}, eff, "me", keysOf("devopsy-Shop@vm1")); !strings.Contains(got, "  User devopsy-Shop\n") || strings.Contains(got, "Match") {
		t.Errorf("a name no project user's:\n%s", got)
	}
}

// The Host block's User, and the deploy user's login a hint names: the address's unless a
// project user's, even the operator's own (typed); else ssh -G's unless a project user's or
// the operator's own, which ssh gives when nothing sets one; else none.
func TestDefaultLogin(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		server, effective, want string
	}{
		{"devopsy@vm1", "other", "devopsy"},
		{"me@vm1", "other", "me"},
		{"devopsy-shop@vm1", "devopsy", "devopsy"},
		{"devopsy-shop@vm1", "me", ""},
		{"devopsy-shop@vm1", "devopsy-blog", ""},
		{"devopsy-shop@vm1", "", ""},
		{"vm1", "devopsy", "devopsy"},
		{"vm1", "devopsy-shop", ""},
		{"vm1", "me", ""},
	} {
		var eff map[string]string
		if c.effective != "" {
			eff = map[string]string{"user": c.effective}
		}
		if got := DefaultLogin(c.server, eff, "me"); got != c.want {
			t.Errorf("%s, ssh -G %q: %q, want %q", c.server, c.effective, got, c.want)
		}
	}
}

// The blocks as ssh reads them (ssh -G -F on what SSHConfig printed, as scripts are checked
// with sh -n): per address, what ssh resolves. The server named alone takes the Hostname, by
// its alias the Host block's User too, and by either no key of the Match; the project user, by
// either, its key files alone, the server's own first; -l root (--shell-host --root) the Host
// block and no Match; a zone's % single in Host and Match host, which match it, and double where
// ssh expands tokens; the port of an IPv6 address.
func TestSSHConfigAsSSHReadsIt(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("no ssh")
	}
	resolve := func(config string, args ...string) map[string][]string {
		t.Helper()
		file := filepath.Join(t.TempDir(), "config")
		if err := os.WriteFile(file, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("ssh", append([]string{"-G", "-F", file}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("ssh -G %v: %v\n%s\n%s", args, err, out, config)
		}
		m := map[string][]string{}
		for _, line := range strings.Split(string(out), "\n") {
			if k, v, ok := strings.Cut(line, " "); ok {
				m[k] = append(m[k], v)
			}
		}
		return m
	}
	keys := func(m map[string][]string) []string {
		var own []string
		for _, f := range m["identityfile"] {
			if i := strings.Index(f, ".ssh/devopsy-"); i >= 0 {
				own = append(own, f[i+len(".ssh/"):])
			}
		}
		return own
	}
	eff := map[string]string{"hostname": "203.0.113.5", "port": "22", "user": "devopsy"}

	// Nothing configured: the server's own name, no User, ssh's default login.
	bare := SSHConfig(&Target{Host: "vm1"}, map[string]string{"hostname": "vm1", "port": "22", "user": "me"}, "me", keysOf("vm1"))
	if m := resolve(bare, "vm1"); m["hostname"][0] != "vm1" || m["user"][0] == "devopsy" || len(keys(m)) != 0 {
		t.Errorf("bare: %v\n%s", m, bare)
	}

	shop := SSHConfig(&Target{Host: "devopsy-shop@vm1"}, eff, "me", keysOf("devopsy-shop@vm1", "devopsy-shop@vm1", "devopsy-shop"))
	for _, c := range []struct {
		args       []string
		user, only string
		keys       []string
	}{
		{[]string{"vm1"}, "devopsy", "no", nil},
		{[]string{"203.0.113.5"}, "", "no", nil},
		{[]string{"devopsy-shop@vm1"}, "devopsy-shop", "yes", []string{"devopsy-shop@vm1", "devopsy-shop"}},
		{[]string{"devopsy-shop@203.0.113.5"}, "devopsy-shop", "yes", []string{"devopsy-shop@vm1", "devopsy-shop"}},
		{[]string{"-l", "root", "vm1"}, "root", "no", nil},
	} {
		m := resolve(shop, c.args...)
		if m["hostname"][0] != "203.0.113.5" || c.user != "" && m["user"][0] != c.user || m["identitiesonly"][0] != c.only || strings.Join(keys(m), " ") != strings.Join(c.keys, " ") {
			t.Errorf("%v: %v\n%s", c.args, m, shop)
		}
	}
	// The commented-out block applies nothing.
	none := SSHConfig(&Target{Host: "devopsy-shop@vm1"}, eff, "me", keysOf("devopsy-shop@vm1"))
	if m := resolve(none, "devopsy-shop@vm1"); m["identitiesonly"][0] != "no" || len(keys(m)) != 0 {
		t.Errorf("commented out: %v\n%s", m, none)
	}

	// An IPv6 address with a port; a zone's %.
	v6 := SSHConfig(&Target{Host: "devopsy-shop@[2001:db8::1]:5369"}, nil, "me", keysOf("devopsy-shop@[2001:db8::1]:5369", "devopsy-shop@2001:db8::1"))
	if !strings.Contains(v6, "Host 2001:db8::1\n") || !strings.Contains(v6, "Match host 2001:db8::1 user devopsy-shop\n") {
		t.Errorf("IPv6:\n%s", v6)
	}
	if m := resolve(v6, "devopsy-shop@2001:db8::1"); m["port"][0] != "5369" || strings.Join(keys(m), " ") != "devopsy-shop@2001:db8::1" {
		t.Errorf("IPv6: %v\n%s", m, v6)
	}
	zone := SSHConfig(&Target{Host: "devopsy-shop@fe80::1%eth0"}, nil, "me", keysOf("devopsy-shop@fe80::1%eth0", "devopsy-shop@fe80::1%eth0"))
	for _, want := range []string{"Host fe80::1%eth0\n  Hostname fe80::1%%eth0\n", "Match host fe80::1%eth0 user devopsy-shop\n  IdentityFile ~/.ssh/devopsy-shop@fe80::1%%eth0\n"} {
		if !strings.Contains(zone, want) {
			t.Errorf("zone: missing %q in:\n%s", want, zone)
		}
	}
	// ssh -G shows an IdentityFile as written, and a hostname without its zone; a single % in
	// Hostname would fail it (percent_expand: unknown key).
	if m := resolve(zone, "devopsy-shop@fe80::1%eth0"); !strings.HasPrefix(m["hostname"][0], "fe80::1") || m["identitiesonly"][0] != "yes" || strings.Join(keys(m), " ") != "devopsy-shop@fe80::1%%eth0" {
		t.Errorf("zone: %v\n%s", m, zone)
	}
}

// A child's server is reached directly from the parent's: no proxies.
//
// Not parallel: it sets SSHEffective.
func TestChildAddress(t *testing.T) {
	old := SSHEffective
	defer func() { SSHEffective = old }()
	eff := map[string]string{"user": "devopsy", "hostname": "203.0.113.7", "port": "2222", "proxycommand": "none"}
	SSHEffective = func(string) (map[string]string, error) { return eff, nil }
	if u, h, p, err := ChildAddress("vm2"); err != nil || u != "devopsy" || h != "203.0.113.7" || p != "2222" {
		t.Errorf("direct: %s %s %s %v", u, h, p, err)
	}
	eff["proxyjump"] = "bastion"
	if _, _, _, err := ChildAddress("vm2"); err == nil || !strings.Contains(err.Error(), "ProxyJump") {
		t.Errorf("proxyjump: %v", err)
	}
	delete(eff, "proxyjump")
	eff["proxycommand"] = "orb ssh %h"
	if _, _, _, err := ChildAddress("vm2"); err == nil || !strings.Contains(err.Error(), "ProxyCommand") {
		t.Errorf("proxycommand: %v", err)
	}
}

// keysOf is KeysFor's answer for server, found its files there.
func keysOf(server string, found ...string) *UserKeys {
	return KeysFor(server, func([]string) []string { return found })
}
