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
