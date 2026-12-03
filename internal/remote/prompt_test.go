package remote

import (
	"context"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

// promptCancelEnv runs the test binary as promptCancelHelper, its value the session's host.
const promptCancelEnv = "DEVOPSY_TEST_PROMPT_CANCEL"

// promptCancelHelper is a caller of a NoInterrupt session whose context a SIGTERM to it alone
// cancels (interruptibleBy's, a gated session's or a forward's), and exits once it ends.
func promptCancelHelper(host string) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	_, _ = Call{Target: &Target{Host: host}, Script: "cat", Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard, NoInterrupt: true}.Run(ctx)
	os.Exit(0)
}

// Bug (review round 3): a NoInterrupt session's cancel is SIGKILL, which no ssh can act on, so
// one cancelled while ssh asks for a key's passphrase (readpassphrase, the terminal's echo off)
// leaves the operator's terminal with its echo off: the cancel of a devopsy signalled alone
// (kill <pid>), or of the push's grace once the holder ended. ssh's readpassphrase restores the
// terminal on any signal it catches (SIGTERM, the cancel before this branch, or SIGALRM, which
// no state of ssh dumps a core on); a real ssh and sshd, since only they show it.
func TestSSHCancelAtAPassphrasePromptRestoresTheTerminal(t *testing.T) {
	t.Parallel()
	scriptBin, err := exec.LookPath("script")
	if err != nil || runtime.GOOS != "linux" {
		t.Skip("needs util-linux's script")
	}
	const sshd = "/usr/sbin/sshd"
	if _, err := os.Stat(sshd); err != nil {
		t.Skip("needs sshd")
	}
	for _, bin := range []string{"ssh", "ssh-keygen"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip("needs " + bin)
		}
	}
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for key, pass := range map[string]string{"hostkey": "", "key": "a passphrase"} {
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", pass, "-f", filepath.Join(dir, key)).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v %s", err, out)
		}
	}
	pub, err := os.ReadFile(filepath.Join(dir, "key.pub"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "authorized_keys"), string(pub))
	write(t, filepath.Join(dir, "sshd_config"), "HostKey "+filepath.Join(dir, "hostkey")+"\nAuthorizedKeysFile "+filepath.Join(dir, "authorized_keys")+
		"\nStrictModes no\nUsePAM no\nPidFile none\n")
	// The server is sshd on the proxy's stdio (inetd mode): no port, no daemon.
	ssh := "ssh -F /dev/null -o " + Quote("ProxyCommand="+sshd+" -i -f "+filepath.Join(dir, "sshd_config")) +
		" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o IdentityAgent=none -o IdentitiesOnly=yes -i " + Quote(filepath.Join(dir, "key"))
	// At a terminal: the helper's ssh asks for the passphrase (the echo goes off), the helper
	// alone gets SIGTERM, then the terminal says whether its echo came back.
	shell := `"$PROMPT_HELPER" & pid=$!
n=0; while stty -a | grep -q -- ' echo ' && [ $n -lt 600 ]; do sleep 0.05; n=$((n + 1)); done
stty -a | grep -q -- ' -echo ' && echo "at the prompt"
kill -TERM $pid; wait $pid
stty -a | grep -q -- ' -echo ' && echo "echo: off" || echo "echo: on"
stty echo`
	cmd := exec.Command(scriptBin, "-qec", shell, "/dev/null")
	cmd.Env = append(os.Environ(), "PROMPT_HELPER="+os.Args[0], promptCancelEnv+"="+me.Username+"@h", "DEVOPSY_SSH_COMMAND="+ssh)
	cmd.Stdin = strings.NewReader("")
	out, _ := cmd.CombinedOutput()
	got := strings.ReplaceAll(string(out), "\r", "")
	if !strings.Contains(got, "at the prompt") {
		t.Fatalf("ssh never asked for the passphrase:\n%s", got)
	}
	if !strings.Contains(got, "echo: on") {
		t.Errorf("a session cancelled at ssh's passphrase prompt left the terminal's echo off:\n%s", got)
	}
}
