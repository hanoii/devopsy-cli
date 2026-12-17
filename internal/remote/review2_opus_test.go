package remote

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Bug (review 2): a --reset's holder sets what asked to sync in its prelude (HolderScript's
// basePrelude), whatever its kind: a reset whose release lock wait gives up writes a
// lock-gave-up note naming sync, not the reset that waited, since act_gave_up reads AskedEnv
// alone (round 1 dropped act_kind, which named it).
func TestReview2ResetWaitNamesTheReset(t *testing.T) {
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
	for word, reset := range map[string]bool{activity.KindSync: false, activity.KindReset: true} {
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
		cmd := exec.CommandContext(ctx, "sh", "-c", proofHead(true)+HolderScript(tg, "app-dev", &SyncOptions{From: "vm1:app/prod", ID: "1.2", Reset: reset}, false))
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + root, "FAKE_ROOT=" + root, "FAKE_ACTIVITY=" + lines}
		cmd.Stdin = strings.NewReader("")
		cmd.WaitDelay = time.Second
		_ = cmd.Run()
		cancel()
		note := regexp.MustCompile(`(?m)^note ` + activity.KindLockGaveUp + ` --lock release .* --asked (\S+) `).FindStringSubmatch(readFile(lines))
		if note == nil || note[1] != word {
			t.Errorf("a %s's release lock given up: %v\n%s", word, note, readFile(lines))
		}
	}
}

// Bug (review 2): a plain directory's --vars edit leaves its lock, .devopsy/.env.lock, in the
// project's checkout, which the next release from that checkout uploads (excluded lists
// .devopsy/.env and the other server-side files, not it) and git lists as untracked (a
// project's .gitignore names /.devopsy/.env); TestVarsScripts' "nothing else is created" no
// longer holds.
func TestReview2PlainLockStaysOutOfARelease(t *testing.T) {
	t.Parallel()
	project := gitProject(t)
	tp := &Target{Name: "main", Host: "h", Path: filepath.Base(project)}
	runVarsScript(t, filepath.Dir(project), VarsSetScript(tp, nil, nil), "TOKEN='x'\n")
	got, err := Files(repoAt(project), ModeImage)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(got, func(f string) bool { return strings.HasPrefix(f, ".devopsy/.env") }) {
		t.Errorf("a release from the plain directory carries its edits' state: %q", got)
	}
}
