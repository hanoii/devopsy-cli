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
// run by release.yml with the latest release GitHub published): its path is printed when it holds
// the section, nothing when it is empty, and a tag is refused when the file still holds steps the
// published release did, never emptied since, new steps added to them or not, or when that
// release has no tag to read the file against. A tag after one whose release failed, which
// published nothing, and a run again of the published tag pass.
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
	// commit writes the file (removes it for remove) and commits, tagging the commit when tag
	// is given.
	commit := func(notes, tag string) {
		t.Helper()
		path := filepath.Join(repo, "UPGRADE-NEXT.md")
		if notes == "remove" {
			os.Remove(path)
		} else if err := os.WriteFile(path, []byte(notes), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("commit", "-q", "--allow-empty", "-m", "a change")
		if tag != "" {
			git("tag", tag)
		}
	}
	header := func(tag, published string) (string, bool) {
		t.Helper()
		cmd := exec.Command(bin, tag, published)
		cmd.Dir = repo
		out, err := cmd.Output()
		return string(out), err == nil
	}
	git("init", "-q")
	steps := "## Before you upgrade\n\n### A step\n"
	more := steps + "\n### Another step\n"
	commit("remove", "v0.1.0")
	commit(steps, "v0.2.0")
	if out, ok := header("v0.2.0", "v0.1.0"); !ok || out != "UPGRADE-NEXT.md\n" {
		t.Errorf("steps after a release with none: %q %v", out, ok)
	}
	if out, ok := header("v0.2.0", ""); !ok || out != "UPGRADE-NEXT.md\n" {
		t.Errorf("steps with no release published yet: %q %v", out, ok)
	}
	// A published release with no tag here leaves nothing to read the file against.
	if out, ok := header("v0.2.0", "v9.9.9"); ok {
		t.Errorf("a published release with no tag here: %q", out)
	}
	// v0.2.0's release failed: v0.2.1, the file unchanged, still has its steps to publish.
	commit(steps, "v0.2.1")
	if out, ok := header("v0.2.1", "v0.1.0"); !ok || out != "UPGRADE-NEXT.md\n" {
		t.Errorf("a tag after a failed release: %q %v", out, ok)
	}
	// v0.2.1 published; its run again passes.
	if out, ok := header("v0.2.1", "v0.2.1"); !ok || out != "UPGRADE-NEXT.md\n" {
		t.Errorf("the published tag run again: %q %v", out, ok)
	}
	commit(steps, "v0.3.0")
	if out, ok := header("v0.3.0", "v0.2.1"); ok {
		t.Errorf("the published release's steps, never emptied: %q", out)
	}
	commit(more, "v0.3.1")
	if out, ok := header("v0.3.1", "v0.2.1"); ok {
		t.Errorf("the published release's steps with a new one, never emptied: %q", out)
	}
	commit("", "")
	commit(more, "v0.4.0")
	if out, ok := header("v0.4.0", "v0.2.1"); !ok || out != "UPGRADE-NEXT.md\n" {
		t.Errorf("steps written after the file was emptied: %q %v", out, ok)
	}
	commit("", "v0.5.0")
	if out, ok := header("v0.5.0", "v0.4.0"); !ok || out != "" {
		t.Errorf("no steps: %q %v", out, ok)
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
