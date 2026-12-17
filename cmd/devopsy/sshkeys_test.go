package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	encbin "encoding/binary"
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
// otherwise by an sshd shows, and goes by its id, each copy of it named.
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
	junk := remote.LineID("see ssh-ed25519 junk")
	if out, code := run("", "@prod", "--ssh-keys"); code != 0 || !strings.Contains(out, realFP) || strings.Contains(out, decoyFP) ||
		!strings.Contains(out, "warning: line 3 of ") || strings.Count(out, "warning: ") != 1 || !strings.Contains(out, "$ devopsy @prod --ssh-keys remove "+junk+"\n") {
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
	// The line read as no key goes by the id its warning gave.
	if out, code := run("", "@prod", "--ssh-keys", "remove", junk); code != 0 || readString(authorized) != "# admin\n\nssh-ed25519 "+keep+" admin\n" || !strings.Contains(out, "removed line 3 of ") {
		t.Errorf("remove the line by its id (%d):\n%s\n%s", code, out, readString(authorized))
	}
	// Each line of the id goes, and is named.
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nsee ssh-ed25519 junk\n# note\nsee ssh-ed25519 junk\n", 0o600)
	if out, code := run("", "@prod", "--ssh-keys", "remove", junk); code != 0 || readString(authorized) != "ssh-ed25519 "+keep+" admin\n# note\n" || !strings.Contains(out, "removed lines 2 and 4 of ") {
		t.Errorf("remove the lines of an id (%d):\n%s\n%s", code, out, readString(authorized))
	}
}

// testRSA is a 2048-bit RSA public key's blob as ssh-keygen writes it (its name ssh-rsa, e and
// n as the shortest numbers).
const testRSA = "AAAAB3NzaC1yc2EAAAADAQABAAABAQCs89Jm6IOz6JoCxd/VvZYzLwUBoTJZeBxb8c5pR2FbSw8FYs0+rBYFovX62PopK7Vud+bW9Q93tqxM5nWaF/t4fVQzRcEhhWy7WWQtb0jnvEhLrnAx7Wx8OwmEVboCQSzF4tHV2P67jEi6DdFYpNJBhh7dknpKOBMueZo/g2WQYy75DettK1YRlZW7wOeoJzQttxZLO9wm1pRvhsNvZVwsiSPF0shETGCyTO+fd4ZYRLO4lTScfhyBaSq6UFHQv6wdJk6T5XT8xnoZlM0VVKv9yM6PpN1sSGXHjkucKJbYq/VaxvJaZDSKRhvLfH4UWE+LdzIFOOSm37T/vBkOlIZV"

// rsaVariant is testRSA's key in another blob sshd reads as the same key: its name inside the
// blob given as name, and zeros zero bytes before e (sshkey_from_blob takes rsa-sha2-256 and
// rsa-sha2-512 as RSA's names, and sshbuf_get_bignum2 takes a number's zeros before it).
func rsaVariant(t *testing.T, name string, zeros int) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(testRSA)
	if err != nil {
		t.Fatal(err)
	}
	var fields [][]byte
	for len(raw) >= 4 {
		n := encbin.BigEndian.Uint32(raw)
		fields, raw = append(fields, raw[4:4+n]), raw[4+n:]
	}
	fields[0] = []byte(name)
	fields[1] = append(make([]byte, zeros), fields[1]...)
	var out bytes.Buffer
	for _, f := range fields {
		_ = encbin.Write(&out, encbin.BigEndian, uint32(len(f)))
		out.Write(f)
	}
	return base64.StdEncoding.EncodeToString(out.Bytes())
}

// blobFingerprint is a blob's SHA256 fingerprint as ssh-keygen -l prints it for its key written
// as ssh-keygen writes it.
func blobFingerprint(blob string) string {
	raw, _ := base64.StdEncoding.DecodeString(blob)
	sum := sha256.Sum256(raw)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// keygenReads says whether ssh-keygen -lf, where installed, reads the key of fingerprint fp in
// the file at path (it reads a line as sshd does, and fingerprints a key as sshd logs it); true
// without ssh-keygen.
func keygenReads(t *testing.T, path, fp string) bool {
	t.Helper()
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		return true
	}
	out, _ := exec.Command(keygen, "-lf", path).CombinedOutput()
	return strings.Contains(string(out), fp+" ")
}

// One key is one identity: sshd reads an RSA blob whose name inside it is rsa-sha2-512, or whose
// e has a zero before it, as ssh-keygen's blob's key, logged under the same fingerprint. The
// listing names such a line's key by that fingerprint, as a line devopsy does not edit; adding
// it is refused; and removing the key by its fingerprint is refused while such a line holds it,
// its fix that line's removal by its id, then the key's: devopsy never says a key went that sshd
// still lets in. An odd line's key the word names besides is another match.
func TestSSHKeysOneKeyOneFingerprint(t *testing.T) {
	t.Parallel()
	run, tmp, authorized := sshKeysServer(t)
	keep, _ := ed25519Key(1)
	fp := blobFingerprint(testRSA)
	renamed := rsaVariant(t, "rsa-sha2-512", 0)
	padded := rsaVariant(t, "ssh-rsa", 1)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nssh-rsa "+renamed+" laptop\n", 0o600)
	if !keygenReads(t, authorized, fp) {
		t.Fatal("the premise: ssh-keygen reads the renamed blob as another key")
	}
	if out, code := run("", "@prod", "--ssh-keys"); code != 0 || !strings.Contains(out, "warning: line 2 of devopsy@server's authorized keys holds "+fp+" in ") {
		t.Errorf("the listing names the key otherwise than sshd, which logs %s (%d):\n%s", fp, code, out)
	}
	pub := filepath.Join(tmp, "laptop.pub")
	write(t, pub, "ssh-rsa "+padded+" laptop\n", 0o644)
	if out, code := run("", "@prod", "--ssh-keys", "add", pub); code != 1 || strings.Contains(readString(authorized), padded) {
		t.Errorf("a key in another form added (%d):\n%s", code, out)
	}
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nssh-rsa "+testRSA+" laptop\nssh-rsa "+padded+" laptop\n", 0o600)
	id := remote.LineID("ssh-rsa " + padded + " laptop")
	out, code := run("", "@prod", "--ssh-keys", "remove", fp)
	if code != 1 || !strings.Contains(readString(authorized), testRSA) || !strings.Contains(out, "$ devopsy @prod --ssh-keys remove "+id+"\n") || !strings.Contains(out, "$ devopsy @prod --ssh-keys remove "+fp+"\n") {
		t.Errorf("removed %s (%d) while a line sshd lets it in by stays, or with no fix:\n%s\n%s", fp, code, out, readString(authorized))
	}
	if out, code := run("", "@prod", "--ssh-keys", "remove", id); code != 0 || strings.Contains(readString(authorized), padded) {
		t.Fatalf("the line by its id (%d):\n%s", code, out)
	}
	if out, code := run("", "@prod", "--ssh-keys", "remove", fp); code != 0 || readString(authorized) != "ssh-ed25519 "+keep+" admin\n" || keygenReads(t, authorized, fp) {
		t.Errorf("then the key (%d):\n%s\n%s", code, out, readString(authorized))
	}
	// A word naming a key and an odd line's key that is another (by a comment both lines have)
	// names two keys: refused, the key kept, no command offered.
	mine, _ := ed25519Key(2)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nssh-ed25519 "+mine+" laptop\nssh-rsa "+renamed+" laptop\n", 0o600)
	if out, code := run("", "@prod", "--ssh-keys", "remove", "laptop"); code != 1 || !strings.Contains(readString(authorized), mine) || strings.Contains(out, "$ devopsy") {
		t.Errorf("a word naming two keys (%d):\n%s\n%s", code, out, readString(authorized))
	}
}

// A NUL ends a line for sshd (sshkey_read reads a C string), and for devopsy: a key's line with
// one after its key lets that key in, and is removed with it, each copy of the key going once.
// An add sends the line it read, which reads back as that key: a public key file holding a NUL
// in a quoted option (environment="X=a\<NUL>"), which a shell's read on the server drops, never
// lands as a line sshd reads unrestricted, here refused since the option never closes.
func TestSSHKeysNULEndsALine(t *testing.T) {
	t.Parallel()
	run, tmp, authorized := sshKeysServer(t)
	keep, _ := ed25519Key(1)
	gone, goneFP := ed25519Key(2)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nssh-ed25519 "+gone+" laptop\nssh-ed25519 "+gone+"\x00old\n", 0o600)
	if out, code := run("", "@prod", "--ssh-keys", "remove", goneFP); code != 0 || strings.Contains(readString(authorized), gone) {
		t.Errorf("removed %s (%d), and a line sshd lets it in by stayed (ssh-keygen reads it: %v):\n%s\n%q", goneFP, code, keygenReads(t, authorized, goneFP), out, readString(authorized))
	}
	key, _ := ed25519Key(3)
	pub := filepath.Join(tmp, "ci.pub")
	write(t, pub, `environment="X=a\`+"\x00"+`" ssh-ed25519 `+key+` c" ssh-ed25519 `+key+" ci@runner\n", 0o644)
	out, code := run("", "@prod", "--ssh-keys", "add", pub, "--restricted")
	if lines := strings.Split(strings.TrimSpace(readString(authorized)), "\n"); code != 1 || len(lines) != 1 {
		t.Errorf("a NUL in an option's value added (%d):\n%s\n%q", code, out, readString(authorized))
	}
}

// testEdCert is an ed25519 key's certificate as ssh-keygen -s writes it (its -cert.pub).
const testEdCert = "AAAAIHNzaC1lZDI1NTE5LWNlcnQtdjAxQG9wZW5zc2guY29tAAAAIJKD2xxmfkL79CO+0LEGe691fQBTzYmVaT+PIktRSIdXAAAAIAT9Yfer/06vbL5hQlTJDcl3DQt7CM0AclRLnutAwbFKAAAAAAAAAAAAAAABAAAAAWMAAAAFAAAAAXUAAAAAaVXjMAAAAABpVzSwAAAAAAAAAIIAAAAVcGVybWl0LVgxMS1mb3J3YXJkaW5nAAAAAAAAABdwZXJtaXQtYWdlbnQtZm9yd2FyZGluZwAAAAAAAAAWcGVybWl0LXBvcnQtZm9yd2FyZGluZwAAAAAAAAAKcGVybWl0LXB0eQAAAAAAAAAOcGVybWl0LXVzZXItcmMAAAAAAAAAAAAAADMAAAALc3NoLWVkMjU1MTkAAAAgro6GT6WvfLR7ZJYJyCX4+73izmuz90wMarfXVyn0z4QAAABTAAAAC3NzaC1lZDI1NTE5AAAAQB6/5MHA77wpcB/35uBvKdiv3UuZjhhqPR1FbV9DcGS+/cldR01CUiuzF8SH4BIpybg4RaniQIWiWC+RFbilCQY="

// A line sshd lets no one in by is no way in: a certificate's (sshd checks a certificate only
// against a cert-authority line's key, never one written in authorized_keys), an ssh-dss key's
// (OpenSSH 10 has no DSA), one whose options sshd refuses (a mistyped restrict) and one whose
// expiry-time passed by the server's clock. The listing shows such a key with a warning that it
// lets no one in and why, a certificate under its key's fingerprint, as ssh-keygen prints it,
// the two removed together by it; an add of one is refused, a -cert.pub's fix the .pub beside
// it; and the last key's guard counts none, so the one key sshd lets anyone in by stays.
func TestSSHKeysLinesThatLetNoOneIn(t *testing.T) {
	t.Parallel()
	run, tmp, authorized := sshKeysServer(t)
	keep, keepFP := ed25519Key(1)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\n", 0o600)
	pub := filepath.Join(tmp, "id_ed25519-cert.pub")
	write(t, pub, "ssh-ed25519-cert-v01@openssh.com "+testEdCert+" me@laptop\n", 0o644)
	if out, code := run("", "@prod", "--ssh-keys", "add", pub); code != 1 || !strings.Contains(out, "$ devopsy @prod --ssh-keys add "+filepath.Join(tmp, "id_ed25519.pub")+"\n") {
		t.Errorf("a certificate authorized, or its fix not the key beside it (%d):\n%s", code, out)
	}
	dss := base64.StdEncoding.EncodeToString(append([]byte{0, 0, 0, 7}, "ssh-dss\x00\x00\x00\x01\x01\x00\x00\x00\x01\x01\x00\x00\x00\x01\x01\x00\x00\x00\x01\x01"...))
	write(t, pub, "ssh-dss "+dss+" old\n", 0o644)
	if out, code := run("", "@prod", "--ssh-keys", "add", pub); code != 1 || strings.Contains(readString(authorized), dss) {
		t.Errorf("an ssh-dss key authorized (%d):\n%s", code, out)
	}
	// A line whose options sshd refuses: an add of one is refused.
	ci, _ := ed25519Key(2)
	write(t, pub, "restricted ssh-ed25519 "+ci+" ci\n", 0o644)
	if out, code := run("", "@prod", "--ssh-keys", "add", pub); code != 1 || strings.Contains(readString(authorized), ci) {
		t.Errorf("a line sshd refuses the options of authorized (%d):\n%s", code, out)
	}
	gone, _ := ed25519Key(3)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nssh-ed25519-cert-v01@openssh.com "+testEdCert+" me@laptop\nssh-dss "+dss+" old\n"+
		"restricted ssh-ed25519 "+ci+" ci\nexpiry-time=\"20200101\" ssh-ed25519 "+gone+" contractor\n", 0o600)
	// The certificate shows under the fingerprint of the key it certifies, as ssh-keygen -l prints
	// it: its name, its nonce, then that key's 32 bytes.
	raw, err := base64.StdEncoding.DecodeString(testEdCert)
	if err != nil {
		t.Fatal(err)
	}
	var fields [][]byte
	for len(raw) >= 4 && len(fields) < 3 {
		n := encbin.BigEndian.Uint32(raw)
		fields, raw = append(fields, raw[4:4+n]), raw[4+n:]
	}
	certFP := blobFingerprint(base64.StdEncoding.EncodeToString(append([]byte("\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20"), fields[2]...)))
	cert := filepath.Join(tmp, "cert.pub")
	write(t, cert, "ssh-ed25519-cert-v01@openssh.com "+testEdCert+" me@laptop\n", 0o644)
	if !keygenReads(t, cert, certFP) {
		t.Fatalf("the premise: ssh-keygen prints the certificate under %s", certFP)
	}
	if out, code := run("", "@prod", "--ssh-keys"); code != 0 || strings.Count(out, " lets no one in\n") != 4 || !strings.Contains(out, "ed25519-cert-v01@openssh.com") || !strings.Contains(out, certFP+" in devopsy@server's authorized keys lets no one in") ||
		!strings.Contains(out, "restricted is not an option") || !strings.Contains(out, "passed by the server's clock") {
		t.Errorf("the listing, the certificate under %s (%d):\n%s", certFP, code, out)
	}
	if out, code := run("", "@prod", "--ssh-keys", "remove", keepFP); code == 0 || !strings.Contains(readString(authorized), keep) {
		t.Errorf("the last key sshd lets anyone in by removed (%d):\n%s\n%s", code, out, readString(authorized))
	}
	if out, code := run("", "@prod", "--ssh-keys", "remove", blobFingerprint(dss)); code != 0 || strings.Contains(readString(authorized), dss) {
		t.Errorf("a key that lets no one in, beside the last way in (%d):\n%s", code, out)
	}
	// A key and its certificate are one fingerprint: its removal takes both lines.
	plain := base64.StdEncoding.EncodeToString(append([]byte("\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20"), fields[2]...))
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nssh-ed25519 "+plain+" me\nssh-ed25519-cert-v01@openssh.com "+testEdCert+" me@laptop\n", 0o600)
	if out, code := run("", "@prod", "--ssh-keys", "remove", certFP); code != 0 || readString(authorized) != "ssh-ed25519 "+keep+" admin\n" {
		t.Errorf("a key and its certificate by their fingerprint (%d):\n%s\n%s", code, out, readString(authorized))
	}
}

// sshd reads ~/.ssh/authorized_keys2 too where its AuthorizedKeysFile is its default: a listing
// of the deploy user's keys, and a removal, warn when that file holds a line neither blank nor a
// comment, devopsy neither listing nor removing its keys. A file of comments alone is no
// warning.
func TestSSHKeysWarnsOfAuthorizedKeys2(t *testing.T) {
	t.Parallel()
	run, tmp, authorized := sshKeysServer(t)
	keep, _ := ed25519Key(1)
	other, otherFP := ed25519Key(2)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nssh-ed25519 "+other+" laptop\n", 0o600)
	second := filepath.Join(tmp, ".ssh", "authorized_keys2")
	write(t, second, "# old keys\n\n", 0o600)
	if out, _ := run("", "@prod", "--ssh-keys"); strings.Contains(out, "authorized_keys2") {
		t.Errorf("a file of comments warned about:\n%s", out)
	}
	write(t, second, "# old keys\n  ssh-ed25519 "+other+" laptop\n", 0o600)
	if out, code := run("", "@prod", "--ssh-keys"); code != 0 || !strings.Contains(out, "warning: ~/.ssh/authorized_keys2 holds keys") {
		t.Errorf("the listing (%d):\n%s", code, out)
	}
	if out, code := run("", "@prod", "--ssh-keys", "remove", otherFP); code != 0 || !strings.Contains(out, "warning: ~/.ssh/authorized_keys2 holds keys") {
		t.Errorf("the removal (%d):\n%s", code, out)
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
