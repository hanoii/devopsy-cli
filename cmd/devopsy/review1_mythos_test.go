package main

// The Mythos reviewer's tests of review round 1 on the access lines of the activity log: each
// fails on the branch as the round found it, and its comment names the bug it proves.

import (
	"crypto/sha256"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

// Bug: what asked a wait in Go that gave up before main kept what it runs (a load's wait for the
// uid claims' lock, cli.ClaimUIDs) is the first word typed where it starts with --, whatever
// flag it is, never checked against devopsy's own: of a typed "devopsy --profile ci up" in a
// release, compose's flag, an argument devopsy passes on, where the line's asked is an
// operation's kind, devopsy's own flag or the compose word.
func TestReview1MythosAskedIsNoFlagOfComposes(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	code := filepath.Join(s.root, "shop", "prod", "releases", "1", "code")
	if err := os.MkdirAll(filepath.Join(code, ".devopsy"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The test binary, whose TestMain runs the wait as a devopsy typed so would in its load.
	cmd := exec.Command(os.Args[0], "--profile", "ci", "up")
	cmd.Dir, cmd.Env = code, append(slices.Clone(s.env), "DEVOPSY_TEST_GAVE_UP="+activity.LockUIDs)
	if out, _ := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != 1 {
		t.Fatalf("exit %d\n%s", cmd.ProcessState.ExitCode(), out)
	}
	ls := activityLines(t, host)
	if len(ls) != 1 || ls[0].Kind != activity.KindLockGaveUp || ls[0].Lock != activity.LockUIDs {
		t.Fatalf("the note: %+v", ls)
	}
	if a := ls[0].Asked; a != "up" && a != "" {
		t.Errorf("asked %q: the compose word, or nothing, never a flag devopsy passes on", a)
	}
}
