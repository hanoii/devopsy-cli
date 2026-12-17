package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Review 1 (Opus), a bug: a script's lock wait given up names what asked only where the script
// set act_kind or act_asked before its wait, which the activation (act_asked) and the keys'
// scripts do and no other script does. Every other script whose wait comes before its
// operation's helpers (a release's upload behind another release, a reload, a removal of
// releases, a snapshot's export and import) or that has no operation of its own (an --export,
// an --import, whose operation is Go's) writes its lock-gave-up note with no asked, though the
// plan has asked "the kind of the operation where there is one, else devopsy's own flag".
func TestReview1OpusGaveUpNamesWhatAsked(t *testing.T) {
	t.Parallel()
	tg := &Target{Name: "prod", Host: "h", Path: "app/prod", Project: &Project{Name: "app"}}
	for name, script := range map[string]string{
		"upload":          UploadScript(tg, false),
		"reload":          ReloadScript(tg, "app"),
		"releases remove": ReleasesRemoveScript(tg, "app", []string{"1"}, false),
		"snapshot export": SnapshotExportScript(tg, "s1"),
		"snapshot import": SnapshotImportScript(tg, "app"),
		"export":          ExportScript(tg, "app", "db"),
		"import":          ImportScript(tg, "app", "db", "END", ""),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, bin := t.TempDir(), t.TempDir()
			code := filepath.Join(root, "app", "prod", "releases", "1", "code")
			if err := os.MkdirAll(filepath.Join(code, ".devopsy"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, "app", "prod", "shared"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("releases/1/code", filepath.Join(root, "app", "prod", "current")); err != nil {
				t.Fatal(err)
			}
			lines := filepath.Join(t.TempDir(), "lines")
			// Every lock always held: its wait gives up at once.
			write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 1\n")
			write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\n"+sayCase()+"[ \"$1\" != --stdin-guard ] || exec cat\nprintf 'root=%s\\nimages=%s\\nkeep=5\\nmax_keep=5\\nfeatures="+FeaturesList()+"\\n' \""+root+"\" \""+root+"\"\n")
			for _, f := range []string{"flock", "devopsy"} {
				if err := os.Chmod(filepath.Join(bin, f), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", "-c", proofHead(true)+script)
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ACTIVITY=" + lines}
			cmd.Stdin = strings.NewReader("")
			out, _ := cmd.CombinedOutput()
			var note string
			for _, l := range strings.Split(readFile(lines), "\n") {
				if strings.HasPrefix(l, "note "+activity.KindLockGaveUp+" ") {
					note = l
				}
			}
			if note == "" {
				t.Fatalf("no lock-gave-up note (exit %d):\n%s\nlines:\n%s", cmd.ProcessState.ExitCode(), out, readFile(lines))
			}
			if !regexp.MustCompile(` --asked \S`).MatchString(note) {
				t.Errorf("its lock-gave-up names nothing that asked: %q", note)
			}
		})
	}
}
