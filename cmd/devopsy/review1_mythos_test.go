package main

// The Mythos reviewer's tests of review round 1 on the access lines of the activity log: each
// fails on the branch as the round found it, and its comment names the bug it proves.

import (
	"crypto/sha256"
	"encoding/base64"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// review1Key is an ed25519 public key's blob as authorized_keys holds it, its 32 bytes all b,
// and its fingerprint as ssh-keygen -l prints it.
func review1Key(b byte) (blob, fingerprint string) {
	// Each field its length in four bytes, then its bytes.
	raw := append([]byte{0, 0, 0, 11}, "ssh-ed25519"...)
	raw = append(raw, 0, 0, 0, 32)
	for range 32 {
		raw = append(raw, b)
	}
	sum := sha256.Sum256(raw)
	return base64.StdEncoding.EncodeToString(raw), "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// Bug: the writer reads a key's line with remote.ParseAuthorizedKey, which ends a quoted option
// at a quote sshd takes as part of the value (\", which splitOptions beside it reads right). A
// line whose option quotes another key's words (a .pub file handed to an admin, which --ssh-keys
// add takes and sends as it is) is logged by that other key's fingerprint, never the one sshd
// lets in with the line, and the rest of the option, a value, as its comment.
func TestReview1MythosKeyLineNamesTheKeySSHDReads(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	real, realFP := review1Key(1)
	decoy, decoyFP := review1Key(2)
	line := `environment="NOTE=\" ssh-ed25519 ` + decoy + ` \" token=s3cret-value" ssh-ed25519 ` + real + ` ci@runner`
	// What sshd reads of the line, by ssh-keygen where there is one: it skips a line's options
	// as sshd does.
	if keygen, err := exec.LookPath("ssh-keygen"); err == nil {
		f := filepath.Join(t.TempDir(), "authorized_keys")
		write(t, f, line+"\n", 0o600)
		out, err := exec.Command(keygen, "-lf", f).CombinedOutput()
		if err != nil || !strings.Contains(string(out), realFP) || strings.Contains(string(out), decoyFP) {
			t.Fatalf("ssh-keygen reads another key of the line (%v): %s", err, out)
		}
	}
	cmd := exec.Command(binary, remote.ActivityWriteFlag, "line", activity.KindSSHKeyAdded, "--pid", "4242", "--result", activity.ResultOK, "--key-line")
	cmd.Env, cmd.Stdin = env, strings.NewReader(line+"\n")
	if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("%v: %s", err, out)
	}
	ls := activityLines(t, host)
	if len(ls) != 1 || ls[0].Key != realFP || ls[0].Comment != "ci@runner" {
		t.Errorf("the line of the key sshd lets in, %s (ci@runner): %+v", realFP, ls)
	}
	if strings.Contains(readString(filepath.Join(host, activity.Path)), "s3cret-value") {
		t.Error("an option's value in the log")
	}
}
