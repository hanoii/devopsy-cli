package remote

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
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

// A NoInterrupt session killed by its cancel while its ssh had the terminal's echo off (a
// passphrase prompt, which puts it back on any signal it can catch, never on a SIGKILL) leaves
// the terminal as it was. The cancel here is a SIGTERM to the caller alone (kill <pid>), which
// its ssh never sees; the ssh is one at such a prompt.
func TestSSHCancelAtAPassphrasePromptRestoresTheTerminal(t *testing.T) {
	t.Parallel()
	scriptBin, err := exec.LookPath("script")
	if err != nil {
		t.Skip("no script(1) for a terminal")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "ssh")
	write(t, fake, "#!/bin/sh\nstty -echo </dev/tty\nexec sleep 3600\n")
	if err := os.Chmod(fake, 0o755); err != nil {
		t.Fatal(err)
	}
	// At a terminal: the helper's ssh turns the echo off, the helper alone gets SIGTERM, then
	// the terminal says whether its echo came back.
	shell := `"$PROMPT_HELPER" & pid=$!
n=0; while ! stty -a | grep -q -- ' -echo ' && [ $n -lt 600 ]; do sleep 0.05; n=$((n + 1)); done
stty -a | grep -q -- ' -echo ' && echo "at the prompt"
kill -TERM $pid; wait $pid
stty -a | grep -q -- ' -echo ' && echo "echo: off" || echo "echo: on"
stty echo`
	cmd := exec.Command(scriptBin, "-qec", shell, "/dev/null")
	if runtime.GOOS == "darwin" {
		cmd = exec.Command(scriptBin, "-q", "/dev/null", "sh", "-c", shell)
	}
	cmd.Env = append(os.Environ(), "PROMPT_HELPER="+os.Args[0], promptCancelEnv+"=h", "DEVOPSY_SSH_COMMAND="+fake)
	// A stdin that never ends: script would pass its end on to the terminal.
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(time.Minute):
		_ = cmd.Process.Kill()
		<-done
	}
	got := strings.ReplaceAll(out.String(), "\r", "")
	if !strings.Contains(got, "at the prompt") {
		t.Fatalf("the ssh never turned the echo off:\n%s", got)
	}
	if !strings.Contains(got, "echo: on") {
		t.Errorf("a session cancelled at ssh's passphrase prompt left the terminal's echo off:\n%s", got)
	}
}
