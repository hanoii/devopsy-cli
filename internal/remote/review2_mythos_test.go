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
