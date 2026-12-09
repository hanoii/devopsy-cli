package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// A pair's name when none is given: CI's with --restricted, its project user's CI key with
// --for too, the project user's own with --for alone, and none with neither, a name then being
// required.
func TestDefaultKeyName(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		user       string
		restricted bool
		want       string
	}{
		{"", true, "devopsy-ci"},
		{"devopsy-shop", true, "devopsy-shop-ci"},
		{"devopsy-shop", false, "devopsy-shop"},
		{"", false, ""},
	} {
		if got := defaultKeyName(c.user, c.restricted); got != c.want {
			t.Errorf("%q, restricted %v: %q, want %q", c.user, c.restricted, got, c.want)
		}
	}
}

// A CI key's default name is never a project user's login (door.IsProjectUser): that name is
// the file --ssh-config gives a project user as a person's key, and the hints of a pair made
// without a target take such a name for a project user's. Fails: devopsy-ci is project ci's
// user, devopsy-shop-ci project shop-ci's, so for a project named ci --ssh-config names CI's
// pair, made for the deploy user, in that project user's Match block (review round 1 of
// feat/ssh-setup).
func TestDefaultCIKeyNameIsNoProjectUsers(t *testing.T) {
	t.Parallel()
	for _, user := range []string{"", "devopsy-shop"} {
		if name := defaultKeyName(user, true); door.IsProjectUser(name) {
			t.Errorf("CI's default name for %q, %s, is project %s's user", user, name, door.ProjectOfUser(name))
		}
	}
}

// A person's key's comment is its name, then the login and host that made it; the name alone
// when either is missing or holds a space or a control character.
func TestKeyComment(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ login, host, want string }{
		{"me", "laptop", "devopsy-shop me@laptop"},
		{"", "laptop", "devopsy-shop"},
		{"me", "", "devopsy-shop"},
		{"m e", "laptop", "devopsy-shop"},
		{"me", "lap\ttop", "devopsy-shop"},
		{"me", "lap\x1btop", "devopsy-shop"},
	} {
		if got := keyComment("devopsy-shop", c.login, c.host); got != c.want {
			t.Errorf("%q, %q: %q, want %q", c.login, c.host, got, c.want)
		}
	}
}

// Without a target, --restricted makes CI's pair, devopsy-ci by default, without a passphrase
// and its comment the name alone; a person's pair without a terminal is made without a
// passphrase too, devopsy choosing it, its comment the name, then the login and host. The hints
// name no address: a machine's says to add it restricted, then CI's; a project user's (by its
// name) to whom its public half goes and that --ssh-config then gives the lines; the deploy
// user's that ssh offers it only when told.
func TestSSHKeysGenerateWithoutATarget(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}
	home := t.TempDir()
	out, code := runDevopsy(t, t.TempDir(), []string{"HOME=" + home}, "--ssh-keys-generate", "--restricted")
	ci := filepath.Join(home, ".ssh", "devopsy-ci")
	if code != 0 || !strings.Contains(out, "(devopsy-ci) without a passphrase: private key "+ci+",") || !strings.HasSuffix(strings.TrimSpace(readString(ci+".pub")), " devopsy-ci") ||
		!strings.HasSuffix(out, "devopsy: | authorize it on each server with --ssh-keys add "+ci+".pub --restricted, by the server's address\ndevopsy: | for CI, store the private key as a protected file variable, and give it to devopsy in the job with --ssh-option IdentityFile=\"$DEVOPSY_SSH_KEY\"\n") {
		t.Errorf("--restricted (%d):\n%s", code, out)
	}
	if err := exec.Command("ssh-keygen", "-y", "-P", "", "-f", ci).Run(); err != nil {
		t.Errorf("CI's key has a passphrase: %v", err)
	}
	host, _ := os.Hostname()
	comment := keyComment("devopsy-shop", operatorLogin(), host)
	out, code = runDevopsy(t, t.TempDir(), []string{"HOME=" + home}, "--ssh-keys-generate", "devopsy-shop")
	shop := filepath.Join(home, ".ssh", "devopsy-shop")
	if code != 0 || !strings.Contains(out, "("+comment+") without a passphrase: ") || !strings.HasSuffix(strings.TrimSpace(readString(shop+".pub")), " "+comment) ||
		!strings.HasSuffix(out, "devopsy: | its public half for whoever holds the deploy user's key to add, with --ssh-keys --for shop add "+shop+".pub, by the deploy user's address\n"+
			"devopsy: | then --ssh-config at devopsy-shop's address on that server prints the lines that give it this key\n") {
		t.Errorf("a person's, without a terminal (%d):\n%s", code, out)
	}
	// Elsewhere than --ssh-config looks: its IdentityFile line in words.
	elsewhere := filepath.Join(t.TempDir(), "k")
	out, code = runDevopsy(t, t.TempDir(), []string{"HOME=" + home}, "--ssh-keys-generate", "devopsy-shop", "--out", elsewhere)
	if code != 0 || !strings.HasSuffix(out, "devopsy: | then ssh offers it to devopsy-shop only when told: --ssh-config looks for ~/.ssh/devopsy-shop@<host> and ~/.ssh/devopsy-shop, so this one takes an IdentityFile line of its own in devopsy-shop's Match block\n") {
		t.Errorf("a project user's, elsewhere (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, t.TempDir(), []string{"HOME=" + home}, "--ssh-keys-generate", "mine")
	mine := filepath.Join(home, ".ssh", "mine")
	if code != 0 || !strings.HasSuffix(out, "devopsy: | authorize it on each server with --ssh-keys add "+mine+".pub, by the deploy user's address\n"+
		"devopsy: | ssh offers it only when told: an IdentityFile line for it under the server's Host block in ~/.ssh/config, or in this session's agent:\ndevopsy: | $ ssh-add "+mine+"\n") {
		t.Errorf("the deploy user's, without a target (%d):\n%s", code, out)
	}
	// ssh's own default file needs no telling.
	out, code = runDevopsy(t, t.TempDir(), []string{"HOME=" + home}, "--ssh-keys-generate", "me", "--out", filepath.Join(home, ".ssh", "id_ed25519"))
	if code != 0 || strings.Contains(out, "ssh-add") {
		t.Errorf("ssh's own default file (%d):\n%s", code, out)
	}
}

// At a terminal, ssh-keygen asks a person's key's passphrase itself, devopsy saying first what
// one costs, and the "made" line says nothing of it; the key then opens with that passphrase
// only. --restricted at a terminal asks nothing.
func TestSSHKeysGenerateAsksAPassphraseAtATerminal(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}
	home := t.TempDir()
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + home, "DEVOPSY_HOME=" + t.TempDir(), "NO_COLOR=1"}
	key := filepath.Join(home, ".ssh", "devopsy-shop")
	out, code := atTerminalDialog(t, home, env, []prompt{
		{"unless an agent holds it", ""},
		{"passphrase", "sesame\n"},
		{"again", "sesame\n"},
	}, "--ssh-keys-generate", "devopsy-shop")
	if code != 0 || !strings.Contains(out, "devopsy: ssh-keygen asks for its passphrase") || !strings.Contains(out, "devopsy: made SHA256:") || strings.Contains(out, "without a passphrase") {
		t.Fatalf("a person's key (%d):\n%s", code, out)
	}
	if exec.Command("ssh-keygen", "-y", "-P", "", "-f", key).Run() == nil {
		t.Errorf("the key opens without its passphrase")
	}
	if err := exec.Command("ssh-keygen", "-y", "-P", "sesame", "-f", key).Run(); err != nil {
		t.Errorf("the key does not open with its passphrase: %v", err)
	}

	out, code = atTerminalDialog(t, home, env, nil, "--ssh-keys-generate", "--restricted")
	if code != 0 || strings.Contains(out, "asks for its passphrase") || !strings.Contains(out, "(devopsy-ci) without a passphrase: ") {
		t.Errorf("--restricted (%d):\n%s", code, out)
	}
	if err := exec.Command("ssh-keygen", "-y", "-P", "", "-f", filepath.Join(home, ".ssh", "devopsy-ci")).Run(); err != nil {
		t.Errorf("CI's key has a passphrase: %v", err)
	}
}

// At a terminal a person's key's passphrase is asked for at that terminal, whatever the
// operator's askpass settings: with SSH_ASKPASS_REQUIRE=force (or prefer, on a display)
// ssh-keygen asks an askpass program instead, and takes an empty answer from one that failed or
// was cancelled without a word, which is why devopsy passes -N "" without a terminal. Fails:
// ssh-keygen runs with the operator's environment as it is, so the key is made with no
// passphrase, no prompt shown, and the "made" line says nothing of it (review round 1 of
// feat/ssh-setup).
func TestSSHKeysGenerateAsksAtTheTerminalWhateverAskpass(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}
	askpass, err := exec.LookPath("false")
	if err != nil {
		t.Skip("no false")
	}
	home := t.TempDir()
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + home, "DEVOPSY_HOME=" + t.TempDir(), "NO_COLOR=1", "SSH_ASKPASS=" + askpass, "SSH_ASKPASS_REQUIRE=force"}
	key := filepath.Join(home, ".ssh", "devopsy-shop")
	out, code := atTerminalDialog(t, home, env, []prompt{
		{"unless an agent holds it", ""},
		{"passphrase", "sesame\n"},
		{"again", "sesame\n"},
	}, "--ssh-keys-generate", "devopsy-shop")
	if code != 0 || !strings.Contains(out, "devopsy: made SHA256:") {
		t.Fatalf("a person's key, an askpass forced (%d):\n%s", code, out)
	}
	if exec.Command("ssh-keygen", "-y", "-P", "", "-f", key).Run() == nil {
		t.Errorf("the key opens without its passphrase")
	}
	if err := exec.Command("ssh-keygen", "-y", "-P", "sesame", "-f", key).Run(); err != nil {
		t.Errorf("the key does not open with its passphrase: %v", err)
	}
}

// A machine's pair made without a target says both ways to authorize it: the deploy user's
// keys, and a project user's with --for, the one a project's CI takes (defaultKeyName's
// devopsy-<project>-ci, sayAdded's hint). Fails: the hint names --ssh-keys add --restricted by
// the server's address alone, which gives a project's CI key the deploy user's login, Docker
// included (review round 1 of feat/ssh-setup).
func TestSSHKeysGenerateRestrictedWithoutATargetNamesFor(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}
	home := t.TempDir()
	out, code := runDevopsy(t, t.TempDir(), []string{"HOME=" + home}, "--ssh-keys-generate", "--restricted", "devopsy-shop-ci")
	if code != 0 || !strings.Contains(out, "(devopsy-shop-ci) without a passphrase") {
		t.Fatalf("a project's CI pair, without a target (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "--for") {
		t.Errorf("the hint names the deploy user's keys alone, never --for:\n%s", out)
	}
}

// prompt is a step of atTerminalDialog: once shows is in the output after the last step's, it
// types answer ("" types nothing).
type prompt struct{ shows, answer string }

// atTerminalDialog runs devopsy at a terminal (util-linux's script) in dir with env, typing
// each answer only once its prompt shows, unlike atTerminalRun's answers fed up front: a
// program that reads a terminal's passphrase (ssh-keygen) drops what was typed ahead of its
// prompt. Each prompt is waited for startWait at most.
func atTerminalDialog(t *testing.T, dir string, env []string, prompts []prompt, args ...string) (string, int) {
	t.Helper()
	path, err := exec.LookPath("script")
	if err != nil || runtime.GOOS != "linux" {
		t.Skip("needs util-linux's script")
	}
	words := []string{remote.Quote(binary)}
	for _, a := range args {
		words = append(words, remote.Quote(a))
	}
	cmd := exec.Command(path, "-qec", strings.Join(words, " "), "/dev/null")
	cmd.Dir, cmd.Env = dir, env
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var out strings.Builder
	cmd.Stdout = writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return out.Write(p)
	})
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// ended closes once devopsy ended and its output is whole: a prompt not there by then
	// never shows, and the dialog fails at once instead of waiting startWait for it.
	ended := make(chan struct{})
	go func() {
		cmd.Wait()
		close(ended)
	}()
	seen := 0
	for _, p := range prompts {
		deadline := time.Now().Add(startWait)
		for {
			over := false
			select {
			case <-ended:
				over = true
			default:
			}
			mu.Lock()
			i := strings.Index(out.String()[seen:], p.shows)
			got := out.String()
			mu.Unlock()
			if i >= 0 {
				seen += i + len(p.shows)
				break
			}
			if over || time.Now().After(deadline) {
				in.Close()
				<-ended
				t.Fatalf("%q never showed:\n%s", p.shows, got)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if p.answer != "" {
			if _, err := in.Write([]byte(p.answer)); err != nil {
				t.Fatal(err)
			}
		}
	}
	in.Close()
	<-ended
	mu.Lock()
	defer mu.Unlock()
	return strings.ReplaceAll(out.String(), "\r\n", "\n"), cmd.ProcessState.ExitCode()
}

// writerFunc is a function as an io.Writer.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
