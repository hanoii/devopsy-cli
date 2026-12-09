//go:build e2e

package e2e

import (
	"strings"
	"testing"
)

// sshConfigKey is the pair TestSSHConfigGivesAProjectUserItsKey makes in the operator's ~/.ssh,
// where --ssh-config looks for it: ssh's ~ is its passwd entry's home, whatever HOME says.
// resetLane removes it too.
const sshConfigKey = "/root/.ssh/devopsy-sshcfg"

// What only a real ssh and sshd show: a project user's session through the blocks --ssh-config
// prints takes the key its Match block names and no other (the operator's own default key, not
// authorized for that user, is never offered), and ssh says nothing of a missing identity. The
// control, the same block naming a missing file first, makes ssh say "no such identity" at the
// session, which is why --ssh-config names only the files there.
func TestSSHConfigGivesAProjectUserItsKey(t *testing.T) {
	doorServer(t)
	user := "devopsy-sshcfg"
	t.Cleanup(func() { op(t, "/", "rm -f "+sshConfigKey+" "+sshConfigKey+".pub /tmp/sshcfg-*") })
	if out, code := op(t, "/", "devopsy @devopsy@doorsrv: --project-users add sshcfg 2>&1 && devopsy @devopsy@doorsrv: --ssh-keys-generate --for sshcfg 2>&1"); code != 0 || !strings.Contains(out, "private key "+sshConfigKey+",") {
		t.Fatalf("a project user and its pair (%d): %s", code, out)
	}
	// The blocks alone on stdout, then a Host * after them, as the operator's config would have.
	out, code := op(t, "/", "devopsy @"+user+"@doorsrv: --ssh-config >/tmp/sshcfg-config && printf 'Host *\\n  StrictHostKeyChecking accept-new\\n' >>/tmp/sshcfg-config && cat /tmp/sshcfg-config")
	if code != 0 || !strings.Contains(out, "Match host doorsrv user "+user+"\n  IdentityFile ~/.ssh/"+user+"\n  IdentitiesOnly yes\n") {
		t.Fatalf("--ssh-config (%d): %s", code, out)
	}
	// A session through it, by devopsy: its key, and no word of a missing identity. The server
	// answers a project user's --ssh-keys with its refusal, so the session reached it.
	out, code = op(t, "/", "DEVOPSY_SSH_COMMAND='ssh -F /tmp/sshcfg-config' devopsy @"+user+"@doorsrv: --ssh-keys --for sshcfg 2>&1")
	if code != 1 || !strings.Contains(out, user+" is a project user") || strings.Contains(out, "no such identity") {
		t.Errorf("a session through the printed blocks (%d): %s", code, out)
	}
	// Without the blocks, the operator's own key alone: refused, so the session above took the
	// Match's key.
	if out, code := op(t, "/", "ssh -o BatchMode=yes -o IdentitiesOnly=yes -i /root/.ssh/id_ed25519 "+user+"@doorsrv true 2>&1"); code == 0 {
		t.Errorf("the operator's own key let in as %s: %s", user, out)
	}
	// The control: a missing file named first, ssh says so at the session, through devopsy as
	// above, and still logs in: the absence above is of a line devopsy shows.
	out, code = op(t, "/", "sed 's|^  IdentityFile ~/.ssh/"+user+"$|  IdentityFile ~/.ssh/"+user+"-missing\\n&|' /tmp/sshcfg-config >/tmp/sshcfg-missing && grep -c IdentityFile /tmp/sshcfg-missing && DEVOPSY_SSH_COMMAND='ssh -F /tmp/sshcfg-missing' devopsy @"+user+"@doorsrv: --ssh-keys --for sshcfg 2>&1")
	if code != 1 || !strings.Contains(out, user+" is a project user") || !strings.Contains(out, "no such identity: /root/.ssh/"+user+"-missing") {
		t.Errorf("a missing file named first (%d): %s", code, out)
	}
}
