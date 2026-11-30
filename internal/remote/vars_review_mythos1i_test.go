package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// BUG (review mythos1i, round 1): InheritWriteScript reads what the child's current release
// takes through a pipe (devopsy --release-inherit takes | tr), whose status is tr's, so set -e
// never sees the read fail. A server's devopsy that fails there (its release's config no
// longer reads, it was killed) is taken for a release that takes nothing: the script replaces
// the child's inherit.env with an empty file and exits 0, --inherit then says "inherited
// into", and a sync goes on with an empty pending file. A read that fails must fail the write
// before the file changes.
func TestInheritWriteFailsWhenTakesCannotBeRead(t *testing.T) {
	t.Parallel()
	root, bin := t.TempDir(), t.TempDir()
	tg := &Target{Name: "dev", Host: "h", Path: "app/dev"}
	base := filepath.Join(root, "app", "dev")
	for _, d := range []string{filepath.Join(base, "current", ".devopsy"), filepath.Join(base, "releases")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, pending := range []string{"", "1.2"} {
		file := filepath.Join(base, "shared", InheritFile)
		if pending != "" {
			file = filepath.Join(base, SyncInheritPending(pending))
		}
		write(t, file, "A='old'\n")
		write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n")
		// The release's own devopsy fails to say what it takes, as on a config it cannot read.
		write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\n[ \"$1\" != --stdin-guard ] || exec cat\nif [ \"$1\" = --release-inherit ]; then echo \"the release's inherit: unknown key\" >&2; exit 1; fi\nprintf 'root=%s\\nimages=%s\\nkeep=5\\nmax_keep=5\\n' \""+root+"\" \""+root+"\"\n")
		for _, f := range []string{"flock", "devopsy"} {
			if err := os.Chmod(filepath.Join(bin, f), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("sh", "-c", InheritWriteScript(tg, nil, pending))
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		cmd.Stdin = strings.NewReader(GatedInput("A='new'\n"))
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Errorf("pending %q: the write exits 0 though the release could not say what it takes:\n%s", pending, out)
		}
		if got := readFile(file); got != "A='old'\n" {
			t.Errorf("pending %q: the inherited variables after a read that failed: %q, want them as they were", pending, got)
		}
	}
}
