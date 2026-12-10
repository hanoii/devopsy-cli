package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// --ssh-config through the binary, ssh -G the real one on a config of the test's own: stdout
// holds the blocks alone, and what to do next goes on stderr only when no key file was found.
// ssh -G is asked for the server without the address's login, its port kept: the deploy user
// comes from the server's own User, the port from -p. The key files are looked for by name in
// ~/.ssh, never read: none, the shared one, the server's own, both in order, and one no one may
// read still named. With ssh -G failing, the blocks come from the address alone and the hint
// naming the deploy user is in words.
func TestSSHConfigLooksForKeyFiles(t *testing.T) {
	t.Parallel()
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh")
	}
	tmp := t.TempDir()
	cfg := filepath.Join(tmp, "config")
	write(t, cfg, "Host vm1\n  Hostname 203.0.113.5\n  User devopsy\n", 0o644)
	g := filepath.Join(tmp, "gssh")
	write(t, g, "#!/bin/sh\nexec "+ssh+" -F "+cfg+" \"$@\"\n", 0o755)
	home := t.TempDir()
	run := func(sshCommand string) (string, string) {
		t.Helper()
		cmd := exec.Command(binary, "@devopsy-shop@vm1:5369:", "--ssh-config")
		cmd.Dir = tmp
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "DEVOPSY_HOME=" + t.TempDir(), "DEVOPSY_SSH_COMMAND=" + sshCommand}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("%v:\n%s%s", err, stdout.String(), stderr.String())
		}
		return stdout.String(), stderr.String()
	}

	out, said := run(g)
	if !strings.Contains(out, "Host vm1\n  Hostname 203.0.113.5\n  # The login of an address that names none: the deploy user.\n  User devopsy\n  Port 5369\n") ||
		!strings.Contains(out, "#Match host 203.0.113.5 user devopsy-shop\n#  IdentityFile ~/.ssh/devopsy-shop\n") || strings.Contains(out, "devopsy:") {
		t.Errorf("no key file, stdout:\n%s", out)
	}
	want := "devopsy: no key file for devopsy-shop in ~/.ssh (devopsy-shop@vm1, devopsy-shop): its Match block is commented out\n" +
		"devopsy: | a key ssh offers by itself (an agent's, ~/.ssh/id_*) needs no block\n" +
		"devopsy: | a pair for it, its public half added as the deploy user:\n" +
		"devopsy: | $ devopsy @devopsy@vm1:5369: --ssh-keys-generate --for shop\n" +
		"devopsy: | or a pair made without a target, its public half for whoever holds the deploy user's key to add:\n" +
		"devopsy: | $ devopsy --ssh-keys-generate devopsy-shop\n"
	if said != want {
		t.Errorf("no key file, stderr:\n%s", said)
	}

	keys := filepath.Join(home, ".ssh")
	write(t, filepath.Join(keys, "devopsy-shop"), "", 0o600)
	if out, said := run(g); !strings.Contains(out, "\nMatch host 203.0.113.5 user devopsy-shop\n  IdentityFile ~/.ssh/devopsy-shop\n  IdentitiesOnly yes\n") || said != "" {
		t.Errorf("the shared key:\n%s%s", out, said)
	}
	// The server's own first; a file no one may read is still named: it is never read.
	write(t, filepath.Join(keys, "devopsy-shop@vm1"), "", 0o000)
	if out, said := run(g); !strings.Contains(out, "user devopsy-shop\n  IdentityFile ~/.ssh/devopsy-shop@vm1\n  IdentityFile ~/.ssh/devopsy-shop\n  IdentitiesOnly yes\n") || said != "" {
		t.Errorf("both keys:\n%s%s", out, said)
	}
	if err := os.Remove(filepath.Join(keys, "devopsy-shop")); err != nil {
		t.Fatal(err)
	}
	// A directory by the name is no key file.
	if err := os.Mkdir(filepath.Join(keys, "devopsy-shop"), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, said := run(g); !strings.Contains(out, "user devopsy-shop\n  IdentityFile ~/.ssh/devopsy-shop@vm1\n  IdentitiesOnly yes\n") || said != "" {
		t.Errorf("the server's own:\n%s%s", out, said)
	}

	// ssh -G failing: the address alone, and the deploy user's login by its placeholder.
	if err := os.Chmod(filepath.Join(keys, "devopsy-shop@vm1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(keys, "devopsy-shop@vm1")); err != nil {
		t.Fatal(err)
	}
	out, said = run("false")
	if !strings.Contains(out, "Host vm1\n  Hostname vm1\n  Port 5369\n") || strings.Contains(out, "  User ") ||
		!strings.Contains(said, "devopsy: | a pair for it, its public half added as the deploy user, with the deploy user's login in place of {deploy-user}:\ndevopsy: | $ devopsy @{deploy-user}@vm1:5369: --ssh-keys-generate --for shop\n") {
		t.Errorf("ssh -G failing:\n%s%s", out, said)
	}
}
