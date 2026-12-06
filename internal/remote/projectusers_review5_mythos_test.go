package remote

import (
	"os"
	"path/filepath"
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

// BUG (review 5): the try keeps the drop-in there before only when its path leads to a file
// ([ -e ]), so a link to nothing, which sshd refuses its config for (checked on OpenSSH 10.0:
// "No such file or directory"), is not kept: the try writes devopsy's drop-in over it, and its
// put-back removes that, the link gone, while it says devopsy changed nothing where sshd
// refuses another file too. A link that leads to a file comes back as a copy
// (TestDoorDropInPutBackKeepsALinkALink), by the same following of the link.
func TestDoorDropInTryPutsBackALinkToNothing(t *testing.T) {
	t.Parallel()
	host, bin := sshdHost(t, refusesAnotherFile, time.Now().Add(-time.Hour))
	if err := os.MkdirAll(filepath.Join(host, "run", "sshd"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The admin's drop-in, a link whose file is gone.
	const link = "../site/devopsy.conf"
	drop := filepath.Join(host, DoorSSHDropIn)
	if err := os.Symlink(link, drop); err != nil {
		t.Fatal(err)
	}
	out, code := tryRun(t, host, bin)
	// The control: sshd refused with devopsy's drop-in too, and the try said it changed nothing.
	if code != RootSaid || !strings.Contains(out, "devopsy changed nothing") {
		t.Fatalf("the try, sshd refusing another file (%d):\n%s", code, out)
	}
	if got, err := os.Readlink(drop); err != nil || got != link {
		t.Errorf("the try said devopsy changed nothing, and the drop-in there before, a link to %s, is %q (%v):\n%s", link, got, err, out)
	}
}
