package remote

import (
	"strings"
	"testing"
	"time"
)

// BUG (review 5): what sshd said refusing its config is kept as its first five lines, and sshd
// says its notices as it parses, before the refusal that ends it: an sshd_config kept through
// upgrades still holds the five options OpenSSH dropped in 7.4 and 7.5, each noted on every run,
// so a refusal after them (a bad line at the end of sshd_config, or in a file included below
// them) is cut, and --server-info, add and the setup say sshd refuses its config with five
// deprecation notices and no refusal. Round 4 found one notice taken for the refusal by its
// place, the first line; five lines move the place, and the refusal is still told by it.
func TestDoorPiecesReadSaysSSHDsRefusalAfterItsNotices(t *testing.T) {
	t.Parallel()
	// As OpenSSH 10.0 says them, checked on Debian 13: the notices on parsing, then each bad
	// option and their count.
	notices := []string{
		"/etc/ssh/sshd_config line 16: Deprecated option KeyRegenerationInterval",
		"/etc/ssh/sshd_config line 17: Deprecated option ServerKeyBits",
		"/etc/ssh/sshd_config line 31: Deprecated option RSAAuthentication",
		"/etc/ssh/sshd_config line 38: Deprecated option RhostsRSAAuthentication",
		"/etc/ssh/sshd_config line 62: Deprecated option UsePrivilegeSeparation",
	}
	const refusal = "/etc/ssh/sshd_config: line 90: Bad configuration option: Bogus"
	for name, n := range map[string]int{"the control, four notices": 4, "five notices": 5} {
		said := strings.Join(append(append([]string{}, notices[:n]...), refusal, "/etc/ssh/sshd_config: terminating, 1 bad configuration options"), `\r\n`)
		host, bin := sshdHost(t, `printf '`+said+`\r\n' >&2; exit 255`, time.Now().Add(-time.Hour))
		got := sshdRead(t, host, bin)
		// The control: sshd's failure reads as a refusal.
		if got.SSHDRefuses == "" || got.SSHDListens {
			t.Fatalf("%s: a config sshd refuses reads as %+v", name, got)
		}
		if !strings.Contains(got.SSHDRefuses, refusal) {
			t.Errorf("%s: what sshd refuses is not in what devopsy says it said: %q", name, got.SSHDRefuses)
		}
	}
}
