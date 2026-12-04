package update

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/sources"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// UPGRADE-NEXT.md opens a release as its "Before you upgrade" section (scripts/release-header,
// run by release.yml): its path is printed when it holds the section, nothing when it is empty,
// and a tag is refused when the file is unchanged since the previous tag, the previous release's
// steps never emptied after it, which would be published again.
func TestReleaseHeader(t *testing.T) {
	t.Parallel()
	script, err := os.ReadFile(filepath.Join(sources.Root(t), "scripts", "release-header"))
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	bin := filepath.Join(t.TempDir(), "release-header")
	if err := testfile.Write(bin, script, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	release := func(notes, tag string) (string, bool) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, "UPGRADE-NEXT.md"), []byte(notes), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("commit", "-q", "--allow-empty", "-m", tag)
		git("tag", tag)
		cmd := exec.Command(bin, tag)
		cmd.Dir = repo
		out, err := cmd.Output()
		return string(out), err == nil
	}
	git("init", "-q")
	steps := "## Before you upgrade\n\n### A step\n"
	if out, ok := release(steps, "v0.1.0"); !ok || out != "UPGRADE-NEXT.md\n" {
		t.Errorf("the first release with steps: %q %v", out, ok)
	}
	if out, ok := release(steps, "v0.2.0"); ok {
		t.Errorf("the previous release's steps, never emptied: %q", out)
	}
	if out, ok := release("", "v0.3.0"); !ok || out != "" {
		t.Errorf("no steps: %q %v", out, ok)
	}
	if out, ok := release(steps, "v0.4.0"); !ok || out != "UPGRADE-NEXT.md\n" {
		t.Errorf("steps written again after a release without them: %q %v", out, ok)
	}
}

// UPGRADE-NEXT.md is empty, or the whole "Before you upgrade" section a release opens with:
// release.yml passes it to GoReleaser as it is, above the changelog's own heading.
func TestUpgradeNextIsTheSection(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(sources.Root(t), "UPGRADE-NEXT.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > 0 && !strings.HasPrefix(string(data), "## Before you upgrade\n") {
		t.Errorf("UPGRADE-NEXT.md starts otherwise:\n%.200s", data)
	}
}
