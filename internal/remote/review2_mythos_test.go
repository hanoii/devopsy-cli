package remote

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Review round 2 of feat/activity-access, the Mythos reviewer's: each test here fails, and
// proves the bug its comment names.

// Bug: sshd skips white space inside a key's blob (its base64 decoder, b64_pton, skips whatever
// isspace says: a vertical tab, a form feed, a CR), so a line whose blob holds one lets its key
// in (sshd 10.0 logs in by it, tried, and ssh-keygen -lf reads it). The one reader of a key's
// line reads it as no key: Go's base64 skips only CR and LF, and keyblob gives the blob with the
// byte in it. Such a line in the deploy user's authorized_keys is a way in --ssh-keys neither
// lists nor removes, as a line whose type is rsa-sha2-512 is, and the fix's upgrade step, which
// finds the keys the old reader added wrongly by listing them, misses one whose real key is
// written so, the old add never having read that part of the line.
func TestReview2MythosBlobReadAsSSHDDecodesIt(t *testing.T) {
	t.Parallel()
	const ed = "AAAAC3NzaC1lZDI1NTE5AAAAIAT9Yfer/06vbL5hQlTJDcl3DQt7CM0AclRLnutAwbFK"
	want, _ := AuthorizedKey{Blob: ed}.Fingerprint()
	keygen, _ := exec.LookPath("ssh-keygen")
	for name, line := range map[string]string{
		"a vertical tab": "ssh-ed25519 " + ed[:20] + "\v" + ed[20:] + " ci@runner",
		"a form feed":    "restrict ssh-ed25519 " + ed[:40] + "\f" + ed[40:] + " ci@runner",
	} {
		// The test's premise, by OpenSSH's own reader where there is one.
		if keygen != "" {
			f := filepath.Join(t.TempDir(), "authorized_keys")
			write(t, f, line+"\n")
			if out, err := exec.Command(keygen, "-lf", f).CombinedOutput(); err != nil || !strings.Contains(string(out), want+" ") {
				t.Fatalf("%s: ssh-keygen does not read %s in %q (%v): %s", name, want, line, err, out)
			}
		}
		got := "no key"
		if k, err := ParseAuthorizedKey(line); err == nil && k != nil {
			got, _ = k.Fingerprint()
		}
		if got != want {
			t.Errorf("%s in the blob: ParseAuthorizedKey reads %s, sshd lets in %s", name, got, want)
		}
		// The scripts find a key's lines by the blob the operator read: the same one, as
		// sshd decodes it.
		cmd := exec.Command("awk", keyBlobAwk+"{ print keyblob($0) }")
		cmd.Stdin = strings.NewReader(line + "\n")
		out, err := cmd.Output()
		if fp, _ := (AuthorizedKey{Blob: strings.TrimSuffix(string(out), "\n")}).Fingerprint(); err != nil || fp != want {
			t.Errorf("%s in the blob: keyblob reads %q (%v), no blob of %s as the operator's reader takes one", name, out, err, want)
		}
	}
}

// Bug: a sync's first wait for its child's release lock is its inherited variables' write
// (InheritWriteScript, run by inheritVars before the holder and before the upload), whose
// prelude says what asked is inherit whoever runs it: a --sync, a --reset or a release that
// syncs, behind a running release, leaves a lock-gave-up note saying an --inherit waited, where
// the upload of the same session says sync (UploadScript). What asked is chosen where each
// script is built, and this script is several operations' (as the holder is a sync's and a
// reset's): only an --inherit's own write is an inherit.
func TestReview2MythosSyncsInheritWaitNamesTheSync(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 1\n")
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\n[ \"$1\" != --stdin-guard ] || exec cat\n"+
		"[ \"$1\" != --release-settings ] || printf 'root=%s\\nimages=%s\\nkeep=5\\nmax_keep=5\\nfeatures=%s\\n' \"$FAKE_ROOT\" \"$FAKE_ROOT\" \""+FeaturesList()+"\"\n")
	for _, f := range []string{"flock", "devopsy"} {
		if err := os.Chmod(filepath.Join(bin, f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tg := &Target{Name: "dev", Host: "h", Path: "app/dev", Mode: ModeImage}
	for name, c := range map[string]struct {
		takes   []string
		pending string
		want    string
	}{
		"an --inherit":             {nil, "", activity.KindInherit},
		"a re-sync":                {[]string{"TOKEN"}, "1.2", activity.KindSync},
		"a first release's sync":   {[]string{"TOKEN"}, "", activity.KindSync},
		"a sync that takes no key": {[]string{}, "1.2", activity.KindSync},
	} {
		root := t.TempDir()
		base := filepath.Join(root, "app", "dev")
		if err := os.MkdirAll(filepath.Join(base, "releases", "20261005120000", "code", ".devopsy"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("releases/20261005120000/code", filepath.Join(base, "current")); err != nil {
			t.Fatal(err)
		}
		lines := filepath.Join(root, "lines")
		ctx, cancel := context.WithTimeout(context.Background(), startWait)
		cmd := exec.CommandContext(ctx, "sh", "-c", proofHead(true)+InheritWriteScript(tg, c.takes, c.pending, "vm1:app/prod"))
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + root, "FAKE_ROOT=" + root, "FAKE_ACTIVITY=" + lines}
		cmd.Stdin = strings.NewReader("")
		cmd.WaitDelay = time.Second
		out, _ := cmd.CombinedOutput()
		cancel()
		note := regexp.MustCompile(`(?m)^note ` + activity.KindLockGaveUp + ` --lock release .* --asked (\S+) `).FindStringSubmatch(readFile(lines))
		if note == nil || note[1] != c.want {
			t.Errorf("%s's wait for the release lock given up: asked %v, want %s\n%s\n%s", name, note, c.want, readFile(lines), out)
		}
	}
}

// Bug: a key's type is read by how its name starts (ssh-, ecdsa-, sk-), where sshd takes the
// names of its own list, and one more of them starts otherwise beside rsa-sha2-256 and
// rsa-sha2-512: webauthn-sk-ecdsa-sha2-nistp256@openssh.com, a security key's ECDSA key by its
// WebAuthn signature's name (sshkey_read takes a signature's name for its key's; ssh-keygen -lf
// reads the line, with options or none). Such a line in the deploy user's authorized_keys lets
// its key in, and --ssh-keys neither lists nor removes it. A fix that adds one more start for
// the RSA names leaves this one: the names are sshd's list, or the type the blob itself names.
func TestReview2MythosWebAuthnNameIsAKeysType(t *testing.T) {
	t.Parallel()
	// A security key's ECDSA public key, made for this test: the curve's base point, for
	// the application ssh:.
	const sk = "AAAAInNrLWVjZHNhLXNoYTItbmlzdHAyNTZAb3BlbnNzaC5jb20AAAAIbmlzdHAyNTYAAABBBGsX0fLhLEJH+Lzm5WOkQPJ3A32BLeszoPShOUXYmMKWT+NC4v4af5uO5+tKfA+eFivOM1drMV7Oy7ZAaDe/UfUAAAAEc3NoOg=="
	want, _ := AuthorizedKey{Blob: sk}.Fingerprint()
	keygen, _ := exec.LookPath("ssh-keygen")
	for _, head := range []string{"webauthn-sk-ecdsa-sha2-nistp256@openssh.com", "restrict webauthn-sk-ecdsa-sha2-nistp256@openssh.com"} {
		line := head + " " + sk + " token@laptop"
		// The test's premise, by OpenSSH's own reader where there is one.
		if keygen != "" {
			f := filepath.Join(t.TempDir(), "authorized_keys")
			write(t, f, line+"\n")
			if out, err := exec.Command(keygen, "-lf", f).CombinedOutput(); err != nil || !strings.Contains(string(out), want+" ") {
				t.Fatalf("ssh-keygen does not read %s in %q (%v): %s", want, line, err, out)
			}
		}
		if k, err := ParseAuthorizedKey(line); err != nil || k == nil || k.Blob != sk {
			t.Errorf("%s <blob>: sshd reads its key, ParseAuthorizedKey none (%v)", head, err)
		}
		cmd := exec.Command("awk", keyBlobAwk+"{ print keyblob($0) }")
		cmd.Stdin = strings.NewReader(line + "\n")
		if out, err := cmd.Output(); err != nil || strings.TrimSuffix(string(out), "\n") != sk {
			t.Errorf("%s <blob>: sshd reads its key, keyblob %q (%v)", head, out, err)
		}
	}
}
