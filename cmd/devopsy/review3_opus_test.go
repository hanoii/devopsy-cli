package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	encbin "encoding/binary"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// review3RSA is a 2048-bit RSA public key's blob as ssh-keygen writes it (its name ssh-rsa, e
// and n as minimal mpints).
const review3RSA = "AAAAB3NzaC1yc2EAAAADAQABAAABAQCs89Jm6IOz6JoCxd/VvZYzLwUBoTJZeBxb8c5pR2FbSw8FYs0+rBYFovX62PopK7Vud+bW9Q93tqxM5nWaF/t4fVQzRcEhhWy7WWQtb0jnvEhLrnAx7Wx8OwmEVboCQSzF4tHV2P67jEi6DdFYpNJBhh7dknpKOBMueZo/g2WQYy75DettK1YRlZW7wOeoJzQttxZLO9wm1pRvhsNvZVwsiSPF0shETGCyTO+fd4ZYRLO4lTScfhyBaSq6UFHQv6wdJk6T5XT8xnoZlM0VVKv9yM6PpN1sSGXHjkucKJbYq/VaxvJaZDSKRhvLfH4UWE+LdzIFOOSm37T/vBkOlIZV"

// review3RSAVariant is review3RSA's key in another blob sshd reads as the same key: its name
// inside the blob given as name, and e with zeros prefixed to its mpint (sshkey_from_blob takes
// rsa-sha2-256 and rsa-sha2-512 as RSA's names, and sshbuf_get_bignum2 trims leading zeros).
func review3RSAVariant(t *testing.T, name string, zeros int) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(review3RSA)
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

// review3Fingerprint is a blob's SHA256 fingerprint as ssh-keygen -l prints it for its key
// written as ssh-keygen writes it.
func review3Fingerprint(blob string) string {
	raw, _ := base64.StdEncoding.DecodeString(blob)
	sum := sha256.Sum256(raw)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// review3KeygenReads says whether ssh-keygen -lf, where installed, reads the key of
// fingerprint fp in the file at path (it reads a line as sshd does, and fingerprints a key as
// sshd logs it); true without ssh-keygen.
func review3KeygenReads(t *testing.T, path, fp string) bool {
	t.Helper()
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		return true
	}
	out, _ := exec.Command(keygen, "-lf", path).CombinedOutput()
	return strings.Contains(string(out), fp+" ")
}

// Review round 3 (Opus), a bug: one RSA key is several keys to --ssh-keys. sshd reads a key's
// blob for the key it holds, so an RSA blob whose name inside it is rsa-sha2-256 or
// rsa-sha2-512, or whose e or n has a leading zero, is the same key as ssh-keygen's blob, logged
// by sshd and printed by ssh-keygen -l under the same fingerprint. devopsy takes the blob's text
// for the key: the listing shows such a line under a fingerprint no login shows, the activity
// log's ssh-key-added and ssh-key-removed name it so, and removing the key by its fingerprint
// leaves that line, saying it removed the key, while sshd still lets it in.
func TestReview3OpusOneRSAKeyOneFingerprint(t *testing.T) {
	t.Parallel()
	run, _, authorized := sshKeysServer(t)
	keep, _ := ed25519Key(1)
	fp := review3Fingerprint(review3RSA)
	renamed := review3RSAVariant(t, "rsa-sha2-512", 0)
	padded := review3RSAVariant(t, "ssh-rsa", 1)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nssh-rsa "+renamed+" laptop\n", 0o600)
	if !review3KeygenReads(t, authorized, fp) {
		t.Fatal("the premise: ssh-keygen reads the renamed blob as another key")
	}
	if out, code := run("", "@prod", "--ssh-keys"); code != 0 || !strings.Contains(out, fp) {
		t.Errorf("the listing names the key otherwise than sshd, which logs %s (%d):\n%s", fp, code, out)
	}
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nssh-rsa "+review3RSA+" laptop\nssh-rsa "+padded+" laptop\n", 0o600)
	out, code := run("", "@prod", "--ssh-keys", "remove", fp)
	if code == 0 && review3KeygenReads(t, authorized, fp) && strings.Contains(readString(authorized), padded) {
		t.Errorf("removed %s (%d), and a line sshd lets it in by stayed:\n%s\n%s", fp, code, out, readString(authorized))
	}
}

// Review round 3 (Opus), a bug: a NUL ends a line for sshd (sshkey_read reads a C string), so
// "ssh-ed25519 <blob>\x00" lets that key in, but devopsy reads no key in it: the removal of the
// key keeps that line and says it removed the key, the listing's warning on its number being
// the only trace. A deploy user's file only (a project user's goes to sshd through
// --authorized-keys, which prints only the keys devopsy reads).
func TestReview3OpusNULEndsALineForSSHD(t *testing.T) {
	t.Parallel()
	run, _, authorized := sshKeysServer(t)
	keep, _ := ed25519Key(1)
	gone, goneFP := ed25519Key(2)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nssh-ed25519 "+gone+" laptop\nssh-ed25519 "+gone+"\x00old\n", 0o600)
	out, code := run("", "@prod", "--ssh-keys", "remove", goneFP)
	if code == 0 && strings.Contains(readString(authorized), gone) {
		t.Errorf("removed %s (%d), and a line sshd lets it in by stayed (ssh-keygen reads it: %v):\n%s\n%q", goneFP, code, review3KeygenReads(t, authorized, goneFP), out, readString(authorized))
	}
}

// Review round 3 (Opus), a bug: a key's line over 1 MiB is no line of the activity log. sshd
// reads a line of any length (getline), and the operator's devopsy and the keys' scripts add and
// remove one, but the writer reads its stdin's lines with a bufio.Scanner capped at 1 MiB
// (activityOneLine): the scan stops there, so neither that key's line nor any after it is
// written, and a key added with a long comment or option leaves no ssh-key-added.
func TestReview3OpusKeyLineOverAMebibyte(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	long, longFP := ed25519Key(1)
	next, nextFP := ed25519Key(2)
	stdin := "ssh-ed25519 " + long + " " + strings.Repeat("x", 1<<20+1) + "\nssh-ed25519 " + next + " next\n"
	cmd := exec.Command(binary, remote.ActivityWriteFlag, "line", activity.KindSSHKeyRemoved, "--pid", "4242", "--result", activity.ResultOK, "--key-line")
	cmd.Env, cmd.Stdin = env, strings.NewReader(stdin)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	ls := activityLines(t, host)
	if len(ls) != 2 || ls[0].Key != longFP || ls[1].Key != nextFP {
		t.Errorf("%d lines, want the long line's key %s and the next %s: %+v", len(ls), longFP, nextFP, ls)
	}
}

// review3EdCert is an ed25519 key's certificate as ssh-keygen -s writes it (its -cert.pub).
const review3EdCert = "AAAAIHNzaC1lZDI1NTE5LWNlcnQtdjAxQG9wZW5zc2guY29tAAAAIJKD2xxmfkL79CO+0LEGe691fQBTzYmVaT+PIktRSIdXAAAAIAT9Yfer/06vbL5hQlTJDcl3DQt7CM0AclRLnutAwbFKAAAAAAAAAAAAAAABAAAAAWMAAAAFAAAAAXUAAAAAaVXjMAAAAABpVzSwAAAAAAAAAIIAAAAVcGVybWl0LVgxMS1mb3J3YXJkaW5nAAAAAAAAABdwZXJtaXQtYWdlbnQtZm9yd2FyZGluZwAAAAAAAAAWcGVybWl0LXBvcnQtZm9yd2FyZGluZwAAAAAAAAAKcGVybWl0LXB0eQAAAAAAAAAOcGVybWl0LXVzZXItcmMAAAAAAAAAAAAAADMAAAALc3NoLWVkMjU1MTkAAAAgro6GT6WvfLR7ZJYJyCX4+73izmuz90wMarfXVyn0z4QAAABTAAAAC3NzaC1lZDI1NTE5AAAAQB6/5MHA77wpcB/35uBvKdiv3UuZjhhqPR1FbV9DcGS+/cldR01CUiuzF8SH4BIpybg4RaniQIWiWC+RFbilCQY="

// Review round 3 (Opus), a bug: a certificate's line is read as a way in. sshd lets no one in
// by a certificate written in authorized_keys (auth_check_authkey_line compares a plain key with
// the line's key of its exact type, and a certificate only with a cert-authority line's), but
// keyTypes holds the certificate names for every reader: --ssh-keys add of a -cert.pub, an easy
// pick beside the .pub, says it authorized a key no login is let in by, and the last key's
// guard counts that line, so the one key sshd lets in goes and everyone is locked out.
func TestReview3OpusCertificateLetsNoOneIn(t *testing.T) {
	t.Parallel()
	run, tmp, authorized := sshKeysServer(t)
	keep, keepFP := ed25519Key(1)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\n", 0o600)
	pub := filepath.Join(tmp, "id_ed25519-cert.pub")
	write(t, pub, "ssh-ed25519-cert-v01@openssh.com "+review3EdCert+" me@laptop\n", 0o644)
	out, code := run("", "@prod", "--ssh-keys", "add", pub)
	if code == 0 {
		t.Errorf("a certificate authorized (%d):\n%s", code, out)
	}
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nssh-ed25519-cert-v01@openssh.com "+review3EdCert+" me@laptop\n", 0o600)
	if out, code := run("", "@prod", "--ssh-keys", "remove", keepFP); code == 0 {
		t.Errorf("the last key sshd lets anyone in by removed (%d):\n%s\n%s", code, out, readString(authorized))
	}
}
