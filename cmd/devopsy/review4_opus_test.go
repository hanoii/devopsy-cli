package main

import (
	"crypto/sha256"
	"encoding/base64"
	encbin "encoding/binary"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 4 (Opus), a bug: --ssh-keys remove <word> refuses a key's removal when the word
// also names an odd line's key that is another key (by a comment both lines have, or a
// fingerprint's start both share), and names that other key: the odd lines holding a key
// (holding) are gathered by the word alone, never checked to hold the key the word matched. The
// refusal's fix removes the odd line, then "the key" by the odd line's key's fingerprint, which
// no line holds once that line went: the second command fails, and the key the word matched,
// laptop's ed25519, is named by neither. The word names two keys here, as two keys with one
// comment do ("matches several keys").
func TestReview4OpusHeldElsewhereNamesAnotherKey(t *testing.T) {
	t.Parallel()
	run, _, authorized := sshKeysServer(t)
	keep, _ := ed25519Key(1)
	mine, _ := ed25519Key(2)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nssh-ed25519 "+mine+" laptop\nssh-rsa "+rsaVariant(t, "rsa-sha2-512", 0)+" laptop\n", 0o600)
	out, code := run("", "@prod", "--ssh-keys", "remove", "laptop")
	if code != 1 || !strings.Contains(readString(authorized), mine) {
		t.Fatalf("a word naming two keys removed one (%d):\n%s\n%s", code, out, readString(authorized))
	}
	// Each command the refusal offers, run in turn, works.
	for _, line := range strings.Split(out, "\n") {
		_, cmd, ok := strings.Cut(line, "$ devopsy @prod ")
		if !ok {
			continue
		}
		if o, c := run("", append([]string{"@prod"}, strings.Fields(cmd)...)...); c != 0 {
			t.Errorf("the refusal's fix %q failed (%d):\n%s\nthe refusal:\n%s", cmd, c, o, out)
		}
	}
}

// Review round 4 (Opus), a bug: the last key's guard counts as a way in a line whose options
// sshd refuses. WaysIn reads a key's type alone (LetsIn), and sshd skips a line whose options
// it does not parse (auth_check_authkey_line, sshauthopt_parse: an option it does not know, a
// value with no quotes), so such a line lets no one in. With the admin's key and a CI key whose
// option was mistyped (restricted for restrict), removing the admin's key goes through, the
// server's guard counting the same blob, and nobody logs in again. Tried for this review with
// OpenSSH 10.0p2's sshd: a key's line with restricted, or foo, before it lets no one in, the
// same line without it lets its key in. The add says "authorized" for such a line too.
func TestReview4OpusGuardCountsALineSSHDRefuses(t *testing.T) {
	t.Parallel()
	run, _, authorized := sshKeysServer(t)
	keep, keepFP := ed25519Key(1)
	ci, _ := ed25519Key(2)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nrestricted ssh-ed25519 "+ci+" ci\n", 0o600)
	if out, code := run("", "@prod", "--ssh-keys", "remove", keepFP); code == 0 || !strings.Contains(readString(authorized), keep) {
		t.Errorf("the one key sshd lets anyone in by removed (%d):\n%s\n%q", code, out, readString(authorized))
	}
}

// Review round 4 (Opus), a bug: a certificate's line is listed, warned about, offered for
// removal and logged under a fingerprint no tool shows. Fingerprint hashes the certificate's
// whole blob, and ssh-keygen -l prints a certificate's key's fingerprint (sshkey_fingerprint
// hashes a certificate's key as its plain key's blob), so the certificate of a key shows under
// another fingerprint than its key's: one key, two fingerprints. Tried for this review with
// ssh-keygen 10.0p2 on every kind's certificate (ed25519, ECDSA's three curves, RSA): each
// prints its key's fingerprint, devopsy another.
func TestReview4OpusACertificateUnderItsKeysFingerprint(t *testing.T) {
	t.Parallel()
	run, tmp, authorized := sshKeysServer(t)
	keep, _ := ed25519Key(1)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nssh-ed25519-cert-v01@openssh.com "+testEdCert+" me@laptop\n", 0o600)
	// The certificate's key: its name, then its nonce, then its key's 32 bytes.
	raw, err := base64.StdEncoding.DecodeString(testEdCert)
	if err != nil {
		t.Fatal(err)
	}
	var fields [][]byte
	for len(raw) >= 4 && len(fields) < 3 {
		n := encbin.BigEndian.Uint32(raw)
		fields, raw = append(fields, raw[4:4+n]), raw[4+n:]
	}
	plain := append([]byte{0, 0, 0, 11}, "ssh-ed25519\x00\x00\x00\x20"...)
	sum := sha256.Sum256(append(plain, fields[2]...))
	fp := "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
	cert := filepath.Join(tmp, "cert.pub")
	write(t, cert, "ssh-ed25519-cert-v01@openssh.com "+testEdCert+" me@laptop\n", 0o644)
	if !keygenReads(t, cert, fp) {
		t.Fatalf("the premise: ssh-keygen prints the certificate under %s", fp)
	}
	if out, code := run("", "@prod", "--ssh-keys"); code != 0 || !strings.Contains(out, fp) {
		t.Errorf("the certificate listed under another fingerprint than ssh-keygen's, %s (%d):\n%s", fp, code, out)
	}
}

// Review round 4 (Opus), a bug: --ssh-keys remove <id> says it removed one line when it removed
// several. The server removes every line of the id (KeysRemoveLineScript), each copy of an odd
// line, and the operator keeps the first odd line of the id only (len(lines) == 0), so its
// line says "removed line 2" while line 4, which the listing warned about apart, went too.
func TestReview4OpusRemoveLineSaysEachLine(t *testing.T) {
	t.Parallel()
	run, _, authorized := sshKeysServer(t)
	keep, _ := ed25519Key(1)
	const odd = "see ssh-ed25519 junk"
	write(t, authorized, "ssh-ed25519 "+keep+" admin\n"+odd+"\n# note\n"+odd+"\n", 0o600)
	out, code := run("", "@prod", "--ssh-keys", "remove", remote.LineID(odd))
	if code != 0 || strings.Contains(readString(authorized), odd) {
		t.Fatalf("remove by id (%d):\n%s\n%q", code, out, readString(authorized))
	}
	// What it says it removed, before the file it names: lines 2 and 4.
	_, said, _ := strings.Cut(out, "devopsy: removed ")
	said, _, _ = strings.Cut(said, " of ")
	if !strings.Contains(said, "2") || !strings.Contains(said, "4") {
		t.Errorf("two lines removed, %q said:\n%s", said, out)
	}
}

// Review round 4 (Opus), a bug: a project user's odd line is said to let its key in, and a
// removal of that key is refused for it, though sshd never reads it: a project user's sshd reads
// only what --authorized-keys prints (AuthorizedKeysFile none), which drops every odd line
// (printAuthorizedKeys prints ParseAuthorizedKeys' keys alone). The warning ("sshd lets that key
// in") and the refusal's detail ("sshd lets the key in by such a line") are the deploy user's,
// said of a file whose odd lines let no one in.
func TestReview4OpusAProjectUsersOddLineLetsNoOneIn(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin, home := t.TempDir(), t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"$s\"\n", 0o755)
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n", 0o755)
	write(t, filepath.Join(bin, "id"), "#!/bin/sh\ncase \"$*\" in\n  '-nG') echo devopsy ;;\n  '-u devopsy-shop') echo 10002 ;;\n  *) exit 1 ;;\nesac\n", 0o755)
	project := filepath.Join(tmp, "app")
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "config.yaml"), "project: app\nenvironments:\n  prod: {}\n", 0o644)
	run := func(args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(binary, args...)
		cmd.Dir = project
		cmd.Env = []string{"DEVOPSY_HOME=" + home, "DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "fakessh"), "PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + tmp}
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		return string(out), code
	}
	fp := blobFingerprint(testRSA)
	write(t, filepath.Join(home, "door", "keys", "devopsy-shop"), "ssh-rsa "+testRSA+" laptop\nssh-rsa "+rsaVariant(t, "rsa-sha2-512", 0)+" laptop\n", 0o600)
	// What sshd takes for the user: the key's own line, never the odd one.
	if out, code := run("--authorized-keys", "devopsy-shop"); code != 0 || strings.Count(out, "ssh-rsa ") != 1 || !strings.Contains(out, testRSA) {
		t.Fatalf("the premise, --authorized-keys (%d):\n%s", code, out)
	}
	out, code := run("@devopsy@vm1:", "--ssh-keys", "--for", "shop")
	if code != 0 || strings.Contains(out, "sshd lets that key in") {
		t.Errorf("a project user's odd line said to let its key in (%d):\n%s", code, out)
	}
	if out, _ := run("@devopsy@vm1:", "--ssh-keys", "--for", "shop", "remove", fp); strings.Contains(out, "sshd lets the key in") {
		t.Errorf("a project user's key's removal refused for a line sshd never reads:\n%s", out)
	}
}
