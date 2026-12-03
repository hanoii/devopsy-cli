package remote

import (
	"os/exec"
	"strings"
	"testing"
)

// Each forwarding keeps a line of its own in the drop-in beside DisableForwarding, and add
// checks sshd takes every one of them: sshd before OpenSSH 10.0 still forwarded X11 and an
// agent under DisableForwarding alone, and before 10.4 a tunnel, so a line dropped as covered
// by DisableForwarding would give that forwarding back on such a server, with the drop-in and
// the check, one list, both silent about it.
func TestDoorLoginNamesEachForwarding(t *testing.T) {
	t.Parallel()
	want := []string{"PermitUserRC no", "DisableForwarding yes", "AllowAgentForwarding no", "X11Forwarding no",
		"PermitTunnel no", "AllowTcpForwarding no", "AllowStreamLocalForwarding no"}
	dropIn := doorDropIn("deploy")
	taken := "authorizedkeyscommand " + DoorKeysCommand + " %u\nauthorizedkeyscommanduser deploy\nauthorizedkeysfile none\n"
	for _, w := range want {
		taken += strings.ToLower(w) + "\n"
	}
	takes := func(effective string) bool {
		script := "sshd() { printf '" + strings.ReplaceAll(effective, "%", "%%") + "'; }\nuser=devopsy-shop\n" + doorSSHDTakes("deploy")
		return exec.Command("sh", "-c", script).Run() == nil
	}
	if !takes(taken) {
		t.Fatalf("sshd -T with every setting taken is refused")
	}
	for _, w := range want {
		if !strings.Contains(dropIn, "\t"+w+"\n") {
			t.Errorf("the drop-in has no %q:\n%s", w, dropIn)
		}
		// Another value read first for this one setting alone.
		line := strings.ToLower(w)
		other := strings.NewReplacer(" no", " yes", " yes", " no").Replace(line)
		if takes(strings.Replace(taken, line+"\n", other+"\n", 1)) {
			t.Errorf("add goes on when sshd takes %q for the user", other)
		}
	}
}
