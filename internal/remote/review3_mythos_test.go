package remote

import (
	"encoding/base64"
	"encoding/binary"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// review3Renamed is blob's key with name as the type name inside the blob (its first string),
// the rest of the blob as it was.
func review3Renamed(t *testing.T, blob, name string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(blob)
	if err != nil || len(raw) < 4 || int(binary.BigEndian.Uint32(raw)) > len(raw)-4 {
		t.Fatalf("no key's blob: %q (%v)", blob, err)
	}
	out := binary.BigEndian.AppendUint32(nil, uint32(len(name)))
	out = append(out, name...)
	return base64.StdEncoding.EncodeToString(append(out, raw[4+binary.BigEndian.Uint32(raw):]...))
}

// review3Reads checks that line, a line sshd lets a key in by, is read as a key by the
// operator's devopsy (ParseAuthorizedKey), by the scripts' awk (keyblob) and by the last key's
// guard (KeysLeft, keysLeft), and that the removal of the key read drops the line.
func review3Reads(t *testing.T, line string) {
	t.Helper()
	k, err := ParseAuthorizedKey(line)
	// What the messages name the line by: its start, a blob being long.
	said := line[:min(len(line), 60)] + "..."
	if err != nil || k == nil {
		t.Errorf("ParseAuthorizedKey(%q) reads no key: the listing names no key of it, and nothing removes it", said)
	}
	cmd := exec.Command("awk", keyBlobAwk+"{ print keyblob($0) }")
	cmd.Stdin = strings.NewReader(line + "\n")
	if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) == "" {
		t.Errorf("keyblob(%q) reads no key (%v)", said, err)
	}
	home := t.TempDir()
	keys := filepath.Join(home, ".ssh", "authorized_keys")
	write(t, keys, line+"\n")
	script := exec.Command("sh", "-c", keysLeft(`"$1"`), "sh", keys)
	if left := script.Run() == nil; !left || !KeysLeft(keys) {
		t.Errorf("a file holding only %q has no key left: keysLeft %v, KeysLeft %v", said, left, KeysLeft(keys))
	}
	if k == nil {
		return
	}
	write(t, keys, "ssh-ed25519 "+testEd2+" admin\n"+line+"\n")
	if code := removeKey(t, home, k.Blob); code != 0 || readFile(keys) != "ssh-ed25519 "+testEd2+" admin\n" {
		t.Errorf("the removal of %q's key: exit %d, left %q", said, code, readFile(keys))
	}
}

// Review round 3 (Mythos), a bug: a key whose blob names its type with a NUL at its end is a
// key to sshd and none to devopsy. sshd reads the name inside a blob as a C string, which may
// end in one NUL (sshbuf_get_cstring, "allow a \0 only at the end of the string"), then looks
// it up up to that NUL (sshkey_type_from_name), so string("ssh-ed25519\0") and the key's 32
// bytes is that ed25519 key: OpenSSH 8.9p1, 9.2p1, 9.6p1 and 10.0p2 each let the key in by such
// a line in a login tried for this review, by a cert-authority line of it too, and ssh-keygen
// -lf prints the key's fingerprint for it. blobKind and the awk's keyname compare the name's
// bytes, NUL included, with keyTypes, so the line is read as no key: the listing names no key
// of it (its warning on the line's number the only trace), no removal finds it, the last key's
// guard does not count it, and "a line is never read as no key where sshd reads one"
// (internals/other.md) does not hold. A deploy user's file only: a project user's keys reach
// sshd through --authorized-keys, which prints the keys devopsy reads.
func TestReview3MythosABlobNameEndingInNUL(t *testing.T) {
	t.Parallel()
	keygen, _ := exec.LookPath("ssh-keygen")
	for line, plain := range map[string]string{
		"ssh-ed25519 " + review3Renamed(t, testEd, "ssh-ed25519\x00") + " laptop":                            testEd,
		"restrict rsa-sha2-512 " + review3Renamed(t, testRSA, "ssh-rsa\x00") + " ci":                         testRSA,
		"cert-authority ecdsa-sha2-nistp256 " + review3Renamed(t, testEC, "ecdsa-sha2-nistp256\x00") + " ca": testEC,
	} {
		// sshd's own reading, by ssh-keygen where there is one: the key under the fingerprint
		// of its blob as ssh-keygen writes it.
		if keygen != "" {
			f := filepath.Join(t.TempDir(), "authorized_keys")
			write(t, f, line+"\n")
			fp, _ := AuthorizedKey{Blob: plain}.Fingerprint()
			if out, _ := exec.Command(keygen, "-lf", f).CombinedOutput(); !strings.Contains(string(out), fp+" ") {
				t.Fatalf("ssh-keygen reads no key in %q: %s", line, out)
			}
		}
		review3Reads(t, line)
	}
}

// Review round 3 (Mythos), a bug: a key whose blob names its type by OpenSSH's short name is a
// key to every sshd before 10.0 and none to devopsy. Up to OpenSSH 9.9 sshkey_type_from_name,
// which reads the name inside a blob, also matched a key's short name in any case where it is
// no certificate (ED25519, RSA, DSA, ED25519-SK), so string("ED25519") and the key's 32 bytes
// is that ed25519 key: OpenSSH 8.9p1 (Ubuntu 22.04), 9.2p1 (Debian 12) and 9.6p1 (Ubuntu
// 24.04) each let the key in by the lines below in a login tried for this review, and their
// ssh-keygen -lf prints its fingerprint; 10.0p2 (Debian 13) reads none, so no oracle runs here.
// An ECDSA key's short name is read by none of them. blobKind and the awk's keyname know the
// full names alone, so on such a server the line is read as no key: listed by no key, removed
// by nothing, counted by no guard. keyTypes' own rule is the other way, a name some sshd reads
// as a key read here still (DSA, XMSS).
func TestReview3MythosABlobNamedShort(t *testing.T) {
	t.Parallel()
	for _, line := range []string{
		"ssh-ed25519 " + review3Renamed(t, testEd, "ED25519") + " laptop",
		"restrict ssh-ed25519 " + review3Renamed(t, testEd, "ed25519") + " ci",
		"ssh-rsa " + review3Renamed(t, testRSA, "RSA") + " laptop",
		"rsa-sha2-256 " + review3Renamed(t, testRSA, "rsa") + " laptop",
	} {
		review3Reads(t, line)
	}
}
