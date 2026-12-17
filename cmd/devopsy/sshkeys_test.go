package main

import (
	"crypto/sha256"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// ed25519Key is an ed25519 public key's blob as authorized_keys holds it, its 32 bytes all b,
// and its fingerprint as ssh-keygen -l prints it.
func ed25519Key(b byte) (blob, fingerprint string) {
	// Each field its length in four bytes, then its bytes.
	raw := append([]byte{0, 0, 0, 11}, "ssh-ed25519"...)
	raw = append(raw, 0, 0, 0, 32)
	for range 32 {
		raw = append(raw, b)
	}
	sum := sha256.Sum256(raw)
	return base64.StdEncoding.EncodeToString(raw), "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// --ssh-keys reads a key's line as sshd does, a quoted option's \" part of its value: a .pub
// whose option quotes another key's words is added, restricted and listed as the key sshd lets
// in, never the one it quotes, which stays free to add and to remove on its own; and removing
// the key sshd reads removes that line. ssh-keygen is the oracle where there is one. The listing
// names by its number each line it reads no key in, a comment or a blank line none: a line read
// otherwise by an sshd shows.
func TestSSHKeysReadAsSSHDReads(t *testing.T) {
	t.Parallel()
	run, tmp, authorized := sshKeysServer(t)
	keep, _ := ed25519Key(1)
	real, realFP := ed25519Key(2)
	decoy, decoyFP := ed25519Key(3)
	const head = "# admin\n\nsee ssh-ed25519 junk\n"
	write(t, authorized, head+"ssh-ed25519 "+keep+" admin\n", 0o600)
	pub := filepath.Join(tmp, "quoting.pub")
	write(t, pub, `environment="NOTE=\" ssh-ed25519 `+decoy+` \" token=v" ssh-ed25519 `+real+" ci@runner\n", 0o644)
	if out, code := run("", "@prod", "--ssh-keys", "add", pub, "--restricted"); code != 0 || !strings.Contains(out, realFP) || strings.Contains(out, decoyFP) {
		t.Fatalf("add restricted (%d):\n%s", code, out)
	}
	lines := strings.Split(strings.TrimSpace(readString(authorized)), "\n")
	k, err := remote.ParseAuthorizedKey(lines[len(lines)-1])
	if err != nil || k == nil || k.Blob != real || !k.Restricted() || !strings.HasSuffix(k.Options, ",restrict") {
		t.Fatalf("its line: %q (%v)", lines[len(lines)-1], err)
	}
	if keygen, err := exec.LookPath("ssh-keygen"); err == nil {
		if out, err := exec.Command(keygen, "-lf", authorized).CombinedOutput(); err != nil || !strings.Contains(string(out), realFP) || strings.Contains(string(out), decoyFP) {
			t.Errorf("ssh-keygen reads another key (%v): %s", err, out)
		}
	}
	if out, code := run("", "@prod", "--ssh-keys"); code != 0 || !strings.Contains(out, realFP) || strings.Contains(out, decoyFP) ||
		!strings.Contains(out, "warning: line 3 of ") || strings.Count(out, "warning: ") != 1 {
		t.Errorf("list (%d):\n%s", code, out)
	}
	// The key the option quotes is no key of the file: added, then removed, alone.
	if out, code := run("ssh-ed25519 "+decoy+" other\n", "@prod", "--ssh-keys", "add", "-"); code != 0 {
		t.Fatalf("add the quoted key (%d):\n%s", code, out)
	}
	if out, code := run("", "@prod", "--ssh-keys", "remove", decoyFP); code != 0 || !strings.Contains(readString(authorized), real) || strings.Contains(readString(authorized), " other") {
		t.Fatalf("remove the quoted key (%d):\n%s\n%s", code, out, readString(authorized))
	}
	if out, code := run("", "@prod", "--ssh-keys", "remove", realFP); code != 0 || readString(authorized) != head+"ssh-ed25519 "+keep+" admin\n" {
		t.Errorf("remove the key (%d):\n%s\n%s", code, out, readString(authorized))
	}
}

// A pair's name when none is given: CI's with --restricted, its project user's CI key with
// --for too, the project user's own with --for alone, and none with neither, a name then being
// required. A CI key's name is never a project user's login (door.IsProjectUser): that is the
// file --ssh-config gives a project user as a person's key, so a project named ci would get
// CI's pair, made for the deploy user, in its project user's Match block.
func TestDefaultKeyName(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		user       string
		restricted bool
		want       string
	}{
		{"", true, "devopsy.ci"},
		{"devopsy-shop", true, "devopsy-shop.ci"},
		{"devopsy-shop", false, "devopsy-shop"},
		{"", false, ""},
	} {
		got := defaultKeyName(c.user, c.restricted)
		if got != c.want {
			t.Errorf("%q, restricted %v: %q, want %q", c.user, c.restricted, got, c.want)
		}
		if c.restricted && door.IsProjectUser(got) {
			t.Errorf("CI's default name for %q, %s, is project %s's user", c.user, got, door.ProjectOfUser(got))
		}
		if got != "" && !keyNameRe.MatchString(got) {
			t.Errorf("%q, restricted %v: %q is no name --ssh-keys-generate takes", c.user, c.restricted, got)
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

// Without a target, --restricted makes CI's pair, devopsy.ci by default, without a passphrase
// and its comment the name alone; a person's pair without a terminal is made without a
// passphrase too, devopsy choosing it, its comment the name, then the login and host. The hints
// name the server by its placeholder, each run as the deploy user. A pair
// named as a project user's (its login, or CI's name for it, devopsy-<project>.ci) goes to that
// user's keys with --for, restricted for a machine's, a person's then given its lines by
// --ssh-config; any other name goes to the deploy user's, a machine's perhaps to one project's
// CI instead, by the project's placeholder, a person's offered by ssh only when told. A machine's pair says CI's
// variable last.
func TestSSHKeysGenerateWithoutATarget(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}
	home := t.TempDir()
	out, code := runDevopsy(t, t.TempDir(), []string{"HOME=" + home}, "--ssh-keys-generate", "--restricted")
	ci := filepath.Join(home, ".ssh", "devopsy.ci")
	if code != 0 || !strings.Contains(out, "devopsy: made "+ci+" and "+ci+".pub, SHA256:") || !strings.Contains(out, " (devopsy.ci), without a passphrase\n") || !strings.HasSuffix(strings.TrimSpace(readString(ci+".pub")), " devopsy.ci") ||
		!strings.HasSuffix(out, "devopsy: | it cannot log in yet: as the deploy user, the server's admin adds the public key on each server, with the server's address in place of {server}:\ndevopsy: | $ devopsy @{server}: --ssh-keys add "+ci+".pub --restricted\n"+
			"devopsy: | or, for one project's CI, the server's admin adds it to the project user's keys instead, with the server's address in place of {server} and the project's name in place of {project}:\ndevopsy: | $ devopsy @{server}: --ssh-keys --for {project} add "+ci+".pub --restricted\ndevopsy: | for CI, store the private key as a protected file variable, and give it to devopsy in the job with --ssh-option IdentityFile=\"$DEVOPSY_SSH_KEY\"\n") {
		t.Errorf("--restricted (%d):\n%s", code, out)
	}
	if err := exec.Command("ssh-keygen", "-y", "-P", "", "-f", ci).Run(); err != nil {
		t.Errorf("CI's key has a passphrase: %v", err)
	}
	// A project's CI key, by CI's name for its user or by its user's login: that user's keys
	// alone.
	for _, name := range []string{"devopsy-shop.ci", "devopsy-shop"} {
		home := t.TempDir()
		out, code := runDevopsy(t, t.TempDir(), []string{"HOME=" + home}, "--ssh-keys-generate", "--restricted", name)
		pub := filepath.Join(home, ".ssh", name+".pub")
		if code != 0 || !strings.HasSuffix(out, "devopsy: | it cannot log in yet: as the deploy user, the server's admin adds the public key to devopsy-shop's keys, for shop's CI, with the server's address in place of {server}:\ndevopsy: | $ devopsy @{server}: --ssh-keys --for shop add "+pub+" --restricted\n"+
			"devopsy: | for CI, store the private key as a protected file variable, and give it to devopsy in the job with --ssh-option IdentityFile=\"$DEVOPSY_SSH_KEY\"\n") {
			t.Errorf("a project's CI key, %s (%d):\n%s", name, code, out)
		}
	}
	host, _ := os.Hostname()
	comment := keyComment("devopsy-shop", operatorLogin(), host)
	out, code = runDevopsy(t, t.TempDir(), []string{"HOME=" + home}, "--ssh-keys-generate", "devopsy-shop")
	shop := filepath.Join(home, ".ssh", "devopsy-shop")
	if code != 0 || !strings.Contains(out, " ("+comment+"), without a passphrase\n") || !strings.HasSuffix(strings.TrimSpace(readString(shop+".pub")), " "+comment) ||
		!strings.HasSuffix(out, "devopsy: | it cannot log in yet: as the deploy user, the server's admin adds the public key, with the server's address in place of {server}:\ndevopsy: | $ devopsy @{server}: --ssh-keys --for shop add "+shop+".pub\n"+
			"devopsy: | then, to log in as devopsy-shop with this key, print the lines for ~/.ssh/config, with the server's host in place of {host}:\ndevopsy: | $ devopsy @devopsy-shop@{host}: --ssh-config\n") {
		t.Errorf("a person's, without a terminal (%d):\n%s", code, out)
	}
	// Elsewhere than --ssh-config looks: its IdentityFile line in words.
	elsewhere := filepath.Join(t.TempDir(), "k")
	out, code = runDevopsy(t, t.TempDir(), []string{"HOME=" + home}, "--ssh-keys-generate", "devopsy-shop", "--out", elsewhere)
	if code != 0 || !strings.HasSuffix(out, "devopsy: | ssh offers it as devopsy-shop only when told: add an IdentityFile line for it to devopsy-shop's Match block, since --ssh-config looks only for ~/.ssh/devopsy-shop@{host} and ~/.ssh/devopsy-shop, with the server's host in place of {host}\n") {
		t.Errorf("a project user's, elsewhere (%d):\n%s", code, out)
	}
	out, code = runDevopsy(t, t.TempDir(), []string{"HOME=" + home}, "--ssh-keys-generate", "mine")
	mine := filepath.Join(home, ".ssh", "mine")
	if code != 0 || !strings.HasSuffix(out, "devopsy: | it cannot log in yet: as the deploy user, the server's admin adds the public key on each server, with the server's address in place of {server}:\ndevopsy: | $ devopsy @{server}: --ssh-keys add "+mine+".pub\n"+
		"devopsy: | ssh offers it only when told: add an IdentityFile line for it to the server's Host block in ~/.ssh/config, or add it to ssh-agent:\ndevopsy: | $ ssh-add "+mine+"\n") {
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
// only. It asks at that terminal whatever the operator's askpass settings: with
// SSH_ASKPASS_REQUIRE=force (or prefer, on a display) ssh-keygen would ask an askpass program
// instead, and take an empty answer from one that failed or was cancelled, the key made with no
// passphrase and no prompt shown. --restricted at a terminal asks nothing.
func TestSSHKeysGenerateAsksAPassphraseAtATerminal(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}
	askpass, err := exec.LookPath("false")
	if err != nil {
		t.Skip("no false")
	}
	var home string
	var env []string
	for _, extra := range [][]string{nil, {"SSH_ASKPASS=" + askpass, "SSH_ASKPASS_REQUIRE=force"}} {
		home = t.TempDir()
		env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + home, "DEVOPSY_HOME=" + t.TempDir(), "NO_COLOR=1"}, extra...)
		key := filepath.Join(home, ".ssh", "devopsy-shop")
		out, code := atTerminalDialog(t, home, env, []prompt{
			{"unless ssh-agent holds the key", ""},
			{"passphrase", "sesame\n"},
			{"again", "sesame\n"},
		}, "--ssh-keys-generate", "devopsy-shop")
		if code != 0 || !strings.Contains(out, "devopsy: ssh-keygen asks for the key's passphrase") || !strings.Contains(out, "devopsy: made "+key+" and "+key+".pub, SHA256:") || strings.Contains(out, "without a passphrase") {
			t.Fatalf("a person's key, with %q (%d):\n%s", extra, code, out)
		}
		if exec.Command("ssh-keygen", "-y", "-P", "", "-f", key).Run() == nil {
			t.Errorf("with %q, the key opens without its passphrase", extra)
		}
		if err := exec.Command("ssh-keygen", "-y", "-P", "sesame", "-f", key).Run(); err != nil {
			t.Errorf("with %q, the key does not open with its passphrase: %v", extra, err)
		}
	}

	out, code := atTerminalDialog(t, home, env, nil, "--ssh-keys-generate", "--restricted")
	if code != 0 || strings.Contains(out, "asks for the key's passphrase") || !strings.Contains(out, " (devopsy.ci), without a passphrase\n") {
		t.Errorf("--restricted (%d):\n%s", code, out)
	}
	if err := exec.Command("ssh-keygen", "-y", "-P", "", "-f", filepath.Join(home, ".ssh", "devopsy.ci")).Run(); err != nil {
		t.Errorf("CI's key has a passphrase: %v", err)
	}
}

// A pair made never costs another its private key: a name takes a dot, so one could end in
// .pub, the file ssh-keygen writes the public half of the pair named without it to, asking
// nothing, the "exists" check looking only at the private key's own path. That name is refused,
// and nothing made; were it taken, the pair made under it must outlive the next.
func TestSSHKeysGenerateKeepsAPairNamedPub(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}
	home := t.TempDir()
	first := filepath.Join(home, ".ssh", "mine.pub")
	out, code := runDevopsy(t, t.TempDir(), []string{"HOME=" + home}, "--ssh-keys-generate", "mine.pub")
	if code != 0 {
		// Refused: nothing made.
		if _, err := os.Lstat(first); err == nil {
			t.Errorf("mine.pub refused (%d) and made all the same:\n%s", code, out)
		}
		return
	}
	if err := exec.Command("ssh-keygen", "-y", "-P", "", "-f", first).Run(); err != nil {
		t.Fatalf("mine.pub's private key does not open: %v\n%s", err, out)
	}
	out, code = runDevopsy(t, t.TempDir(), []string{"HOME=" + home}, "--ssh-keys-generate", "mine")
	if err := exec.Command("ssh-keygen", "-y", "-P", "", "-f", first).Run(); err != nil {
		t.Errorf("mine.pub's private key is gone once mine was made (%d): %v\n%s", code, err, out)
	}
}
