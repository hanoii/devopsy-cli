//go:build e2e

package e2e

import (
	"strings"
	"testing"
	"time"
)

// Bug (Opus review, round 1): TestDoorLoginForwardsNothing's agent check reads SSH_AUTH_SOCK in
// the project user's command, which the door's login shell never passes on whatever sshd does
// (doorShellEnv keeps no SSH_AUTH_SOCK), so it reads agent:none with the agent forwarded, and
// its control gives back no agent to show otherwise. What says sshd forwarded one is the socket
// sshd makes as the user (/tmp/ssh-*/agent.* before OpenSSH 10.1, ~/.ssh/agent/ after), which a
// process a leaked key left would find there. This fails until that check looks for the socket:
// with AllowAgentForwarding given back to the user, the socket is there and SSH_AUTH_SOCK still
// reads none.
func TestDoorLoginAgentCheckSeesTheSocket(t *testing.T) {
	user := doorUser(t, "opagent")
	session := `eval "$(ssh-agent -s)" >/dev/null && ssh -A -o BatchMode=yes ` + user + `@doorsrv 'echo "agent:${SSH_AUTH_SOCK:-none}"; find /tmp "$HOME/.ssh" -maxdepth 3 -type s -user "$(id -u)" 2>/dev/null | sed "s/^/socket:/"' 2>&1; kill "$SSH_AGENT_PID"`
	if out, code := op(t, "/", session); code != 0 || strings.Contains(out, "socket:") {
		t.Errorf("devopsy's drop-in: an agent socket for the project user (%d): %s", code, out)
	}
	reload := `sshd -t && kill -HUP "$(cat /run/sshd.pid)"`
	t.Cleanup(func() {
		doorRoot(t, "rm -f /etc/ssh/sshd_config.d/00-opagent.conf && "+reload)
		eventually(t, 10*time.Second, "sshd back after the agent given back", func() bool {
			_, code := op(t, "/", "ssh -o BatchMode=yes "+user+"@doorsrv true")
			return code == 0
		})
	})
	if out, code := doorRoot(t, "printf 'Match User "+user+"\n\tDisableForwarding no\n\tAllowAgentForwarding yes\n' >/etc/ssh/sshd_config.d/00-opagent.conf && "+reload); code != 0 {
		t.Fatalf("the agent given back (%d): %s", code, out)
	}
	var out string
	eventually(t, 10*time.Second, "an agent socket with the agent given back", func() bool {
		out, _ = op(t, "/", session)
		return strings.Contains(out, "socket:")
	})
	if strings.Contains(out, "agent:none") {
		t.Errorf("TestDoorLoginForwardsNothing's check reads agent:none with the agent forwarded: %s", out)
	}
}
