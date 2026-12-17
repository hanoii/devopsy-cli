package remote

// The Mythos reviewer's tests of review round 1 on the access lines of the activity log: each
// fails on the branch as the round found it, and its comment names the bug it proves.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Bug: a script's lock-gave-up note says what asked only where act_kind or act_asked is set
// before its wait (an activation, a --vars edit, a typed --inherit, a destroy, a holder, a
// snapshot's take, --ssh-keys). A script whose first wait comes before its operation's helpers, or
// that has no operation, writes the note with no asked: an upload (the first wait of every
// --release), --reload, --releases remove, --export, --import, --resolved, a restore of the data
// alone, a snapshot's export, import and removal, a sync's push, a release's and a sync's write
// of the inherited variables, and the hint after an --inherit. Such a wait writes no operation,
// so its note is all the log holds of it, and the note does not say what waited.
//
// Every script devopsy sends runs here on a released environment with a lock always held: each
// note a wait given up writes names what asked, the whole pattern rather than a list of its
// sites.
func TestReview1MythosEveryLockGaveUpNoteNamesWhatAsked(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	// A lock always held: every wait for it gives up at once.
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 1\n")
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\n"+sayCase()+"[ \"$1\" != --stdin-guard ] || exec cat\n"+
		"[ \"$1\" != --release-settings ] || printf 'root=%s\\nimages=%s\\nkeep=5\\nmax_keep=5\\nfeatures=%s\\n' \"$FAKE_ROOT\" \"$FAKE_ROOT\" \""+FeaturesList()+"\"\n")
	for _, f := range []string{"flock", "devopsy"} {
		if err := os.Chmod(filepath.Join(bin, f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	scripts := allScripts()
	var names []string
	for name := range scripts {
		names = append(names, name)
	}
	sort.Strings(names)
	note := regexp.MustCompile(`^note ` + activity.KindLockGaveUp + ` `)
	asked := regexp.MustCompile(` --asked [a-z-]+ `)
	notes := 0
	for _, name := range names {
		// The environment of allScripts' target, released, with a snapshot.
		root := t.TempDir()
		base := filepath.Join(root, "it's app", "prod")
		for _, d := range []string{"releases/20261005120000/code/.devopsy", "shared", "snapshots/20261025120000"} {
			if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink("releases/20261005120000/code", filepath.Join(base, "current")); err != nil {
			t.Fatal(err)
		}
		lines := filepath.Join(root, "lines")
		ctx, cancel := context.WithTimeout(context.Background(), startWait)
		cmd := exec.CommandContext(ctx, "sh", "-c", proofHead(true)+scripts[name])
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + root, "FAKE_ROOT=" + root, "FAKE_ACTIVITY=" + lines}
		cmd.Stdin = strings.NewReader("")
		cmd.WaitDelay = time.Second
		_ = cmd.Run()
		cancel()
		for _, l := range strings.Split(readFile(lines), "\n") {
			if !note.MatchString(l) {
				continue
			}
			notes++
			if !asked.MatchString(l + " ") {
				t.Errorf("%s: its wait given up names nothing that asked: %s", name, l)
			}
		}
	}
	// Most scripts start by a wait: fewer notes is a harness that ran none of them.
	if notes < 30 {
		t.Errorf("%d notes of %d scripts", notes, len(names))
	}
}
