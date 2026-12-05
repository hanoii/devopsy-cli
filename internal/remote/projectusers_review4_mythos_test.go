package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sshdDump104 is what sshd -T prints of the settings devopsy reads, as OpenSSH 10.4 and later
// print them, taken from OpenSSH 10.5p1 run by hand on devopsy's drop-in for a member of its
// group (sshd -T -C user=...): keywords in the capitals of sshd_config(5), where every release
// up to 10.3 printed them in lowercase. The values are as before.
const sshdDump104 = `Port 22
X11Forwarding no
PermitUserRC no
AllowTcpForwarding no
AllowAgentForwarding no
DisableForwarding yes
AllowStreamLocalForwarding no
PidFile /run/sshd.pid
AuthorizedKeysCommand ` + DoorKeysCommand + ` %u
AuthorizedKeysCommandUser deploy
AuthorizedKeysFile none
PermitTunnel no
`

// BUG (review round 4, Mythos): sshdPidFile finds sshd's pid file by a lowercase word of
// sshd -T's (sed -n 's/^pidfile //p'), and OpenSSH prints that word as "PidFile" from 10.4 on
// (upstream's "big refactor of sshd config management code": "the new configuration dump code
// emits configuration directives with capitalisation (previously they were all lowercase)";
// servconf.c's table had { "pidfile", sPidFile, ... } up to 10.3). Run by hand against
// OpenSSH 10.5p1, the read's script says "sshd none" on a host whose sshd listens behind a
// newer drop-in, and "sshd behind" once the same output is lowercased. So on such a server no
// pid file is found and every sshd reads as none listening: the setup writes the drop-in,
// reloads nothing, says nothing of it and ends on "this server is ready for project users",
// and neither --server-info nor add ever says sshd is behind its config, while the sshd that
// listens has not read the drop-in, so every project user's login is refused until someone
// reloads sshd by hand. The reboot add asked for before this branch covered that; the pid
// file is now all that says it. sshd's keywords are case-insensitive, in its files and so in
// what devopsy reads of them.
func TestDoorPiecesFindSSHDsPidFileWhateverSSHDTsCase(t *testing.T) {
	t.Parallel()
	s := DoorPiecesScript("deploy", "/opt/bin/devopsy")
	from := strings.Index(s, "\nold= mark= wrote=\n")
	if from < 0 {
		t.Fatalf("the drop-in's lines not found in the pieces script:\n%s", s)
	}
	// try is the read of a host whose sshd started an hour ago and whose sshd_config changed
	// since, then the pieces' run there, which writes the drop-in: the reloads it made.
	try := func(dump string) (DoorHost, int, string) {
		t.Helper()
		now := time.Now()
		host, bin := review3Host(t, `case $1 in -T) cat "$(dirname "$0")/sshd-T" ;; esac`, now.Add(-time.Hour))
		write(t, filepath.Join(bin, "sshd-T"), dump)
		config := filepath.Join(host, "etc/ssh/sshd_config")
		write(t, config, "Include /etc/ssh/sshd_config.d/*.conf\n")
		for file, age := range map[string]time.Duration{config: 30 * time.Minute, filepath.Join(host, "etc/ssh/sshd_config.d"): 2 * time.Hour} {
			if err := os.Chtimes(file, now.Add(-age), now.Add(-age)); err != nil {
				t.Fatal(err)
			}
		}
		h := review3Read(t, host, bin)
		c := exec.Command("sh", "-c", "set -eu\nhost_root="+host+"\n"+hostPut+doorPieceSh+s[from:])
		c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		out, _ := c.CombinedOutput()
		if _, err := os.Stat(filepath.Join(host, DoorSSHDropIn)); err != nil {
			t.Fatalf("the drop-in was not written: %v\n%s", err, out)
		}
		b, _ := os.ReadFile(filepath.Join(host, "reloads"))
		return h, strings.Count(string(b), "reload"), string(out)
	}
	// The control: the same lines in lowercase, as every OpenSSH up to 10.3 prints them.
	if h, reloads, out := try(strings.ToLower(sshdDump104)); !h.SSHDListens || !h.SSHDBehind || reloads != 1 || !strings.Contains(out, DoorSSHDReloaded+" ssh.service\n") {
		t.Fatalf("the control, sshd -T in lowercase: the read %+v, %d reloads:\n%s", h, reloads, out)
	}
	h, reloads, out := try(sshdDump104)
	if !h.SSHDListens || !h.SSHDBehind {
		t.Errorf("sshd -T names its pid file as OpenSSH 10.4 does (PidFile), and the read takes the sshd that listens behind its config for %+v", h)
	}
	if reloads != 1 || !strings.Contains(out, DoorSSHDReloaded+" ssh.service\n") {
		t.Errorf("sshd -T names its pid file as OpenSSH 10.4 does (PidFile), and the run wrote sshd's drop-in without having the sshd that listens read it (%d reloads):\n%s", reloads, out)
	}
}

// BUG (review round 4, Mythos; the same cause as the pid file's, in code main already has):
// add asks sshd -T what sshd takes for the user it just made by exact lowercase lines
// (doorSSHDTakes: grep -qx 'authorizedkeysfile none', 'authorizedkeyscommand ...', doorLoginTaken
// lowercasing each keyword), which OpenSSH 10.4 and later print capitalised (sshdDump104). Run
// by hand against OpenSSH 10.5p1 with devopsy's drop-in in force for the user, the check says
// "sshd does not take /etc/ssh/sshd_config.d/devopsy.conf for <user>, which would log in by
// its own ~/.ssh/authorized_keys" with the Include as its fix, and passes once the same output
// is lowercased. So on such a server every add fails, after the user is made, on a config that
// is right, with a fix that changes nothing. The setup's read, add's check and the firewall's
// read of sshd's ports each read sshd -T by words of their own: one reader that takes a
// keyword whatever its case serves the three. A value keeps its case: a user is another user
// in another case.
func TestDoorSSHDTakesWhateverSSHDTsCase(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		effective string
		ok        bool
	}{
		"the control, lowercase as up to OpenSSH 10.3": {strings.ToLower(sshdDump104), true},
		"capitalised as OpenSSH 10.4 and later":        {sshdDump104, true},
		// What must still refuse, in that same case.
		"no include": {strings.NewReplacer("AuthorizedKeysFile none", "AuthorizedKeysFile .ssh/authorized_keys .ssh/authorized_keys2",
			"AuthorizedKeysCommand "+DoorKeysCommand+" %u", "AuthorizedKeysCommand none", "AuthorizedKeysCommandUser deploy", "AuthorizedKeysCommandUser none").Replace(sshdDump104), false},
		"its own keys too":           {strings.Replace(sshdDump104, "AuthorizedKeysFile none", "AuthorizedKeysFile none .ssh/authorized_keys", 1), false},
		"a user in another case":     {strings.Replace(sshdDump104, "AuthorizedKeysCommandUser deploy", "AuthorizedKeysCommandUser Deploy", 1), false},
		"a command in another case":  {strings.Replace(sshdDump104, DoorKeysCommand+" %u", strings.ToUpper(DoorKeysCommand)+" %u", 1), false},
		"another value taken first":  {strings.Replace(sshdDump104, "PermitUserRC no", "PermitUserRC yes", 1), false},
		"a forwarding taken first":   {strings.Replace(sshdDump104, "AllowAgentForwarding no", "AllowAgentForwarding yes", 1), false},
		"a setting sshd never named": {strings.Replace(sshdDump104, "PermitTunnel no\n", "", 1), false},
	} {
		script := "sshd() { [ \"$1 $2\" = \"-T -C\" ] && [ \"$3\" = user=devopsy-shop,host=devopsy,addr=127.0.0.1 ] && printf '" + strings.ReplaceAll(c.effective, "%", "%%") + "'; }\nuser=devopsy-shop\n" + doorSSHDTakes("deploy")
		out, err := exec.Command("sh", "-c", script).CombinedOutput()
		if (err == nil) != c.ok {
			t.Errorf("%s: sshd takes the drop-in: %v, want %v\n%s", name, err == nil, c.ok, out)
		}
	}
}

// BUG (review round 4, Mythos; the same cause, in code main already has): the firewall's read
// takes sshd's ports from sshd -T by a lowercase word (awk '$1 == "port"'), which OpenSSH 10.4
// and later print as "Port". No port is then read, DoorListeners takes sshd for listening on
// 22, and on a server whose sshd listens on another port --server-info warns that every
// container reaches what the host listens on beyond loopback, naming sshd itself, which its
// doc comment says is never listed.
func TestFirewallReadFindsSSHDsPortsWhateverSSHDTsCase(t *testing.T) {
	t.Parallel()
	i := strings.Index(FirewallRead, "\nsshd_dump ")
	if i < 0 {
		t.Fatalf("the read of sshd's ports not found in FirewallRead:\n%s", FirewallRead)
	}
	line, _, _ := strings.Cut(FirewallRead[i+1:], "\n")
	dump := strings.Replace(sshdDump104, "Port 22\n", "Port 2222\n", 1)
	for name, d := range map[string]string{"the control, lowercase as up to OpenSSH 10.3": strings.ToLower(dump), "capitalised as OpenSSH 10.4 and later": dump} {
		out, err := exec.Command("sh", "-c", "sshd() { printf '"+strings.ReplaceAll(d, "%", "%%")+"'; }\n"+sshdDump+line).Output()
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		// FirewallRead's last two sections, as its script prints them (ss -Htlnp for the second).
		read := "# sshd ports\n" + string(out) + "# listeners\n" +
			`LISTEN 0      128          0.0.0.0:2222      0.0.0.0:*    users:(("sshd",pid=812,fd=3))` + "\n"
		if l := DoorListeners(read); len(l) != 0 {
			t.Errorf("%s: sshd's own port is listed among what containers reach on the host: %q, its ports read as %q", name, l, out)
		}
	}
}

// BUG (review round 4, Mythos): what the read says sshd refuses is the first line sshd -T
// printed (sshdPidFile's $refused), and sshd prints its notices before what it refuses: with
// an option OpenSSH dropped still in sshd_config (UsePrivilegeSeparation,
// KeyRegenerationInterval, ServerKeyBits, RSAAuthentication: a server upgraded across
// releases), every run prints "<file> line N: Deprecated option <name>" first and goes on.
// OpenSSH 10.5p1 by hand, such an option on line 1 and a bad value on line 2: "<file> line 1:
// Deprecated option UsePrivilegeSeparation", then "<file> line 2: unsupported option
// "maybe".", exit 255. devopsy then says "sshd refuses its config: /etc/ssh/sshd_config line
// 5: Deprecated option UsePrivilegeSeparation" in --server-info, in add's refusal and in the
// setup's, a line sshd takes, with "fix what sshd names" as the way out. And since the setup
// lets a refused drop-in of its own be written again only when that line names it
// (dropInRefused), a drop-in edited into a line sshd refuses is no longer replaced on such a
// server: the setup refuses every step for a line of sshd_config that refuses nothing. No one
// line is sshd's refusal by its place: round 2 left the last (it only counts the options),
// and the first is a notice here.
func TestDoorPiecesReadSaysWhatSSHDRefusesNotANoticeBeforeIt(t *testing.T) {
	t.Parallel()
	const notice = `/etc/ssh/sshd_config line 5: Deprecated option UsePrivilegeSeparation`
	const refusal = DoorSSHDropIn + ` line 9: unsupported option "maybe".`
	read := func(lines ...string) DoorHost {
		t.Helper()
		host, bin := review3Host(t, `cat "$(dirname "$0")/said" >&2; exit 255`, time.Now().Add(-time.Hour))
		write(t, filepath.Join(bin, "said"), strings.Join(lines, "\n")+"\n")
		return review3Read(t, host, bin)
	}
	// The control: what sshd refuses, alone.
	if h := read(refusal); h.SSHDRefuses != refusal {
		t.Fatalf("the control, a refusal alone, reads as %+v", h)
	}
	h := read(notice, refusal)
	if !strings.Contains(h.SSHDRefuses, `unsupported option "maybe"`) {
		t.Errorf("sshd refuses a line of the drop-in after its notice of an option it takes, and the read says it refuses %q", h.SSHDRefuses)
	}
}
