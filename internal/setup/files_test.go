package setup

import (
	"strings"
	"testing"
)

// TestSysctlText keeps the sysctl file's text: the header, then each setting at its
// minimum, as sysctl reads it.
func TestSysctlText(t *testing.T) {
	t.Parallel()
	want := "# Written by devopsy (--server-setup).\nnet.core.rmem_max = 7500000\nnet.core.wmem_max = 7500000\nnet.ipv4.ip_nonlocal_bind = 1\n"
	if got := SysctlText(); got != want {
		t.Errorf("sysctl file:\n%s\nwant:\n%s", got, want)
	}
	if got := SysctlPath("net.core.rmem_max"); got != "/proc/sys/net/core/rmem_max" {
		t.Errorf("SysctlPath: %s", got)
	}
}

// TestSysctlMet keeps a live setting raised only when lower, never lowered.
func TestSysctlMet(t *testing.T) {
	t.Parallel()
	buffer, bind := Sysctl{"net.core.rmem_max", 7500000}, Sysctl{"net.ipv4.ip_nonlocal_bind", 1}
	for _, c := range []struct {
		s    Sysctl
		live string
		want bool
	}{{buffer, "212992\n", false}, {buffer, "7499999", false}, {buffer, "7500000\n", true}, {buffer, "16777216\n", true}, {bind, "0\n", false}, {bind, "1\n", true}} {
		if got, err := c.s.Met(c.live); err != nil || got != c.want {
			t.Errorf("%s.Met(%q) = %v, %v; want %v", c.s.Key, c.live, got, err, c.want)
		}
	}
	if _, err := buffer.Met(""); err == nil {
		t.Error("an empty value read")
	}
}

// TestMountsDropInText keeps the mounts drop-in's text, the root cleaned and written as
// systemd reads it back: a separator, a quote or a backslash escaped, a % doubled.
func TestMountsDropInText(t *testing.T) {
	t.Parallel()
	for root, want := range map[string]string{
		"/srv":              `/srv`,
		"/srv/":             `/srv`,
		"/home/deploy":      `/home/deploy`,
		"/":                 `/`,
		`/mnt/a b/100%/x\y`: `/mnt/a\ b/100%%/x\\y`,
		`/mnt/"q"/'s'`:      `/mnt/\"q\"/\'s\'`,
		"/mnt/ünïcode":      "/mnt/ünïcode",
	} {
		got, err := MountsDropInText(root)
		if err != nil {
			t.Fatalf("%q: %v", root, err)
		}
		if w := "# Written by devopsy (--server-setup).\n[Unit]\nRequiresMountsFor=" + want + "\n"; got != w {
			t.Errorf("%q:\n%s\nwant:\n%s", root, got, w)
		}
	}
	for _, root := range []string{"/mnt/a\tb", "/mnt/a\nb", "/mnt/\x7f", "/mnt/\xff"} {
		if got, err := MountsDropInText(root); err == nil {
			t.Errorf("%q: %s, want an error", root, got)
		}
	}
	if !strings.HasPrefix(SysctlText(), Header+"\n") {
		t.Error("the sysctl file lacks the header")
	}
}

// TestDeployUserText keeps the deploy user's record: the header, then the user, which
// ParseDeployUser reads back; a file naming none, several or a name valid refuses is refused,
// comments, blank lines and spaces around the name read past, so a record edited by hand still
// reads.
func TestDeployUserText(t *testing.T) {
	t.Parallel()
	if got := DeployUserText("deploy"); got != "# Written by devopsy (--server-setup).\ndeploy\n" {
		t.Errorf("record: %q", got)
	}
	valid := func(s string) bool { return !strings.Contains(s, " ") }
	for text, want := range map[string]string{
		DeployUserText("deploy"):          "deploy",
		"deploy":                          "deploy",
		"# by hand\n\n  ops-1  \n# end\n": "ops-1",
		"":                                "",
		"# only a comment\n":              "",
		"deploy\nother\n":                 "",
		"two words\n":                     "",
	} {
		got, err := ParseDeployUser(text, valid)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("ParseDeployUser(%q) = %q, %v; want %q", text, got, err, want)
		}
	}
	// A refused record says what it holds instead, for W0010's detail.
	for text, want := range map[string]string{
		"# only a comment\n": "holds none",
		"deploy\nother\n":    "holds several: deploy, other",
		"two words\n":        `holds "two words"`,
	} {
		if _, err := ParseDeployUser(text, valid); err == nil || err.Error() != want {
			t.Errorf("ParseDeployUser(%q): %v, want %q", text, err, want)
		}
	}
}
