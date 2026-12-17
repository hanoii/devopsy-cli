package main

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Bug (review 4): docs/activity.md says ssh-key-removed is "one line for each line of the keys
// file --ssh-keys remove dropped", and remove <id> drops a line that is no key as devopsy reads
// it, one its own warning says another sshd may let a key in by. The writer, handed that line as
// KeysRemoveLineScript hands it ($kr_gone), writes nothing: the keys file changed, and the log
// has no line of it. Before remove <id> every line a removal dropped was a key's.
func TestActivityOfALineRemovedByItsID(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	blob, _ := ed25519Key(3)
	odd := "ssh-ed25519 " + blob + "x laptop"
	if _, lines := remote.ParseAuthorizedKeys(odd + "\n"); len(lines) != 1 || lines[0].Key != nil {
		t.Fatalf("the line is no odd line without a key: %+v", lines)
	}
	cmd := exec.Command(binary, remote.ActivityWriteFlag, "line", activity.KindSSHKeyRemoved, "--pid", "4242", "--result", activity.ResultOK, "--key-line")
	cmd.Env, cmd.Stdin = env, strings.NewReader(odd+"\n")
	if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("%v: %s", err, out)
	}
	if ls := activityLines(t, host); len(ls) != 1 || ls[0].Kind != activity.KindSSHKeyRemoved {
		t.Errorf("a line removed by its id: %d lines in the log, want the one of its removal: %+v", len(ls), ls)
	}
}

// Bug (review 4): the last key's guard counts as a way in a key whose expiry-time passed, which
// sshd lets no one in by ("entry expired", tried with OpenSSH 10.0p2's sshd: the admin's key
// removed beside a key expired since 2026-01-01, no login was left). WaysIn reads a key's type
// alone (LetsIn), on the operator's side and in the ways it sends the server's guard, so a
// temporary key left in the file after its date voids the guard: the one key sshd lets anyone in
// by goes. Its options are ones sshd parses, unlike a mistyped option's.
func TestLastKeyBesideAnExpiredOne(t *testing.T) {
	t.Parallel()
	run, _, authorized := sshKeysServer(t)
	keep, keepFP := ed25519Key(1)
	gone, _ := ed25519Key(2)
	write(t, authorized, "ssh-ed25519 "+keep+" admin\nexpiry-time=\"20200101\" ssh-ed25519 "+gone+" contractor\n", 0o600)
	if out, code := run("", "@prod", "--ssh-keys", "remove", keepFP); code == 0 || !strings.Contains(readString(authorized), keep) {
		t.Errorf("the one key sshd lets anyone in by removed beside an expired one (%d):\n%s\n%q", code, out, readString(authorized))
	}
}
