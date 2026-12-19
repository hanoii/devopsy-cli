package remote

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/gitrepo"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/layout"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/sources"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	// A fake devopsy says what scripts say (--say) as the real one does,
	// so the calls it records are the scripts' own.
	if base := filepath.Base(path); (base == "devopsy" || base == "devopsy.fake") && strings.HasPrefix(content, "#!/bin/sh\n") {
		content = "#!/bin/sh\n" + sayCase() + strings.TrimPrefix(content, "#!/bin/sh\n")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testfile.Write(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// gitProject makes a git repository with a .devopsy/ project and some state
// that must never be released.
func gitProject(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write(t, filepath.Join(root, ".gitignore"), "/ignored.txt\n/.devopsy/.env\n/.devopsy/mnt\n")
	write(t, filepath.Join(root, "app.php"), "<?php\n")
	write(t, filepath.Join(root, "src", "lib.php"), "<?php\n")
	write(t, filepath.Join(root, "ignored.txt"), "no\n")
	write(t, filepath.Join(root, "untracked.txt"), "yes\n")
	write(t, filepath.Join(root, ".devopsy", "compose.yaml"), "services: {}\n")
	write(t, filepath.Join(root, ".devopsy", "commands", "deploy"), "#!/bin/sh\n")
	write(t, filepath.Join(root, ".devopsy", ".env"), "SECRET=1\n")
	write(t, filepath.Join(root, ".devopsy", "compose.override.yaml"), "services: {}\n")
	write(t, filepath.Join(root, ".devopsy", "mnt", "data", "db"), "data\n")
	write(t, filepath.Join(root, ".devopsy", LocalConfigFile), "targets: {mine: {}}\n")
	if err := os.Symlink("app.php", filepath.Join(root, "link.php")); err != nil {
		t.Fatal(err)
	}
	testfile.Git(t, root, "init", "-q")
	testfile.Git(t, root, "add", ".gitignore", "app.php", "src", ".devopsy/compose.yaml", ".devopsy/commands", "link.php")
	testfile.Git(t, root, "commit", "-q", "-m", "init")
	return root
}

func TestFilesImageMode(t *testing.T) {
	t.Parallel()
	root := gitProject(t)
	got, err := Files(repoAt(root), ModeImage)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".devopsy/commands/deploy", ".devopsy/compose.yaml"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestFilesBuildMode(t *testing.T) {
	t.Parallel()
	root := gitProject(t)
	got, err := Files(repoAt(root), ModeBuild)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		".devopsy/commands/deploy", ".devopsy/compose.yaml", ".gitignore",
		"app.php", "link.php", "src/lib.php", "untracked.txt",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

// A nested repository's .git stays out of a release, a directory or a file (a submodule's, a
// worktree's), at any depth, .devopsy/'s in image mode too: git lists an untracked nested
// repository as one directory, which the release walks whole.
func TestFilesLeaveNestedGitOut(t *testing.T) {
	t.Parallel()
	root := gitProject(t)
	inner := filepath.Join(root, "inner")
	testfile.Git(t, root, "init", "-q", inner)
	write(t, filepath.Join(inner, "lib.php"), "<?php\n")
	write(t, filepath.Join(root, ".devopsy", "tool", ".git"), "gitdir: /elsewhere\n")
	write(t, filepath.Join(root, ".devopsy", "tool", "run"), "#!/bin/sh\n")
	for _, mode := range []string{ModeBuild, ModeImage} {
		got, err := Files(repoAt(root), mode)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range got {
			if slices.Contains(strings.Split(f, "/"), ".git") {
				t.Errorf("%s mode uploads %s", mode, f)
			}
		}
		if !slices.Contains(got, ".devopsy/tool/run") || mode == ModeBuild && !slices.Contains(got, "inner/lib.php") {
			t.Errorf("%s mode: %q", mode, got)
		}
	}
}

// Build mode refuses, with its own remedies, a project in no repository (make it one, by a git
// init that runs when copied), one in a repository where git fails (git's words, never git
// init), and one its repository's list leaves out whole, naming that repository's top, whether
// it is the project's or above it.
func TestFilesBuildModeRefusals(t *testing.T) {
	t.Parallel()
	// Its git init, copied into a shell in any directory, makes the project a repository, a
	// path a shell reads (a space) quoted.
	outside := filepath.Join(t.TempDir(), "my app")
	write(t, filepath.Join(outside, ".devopsy", "compose.yaml"), "services: {}\n")
	_, err := Files(repoAt(outside), ModeBuild)
	offered := ""
	for _, r := range report.Remedies(err) {
		for _, c := range r.Cmds {
			if strings.HasPrefix(c, "git init ") {
				offered = c
			}
		}
	}
	if err == nil || !strings.Contains(err.Error(), "is in no git repository") || offered == "" {
		t.Fatalf("outside a repository: %v, %v", err, report.Remedies(err))
	}
	sh := exec.Command("sh", "-c", offered)
	sh.Dir = t.TempDir()
	sh.Env = testfile.GitEnv(os.Environ())
	if out, err := sh.CombinedOutput(); !repoAt(outside).In() {
		t.Errorf("%q, copied, left %s in no repository: %v\n%s", offered, outside, err, out)
	}

	broken := t.TempDir()
	testfile.GitBroken(t, broken)
	write(t, filepath.Join(broken, ".devopsy", "compose.yaml"), "services: {}\n")
	if _, err := Files(repoAt(broken), ModeBuild); err == nil || !strings.Contains(err.Error(), "git ls-files failed in "+broken) || len(report.Details(err)) == 0 || len(report.Remedies(err)) != 0 {
		t.Errorf("git failing: %v, %q, %v", err, report.Details(err), report.Remedies(err))
	}

	// A home directory kept in git, everything ignored but what it lists.
	outer, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	testfile.GitAllowlist(t, outer)
	app := filepath.Join(outer, "app")
	write(t, filepath.Join(app, ".devopsy", "compose.yaml"), "services: {}\n")
	write(t, filepath.Join(app, "index.php"), "<?php\n")
	if _, err := Files(repoAt(app), ModeBuild); err == nil || !strings.Contains(err.Error(), app+" is in the repository "+outer+", which ignores it") || !slices.ContainsFunc(report.Remedies(err), func(r report.Remedy) bool { return slices.Contains(r.Cmds, "git init "+app) }) {
		t.Errorf("ignored by an outer repository: %v, %v", err, report.Remedies(err))
	}
	// Its own repository leaving it all out.
	own, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	testfile.Git(t, own, "init", "-q")
	write(t, filepath.Join(own, ".git", "info", "exclude"), "*\n")
	write(t, filepath.Join(own, ".devopsy", "compose.yaml"), "services: {}\n")
	if _, err := Files(repoAt(own), ModeBuild); err == nil || !strings.Contains(err.Error(), "the repository "+own+" ignores all of them") {
		t.Errorf("ignored by its own repository: %v", err)
	}
}

// A project reached by a path in another case than its directory's (a case-insensitive
// filesystem, macOS's default) is its repository's top when its directory is: git spells the top
// its own way, and its prefix, never the paths compared, says whether the project is the top.
func TestRepositoryOfAPathInAnotherCase(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root := filepath.Join(base, "Shop")
	write(t, filepath.Join(root, ".devopsy", "compose.yaml"), "services: {}\n")
	typed := filepath.Join(base, "shop")
	if _, err := os.Stat(typed); err != nil {
		t.Skip("a case-sensitive filesystem")
	}
	testfile.Git(t, root, "init", "-q")
	top, outer, err := RepositoryOf(repoAt(typed))
	if err != nil || outer {
		t.Errorf("%s, its repository's top typed in another case: top %s, outer %v, %v", typed, top, outer, err)
	}
}

// repoAt is root's gitrepo.Repo with the test's git, its config off.
func repoAt(root string) gitrepo.Repo {
	return gitrepo.At(root, testfile.GitEnv(os.Environ()))
}

// Pack carries git's modes, whatever the checkout's: a 0600 file (ddev's
// Mutagen writes those) as 0644, an executable one as 0755.
func TestPack(t *testing.T) {
	t.Parallel()
	root := gitProject(t)
	for name, mode := range map[string]os.FileMode{"app.php": 0o600, "src/lib.php": 0o664, ".devopsy/commands/deploy": 0o700} {
		if err := os.Chmod(filepath.Join(root, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	files, err := Files(repoAt(root), ModeBuild)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	extra := map[string][]byte{RecordFile: []byte(`{"mode":"x"}`), TargetEnvFile: []byte("A='1'\n")}
	var read int64
	if err := Pack(&buf, root, files, extra, func(n int64) { read += n }); err != nil {
		t.Fatal(err)
	}
	if size, err := Size(root, files); err != nil || size == 0 || read != size {
		t.Fatalf("progress counted %d bytes, Size %d (%v)", read, size, err)
	}
	gz, err := gzip.NewReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	entries := map[string]*tar.Header{}
	contents := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		entries[hdr.Name] = hdr
		b, _ := io.ReadAll(tr)
		contents[hdr.Name] = string(b)
	}
	if len(entries) != len(files)+2 {
		t.Fatalf("%d entries for %d files", len(entries), len(files))
	}
	if h := entries["code/link.php"]; h == nil || h.Typeflag != tar.TypeSymlink || h.Linkname != "app.php" {
		t.Fatalf("symlink not kept: %+v", h)
	}
	if contents[RecordFile] != `{"mode":"x"}` || contents[TargetEnvFile] != "A='1'\n" || contents["code/app.php"] != "<?php\n" {
		t.Fatalf("contents: %q", contents)
	}
	for name, want := range map[string]int64{"code/app.php": 0o644, "code/src/lib.php": 0o644, "code/.devopsy/commands/deploy": 0o755, "code/.devopsy/compose.yaml": 0o644} {
		if h := entries[name]; h == nil || h.Mode != want {
			t.Errorf("%s: mode %o, want %o", name, h.Mode, want)
		}
	}
}

// A release's record: the commit, when it holds the project's directory, its branch, and changes
// in the project's directory alone, untracked ones whatever the operator's config; no commit
// outside a repository, before a first commit, or from a commit that does not hold the project
// (ignored by an outer repository, never added, only staged); git failing, or a branch naming
// no valid commit, an error. Git is the environment's.
func TestNewRecord(t *testing.T) {
	t.Parallel()
	lookup := func(string) string { return "" }
	record := func(t *testing.T, dir string, environ ...string) (Record, error) {
		t.Helper()
		return NewRecord(gitrepo.At(dir, append(testfile.GitEnv(os.Environ()), environ...)), ModeBuild, lookup)
	}
	head := func(t *testing.T, dir string) string {
		return strings.TrimSpace(testfile.Git(t, dir, "rev-parse", "HEAD"))
	}
	commit := func(t *testing.T, dir string, args ...string) {
		testfile.Git(t, dir, append([]string{"add"}, args...)...)
		testfile.Git(t, dir, "commit", "-qm", "c")
	}

	t.Run("project at the top", func(t *testing.T) {
		t.Parallel()
		root := gitProject(t)
		r, err := record(t, root)
		branch := strings.TrimSpace(testfile.Git(t, root, "symbolic-ref", "--short", "HEAD"))
		if err != nil || r.Commit != head(t, root) || r.Branch != branch || !r.Dirty || r.Mode != ModeBuild {
			t.Fatalf("%+v, %v", r, err)
		}
		r.Stamp(time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC))
		if r.Time != "2026-10-05T12:00:00Z" {
			t.Errorf("stamped %q", r.Time)
		}
		if r, err := record(t, t.TempDir()); err != nil || r.Commit != "" {
			t.Errorf("outside git: %+v, %v", r, err)
		}
		// The environment's git: none in its PATH is an error.
		if _, err := record(t, root, "PATH="+t.TempDir()); err == nil || !strings.Contains(err.Error(), "git is not in PATH") {
			t.Errorf("no git in the environment's PATH: %v", err)
		}
	})

	t.Run("dirty inside the project only", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		app := filepath.Join(repo, "app")
		testfile.Git(t, repo, "init", "-q")
		write(t, filepath.Join(app, ".devopsy", "compose.yaml"), "services: {}\n")
		write(t, filepath.Join(repo, "elsewhere.txt"), "x\n")
		commit(t, repo, "-A")
		write(t, filepath.Join(repo, "elsewhere.txt"), "changed\n")
		write(t, filepath.Join(repo, "untracked.txt"), "x\n")
		if r, err := record(t, app); err != nil || r.Commit != head(t, repo) || r.Dirty {
			t.Errorf("changes outside the project: %+v, %v", r, err)
		}
		// An untracked file, which the operator's config would hide.
		testfile.Git(t, repo, "config", "status.showUntrackedFiles", "no")
		write(t, filepath.Join(app, "new.txt"), "x\n")
		if r, err := record(t, app); err != nil || !r.Dirty {
			t.Errorf("an untracked file in the project: %+v, %v", r, err)
		}
	})

	t.Run("no commit yet", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		testfile.Git(t, repo, "init", "-q")
		write(t, filepath.Join(repo, "a"), "a\n")
		if r, err := record(t, repo); err != nil || r.Commit != "" || r.Branch != "" || r.Dirty {
			t.Errorf("%+v, %v", r, err)
		}
	})

	t.Run("a branch naming no valid commit", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		testfile.Git(t, repo, "init", "-q")
		write(t, filepath.Join(repo, "a"), "a\n")
		commit(t, repo, "a")
		ref := strings.TrimSpace(testfile.Git(t, repo, "symbolic-ref", "HEAD"))
		write(t, filepath.Join(repo, ".git", ref), "garbage\n")
		if r, err := record(t, repo); err == nil {
			t.Errorf("no error: %+v", r)
		}
	})

	t.Run("git failing", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		testfile.GitBroken(t, dir)
		if _, err := record(t, dir); err == nil || !strings.Contains(err.Error(), "git status failed") {
			t.Errorf("%v", err)
		}
		// A tree above the project's that git cannot read (a corrupt repository, a partial clone
		// that cannot fetch): git cannot tell whether the commit holds the project.
		repo := t.TempDir()
		app := filepath.Join(repo, "sites", "app")
		write(t, filepath.Join(app, ".devopsy", "compose.yaml"), "services: {}\n")
		testfile.Git(t, repo, "init", "-q")
		commit(t, repo, "-A")
		tree := strings.TrimSpace(testfile.Git(t, repo, "rev-parse", "HEAD:sites"))
		if err := os.Remove(filepath.Join(repo, ".git", "objects", tree[:2], tree[2:])); err != nil {
			t.Fatal(err)
		}
		if r, err := record(t, app); err == nil {
			t.Errorf("sites' tree unreadable: no error, recorded %+v", r)
		}
	})

	t.Run("a commit that does not hold the project", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		testfile.GitAllowlist(t, repo, "kept/")
		for _, name := range []string{"ignored", "kept", "staged"} {
			write(t, filepath.Join(repo, name, ".devopsy", "compose.yaml"), "services: {}\n")
		}
		testfile.Git(t, repo, "add", "-f", "staged")
		for _, name := range []string{"ignored", "kept", "staged"} {
			if r, err := record(t, filepath.Join(repo, name)); err != nil || r.Commit != "" || r.Dirty {
				t.Errorf("%s: %+v, %v", name, r, err)
			}
		}
	})

	t.Run("a detached HEAD", func(t *testing.T) {
		t.Parallel()
		root := gitProject(t)
		sha := head(t, root)
		testfile.Git(t, root, "checkout", "-q", "--detach")
		vars := func(kv ...string) func(string) string {
			m := map[string]string{}
			for i := 0; i < len(kv); i += 2 {
				m[kv[i]] = kv[i+1]
			}
			return func(k string) string { return m[k] }
		}
		for _, c := range []struct {
			name   string
			lookup func(string) string
			want   string
		}{
			{"outside CI", vars(), ""},
			{"GitHub, a branch", vars("GITHUB_ACTOR", "a", "GITHUB_REF_NAME", "main", "GITHUB_SHA", sha), "main"},
			{"GitHub, a pull request", vars("GITHUB_ACTOR", "a", "GITHUB_HEAD_REF", "feature", "GITHUB_REF", "refs/pull/12/merge", "GITHUB_REF_NAME", "12/merge", "GITHUB_SHA", sha), "feature"},
			// pull_request_target sets GITHUB_HEAD_REF too, its GITHUB_SHA the base branch's.
			{"GitHub, a pull_request_target job", vars("GITHUB_ACTOR", "a", "GITHUB_EVENT_NAME", "pull_request_target", "GITHUB_REF", "refs/heads/main", "GITHUB_REF_NAME", "main", "GITHUB_BASE_REF", "main", "GITHUB_HEAD_REF", "feature", "GITHUB_SHA", sha), "main"},
			{"GitHub, another commit", vars("GITHUB_ACTOR", "a", "GITHUB_REF_NAME", "main", "GITHUB_SHA", "0123"), ""},
			{"GitLab, a branch or a tag", vars("GITLAB_USER_LOGIN", "a", "CI_COMMIT_REF_NAME", "v1.2.0", "CI_COMMIT_SHA", sha), "v1.2.0"},
			{"GitLab, a merge request", vars("GITLAB_USER_LOGIN", "a", "CI_MERGE_REQUEST_SOURCE_BRANCH_NAME", "feature", "CI_COMMIT_REF_NAME", "main", "CI_COMMIT_SHA", sha), "feature"},
			{"GitLab, another commit", vars("GITLAB_USER_LOGIN", "a", "CI_COMMIT_REF_NAME", "main", "CI_COMMIT_SHA", "0123"), ""},
		} {
			r, err := NewRecord(repoAt(root), ModeBuild, c.lookup)
			if err != nil || r.Commit != sha || r.Branch != c.want {
				t.Errorf("%s: %+v, %v, want branch %q", c.name, r, err, c.want)
			}
		}
	})

	t.Run("a commit that holds the project", func(t *testing.T) {
		t.Parallel()
		// An allowlist at the top, the project there.
		top := t.TempDir()
		testfile.GitAllowlist(t, top)
		write(t, filepath.Join(top, ".devopsy", "compose.yaml"), "services: {}\n")
		// A project whose .devopsy/ alone is ignored, force-added files kept.
		sub := filepath.Join(top, "app")
		write(t, filepath.Join(sub, ".gitignore"), "/.devopsy/\n")
		write(t, filepath.Join(sub, ".devopsy", "compose.yaml"), "services: {}\n")
		write(t, filepath.Join(sub, "index.php"), "<?php\n")
		commit(t, top, "-f", "app/.gitignore", "app/index.php")
		// A worktree, its .git a file.
		wt := filepath.Join(t.TempDir(), "wt")
		testfile.Git(t, top, "worktree", "add", "-q", wt)
		for _, dir := range []string{top, sub, wt} {
			if r, err := record(t, dir); err != nil || r.Commit != head(t, top) {
				t.Errorf("%s: %+v, %v", dir, r, err)
			}
		}
	})
}

// A record's commit is its branch's and its first 10 characters, the commit alone without a
// branch, as --releases shows it, a dirty tree's mark its own.
func TestRecordCommitWords(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		r          Record
		words, src string
	}{
		{Record{Mode: ModeImage}, "", "image"},
		{Record{Mode: ModeImage, Commit: "0123456789abcdef", Branch: "main"}, "main@0123456789", "image main@0123456789"},
		{Record{Mode: ModeBuild, Commit: "0123456789abcdef", Dirty: true}, "0123456789", "build 0123456789+dirty"},
	} {
		if got := c.r.CommitWords(); got != c.words {
			t.Errorf("%+v: %q, want %q", c.r, got, c.words)
		}
		if got := (Release{ID: "1", Record: c.r}).cells()[2]; got != c.src {
			t.Errorf("%+v in --releases: %q, want %q", c.r, got, c.src)
		}
	}
}

// A new release is newer than every release there: the server's second,
// or one past the newest when two land in one second or older ids came
// from a clock ahead of it.
func TestNextReleaseID(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 20, 12, 0, 0, 500, time.UTC)
	for _, c := range []struct {
		ids  []string
		want string
	}{
		{nil, "20261020120000"},
		{[]string{"20261020115959", "x.tmp", "notes"}, "20261020120000"},
		{[]string{"20261020120000"}, "20261020120001"},
		{[]string{"20261020120000", "20261231235959", "20261020110000"}, "20270101000000"},
	} {
		if got := NextReleaseID(now, c.ids); got != c.want {
			t.Errorf("%v: %s, want %s", c.ids, got, c.want)
		}
	}
}

// Every file a sync leaves in an environment's directory starts with
// .devopsy-sync., so they read as one family there; its activity record is
// the activity's family (activity.RecordPrefix), every operation's.
func TestSyncFilesPrefixed(t *testing.T) {
	t.Parallel()
	tg := &Target{Name: "prod", Host: "h", Path: "app/prod", Project: &Project{Name: "app"}}
	scripts := HolderScript(tg, "app-prod", &SyncOptions{From: "vm1:prod"}, activity.KindSync) + PushScript(tg, "app-prod", nil) +
		ExportScript(tg, "app-prod", "db") + ImportScript(tg, "app-prod", "db", "end", "") + StatusScript(tg) +
		ClaimWriteScript("$base", "1.2") + SyncClaimScript("$base", "1.2", "db", "app-dev", "wipe")
	for _, m := range regexp.MustCompile(`\$base/(\.[A-Za-z0-9_.-]*sync[A-Za-z0-9_.-]*)`).FindAllStringSubmatch(scripts, -1) {
		if !strings.HasPrefix(m[1], ".devopsy-sync.") && !strings.HasPrefix(m[1], activity.RecordPrefix) {
			t.Errorf("a sync's file not prefixed: %s", m[1])
		}
	}
}

func TestQuote(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"plain", "with space", "it's", `a"b$c\d`, "", "-n"} {
		out, err := exec.Command("sh", "-c", "printf '%s' "+Quote(s)).Output()
		if err != nil || string(out) != s {
			t.Errorf("%q: got %q (%v)", s, out, err)
		}
	}
}

// allScripts is every script sent to a server, by name.
func allScripts() map[string]string {
	tg := &Target{Name: "prod", Host: "h", Path: "it's app/prod", Mode: ModeImage}
	return map[string]string{
		"upload":          UploadScript(tg, activity.KindRelease, false),
		"rebooted":        RebootedScript(tg, 4242),
		"upload sync":     UploadScript(tg, activity.KindRelease, true),
		"activate":        ActivateScript(tg, "20261005120000", "", Phases{Run: []string{"deploy"}}, nil),
		"activate+cmd":    ActivateScript(tg, "20261005120000", "app", Phases{Before: [][]string{{"x"}}, Prepare: [][]string{{"secrets"}}, Run: []string{"deploy", "a b"}, After: [][]string{{"warm"}}}, nil),
		"rollback":        RollbackScript(tg, ""),
		"run":             RunScript(tg, "app", []string{"logs", "-f"}),
		"releases":        ReleasesScript(tg),
		"releases remove": ReleasesRemoveScript(tg, "app", []string{"1", "2"}, false),
		"shell":           ShellScript(tg),
		"vars":            VarsReadScript(&Target{Path: "app/a/prod", Levels: []Level{{Name: "project", Dir: "app"}, {Name: "instance", Dir: "app/a"}}}, nil, true),
		"vars set":        VarsSetScript(tg, nil, []string{"A", "B"}),
		"vars unset":      VarsUnsetScript(tg, &Level{Name: "project", Dir: "app"}, []string{"A"}),
		"parent read":     ParentReadScript(&Target{Path: "app/a/prod", Levels: []Level{{Name: "project", Dir: "app"}, {Name: "instance", Dir: "app/a"}}}, "vm2:dev", activity.KindInherit),
		"inherit write":   InheritWriteScript(tg, []string{"A", "B"}, "", "vm1:prod", activity.KindSync),
		"inherit pending": InheritWriteScript(tg, []string{"A", "B"}, "1.2", "vm1:prod", activity.KindSync),
		"inherit current": InheritWriteScript(tg, nil, "1.2", "vm1:prod", activity.KindSync),
		"inherit only":    InheritWriteScript(tg, nil, "", "vm1:prod", activity.KindInherit),
		"keys read":       KeysReadScript("", ""),
		"status":          StatusScript(tg),
		"server info":     ServerInfoScript(&Target{Host: "h"}),
		"gc list":         GCScript(&Target{Host: "h"}, "list"),
		"gc remove":       GCScript(&Target{Host: "h"}, "remove"),
		"gc listed":       GCScript(&Target{Host: "h"}, "remove-listed"),
		"keys add":        KeysAddScript("", ""),
		"keys remove":     KeysRemoveScript("", ""),
		"keys line":       KeysRemoveLineScript("", ""),
		"keys for":        KeysRemoveScript("devopsy-shop", "") + KeysAddScript("devopsy-shop", ""),
		"project users":   ProjectUsersScript(&Target{Host: "h"}, []string{"add", "shop"}),
		"user destroy":    ProjectUsersScript(&Target{Host: "h"}, []string{"remove", "shop", "--destroy", "--list"}),
		"user delete":     DoorUserDeleteScript,
		"destroy":         DestroyScript(tg, "app"),
		"reload":          ReloadScript(tg, "app"),
		"vars hint":       VarsHintScript(tg),
		"environments":    EnvironmentsScript(&Target{Host: "h", Project: &Project{Name: "app"}}),
		"environments+i":  EnvironmentsScript(&Target{Host: "h", Project: &Project{Name: "app", Instances: true}}),
		"role holders":    RoleHoldersScript(tg, "proxy"),
		"root shell":      RootShellScript(&Target{Host: "h"}),
		"upgrade":         UpgradeScript([]string{"v1.2.3"}),
		"activate+sync":   ActivateScript(tg, "20261005120000", "app", Phases{Prepare: [][]string{{"secrets"}}, Run: []string{"deploy"}}, &SyncOptions{From: "vm1:prod", ID: "1.2", Again: "--release-sync"}),
		"sync only":       ActivateScript(tg, "20261005120000", "app", Phases{Run: []string{"deploy"}}, &SyncOptions{From: "vm1:prod", ID: "1.2"}),
		"holder":          HolderScript(tg, "app-dev", &SyncOptions{From: "vm1:prod", ID: "1.2", Again: "--reset"}, activity.KindSync),
		"holder plain":    HolderScript(tg, "app-dev", &SyncOptions{From: "vm1:prod", ID: "1.2"}, activity.KindSync),
		"holder keyed":    HolderScript(tg, "app-dev", &SyncOptions{From: "vm1:prod", ID: "1.2", Key: "AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g", ParentProjectUser: true, Reset: true}, activity.KindReset),
		"push":            PushScript(tg, "app-prod", map[string]string{SyncToEnv: "devopsy@h2", SyncToDirEnv: "/srv/it's/current/.devopsy"}),
		"push keyed":      PushScript(tg, "app-prod", map[string]string{SyncToEnv: "devopsy@h2", SyncToDirEnv: "/srv/it's/current/.devopsy", SyncKeyedEnv: "1", SyncResetEnv: "1"}),
		"current":         CurrentExistsScript(tg, nil),
		"current parent":  CurrentExistsScript(tg, []string{"sync-push", DataCopyFeature}),
		"parent check":    ParentCheckScript(tg, "app-prod", activity.KindSync, []string{"sync-push"}),
		"receive claim":   SyncClaimScript("/srv/it's", "1.2", "dbdata", "it's-dev", ""),
		"receive reset":   SyncClaimScript("/srv/it's", "1.2", "", "app-dev", SyncExecScript("/srv/it's/current/.devopsy", "app-dev", nil, []string{"--sync-services", "wipe"})),
		"receive shim":    ReceiveShim,
		"exec":            SyncExecScript("/srv/it's/current/.devopsy", "app-dev", map[string]string{SyncFromTargetEnv: "vm1:prod"}, []string{"--sync-services", "import", "db"}),
		"exec list":       SyncExecScript("/srv/it's/current/.devopsy", "app-dev", nil, []string{"--sync-services", "list"}),
		"export":          ExportScript(tg, "app-prod", "it's db"),
		"import":          ImportScript(tg, "app-prod", "it's db", "\nend 0a1b\n", "database"),
		"resolved check":  ResolvedCheckScript(tg),
		"resolved":        ResolvedScript(tg, "app-prod", "it's db"),
		"snapshot":        SnapshotScript(tg, "app-prod", 3),
		"snapshots":       SnapshotsScript(tg, "app-prod"),
		"snapshots rm":    SnapshotsRemoveScript(tg, "app-prod", []string{"20261025120000"}),
		"restore":         RestoreScript(tg, "app-prod", &RestoreOptions{Snapshot: "20261025120000", WithEnv: true, By: "me"}),
		"restore data":    RestoreDataScript(tg, "app-prod", &RestoreOptions{Snapshot: "20261025120000"}),
		"activity":        ActivityScript(tg, "7d", false),
		"activity follow": ActivityScript(tg, "7d", true),
		"forward":         ForwardScript(tg, "app", "db", 5432),
		"root user shell": RootUserShellScript(),
		"activity root":   ActivityRootScript,
		"boot id":         BootIDScript,
		"claim write":     ClaimWriteScript("/srv/it's/app/prod", "1.2"),
		"door host":       DoorHostScript("deploy"),
		"door pieces":     DoorPiecesScript("deploy", "/opt/bin/devopsy"),
		"instance exists": InstanceExistsScript(&Target{Name: "prod", Host: "h", Path: "app/a/prod", Instance: "a", Project: &Project{Name: "app", Instances: true}}),
		"leftover":        LeftoverScript(&Target{Name: "prod", Host: "h", Path: "app/a/prod", Instance: "a", Levels: []Level{{Name: "project", Dir: "app"}, {Name: "instance", Dir: "app/a"}}}, false),
		"leftover purge":  LeftoverScript(&Target{Name: "prod", Host: "h", Path: "app/a/prod", Instance: "a", Levels: []Level{{Name: "project", Dir: "app"}, {Name: "instance", Dir: "app/a"}}}, true),
		"log read":        LogReadScript(tg, "2026"),
		"log save":        LogSaveScript(tg, "20261005120000", false),
		"log append":      LogSaveScript(tg, "20261005120000", true),
		"parent inherit":  ParentInheritScript(tg, activity.KindInherit),
		"prepare":         PrepareScript,
		"users setup":     ProjectUsersSetupScript,
		"reboot":          RebootScript(&Target{Host: "h"}, "look"),
		"snapshot look":   RestoreLookScript(tg, "app-prod", "20261025120000", true, false, false),
		"server setup":    ServerSetupScript(&Target{Host: "h"}, []string{"--yes"}),
		"setup root":      SetupRootScript,
		"snapshot export": SnapshotExportScript(tg, "20261025120000"),
		"snapshot import": SnapshotImportScript(tg, "app-prod"),
		"version":         VersionScript(),
	}
}

// notScripts are the package's exported string builders and values named like a script that are
// none (a path), which allScripts need not hold (TestAllScriptsListsEveryScript).
var notScripts = []string{"FirewallScript"}

// allScripts holds every script the package builds: each exported function returning a string
// and each exported string value whose name ends in Script or Shim is called in it, but those
// notScripts names, so a new script is in every test that reads them all (its marked devopsy
// calls, sh -n) without anyone adding it.
func TestAllScriptsListsEveryScript(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	built, listed := map[string]bool{}, map[string]bool{}
	for _, f := range sources.Go(t, true) {
		if filepath.Dir(f.Path) != filepath.Join("internal", "remote") {
			continue
		}
		af, err := parser.ParseFile(fset, f.Path, f.Data, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				switch {
				case f.Test() && d.Name.Name == "allScripts":
					ast.Inspect(d.Body, func(n ast.Node) bool {
						if id, ok := n.(*ast.Ident); ok {
							listed[id.Name] = true
						}
						return true
					})
				case !f.Test() && d.Recv == nil && d.Name.IsExported() && scriptName(d.Name.Name) && d.Type.Results != nil && len(d.Type.Results.List) == 1:
					if id, ok := d.Type.Results.List[0].Type.(*ast.Ident); ok && id.Name == "string" {
						built[d.Name.Name] = true
					}
				}
			case *ast.GenDecl:
				if f.Test() {
					continue
				}
				for _, s := range d.Specs {
					if vs, ok := s.(*ast.ValueSpec); ok {
						for _, n := range vs.Names {
							if n.IsExported() && scriptName(n.Name) {
								built[n.Name] = true
							}
						}
					}
				}
			}
		}
	}
	if len(built) < 50 {
		t.Fatalf("the control: %d scripts found", len(built))
	}
	for name := range built {
		if !listed[name] && !slices.Contains(notScripts, name) {
			t.Errorf("allScripts does not call %s", name)
		}
	}
}

// withoutSubstitutions is s with each command substitution, $( to its closing parenthesis, left
// out.
func withoutSubstitutions(s string) string {
	var b strings.Builder
	depth := 0
	for i := 0; i < len(s); i++ {
		switch {
		case strings.HasPrefix(s[i:], "$("):
			depth++
			i++
		case depth > 0 && s[i] == '(':
			depth++
		case depth > 0 && s[i] == ')':
			depth--
		case depth == 0:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// scriptName says whether name is a script's, as TestAllScriptsListsEveryScript finds them.
func scriptName(name string) bool {
	return strings.HasSuffix(name, "Script") || strings.HasSuffix(name, "Shim")
}

// TestScriptsDevopsyCalls keeps every script's call of devopsy a command
// with -v too, when devopsyCall puts DEVOPSY_VERBOSE=1 before it: an
// assignment after exec is the command's name, which sh does not find.
// And each call gets the session's token for itself alone: none with an
// assignment before the head's devopsy function, which a shell may keep
// for the rest of the script, every exec of devopsy (nice's too, which
// skip the function) handed it by devopsyCall, and no script exporting
// it, which every tool it runs would get. No call of the function goes
// to the background with redirections of its own: dash keeps the
// session's stderr open in that job, saved for after the call. A call
// whose stderr is /dev/null (the watcher, a trace read from stdout) gets
// no token, by command or exec, and is the one call without it: it says
// nothing the session reads, and holding it would be one more process
// with the token for nothing.
// Not parallel: it sets Verbose.
func TestScriptsDevopsyCalls(t *testing.T) {
	saved := Verbose
	t.Cleanup(func() { Verbose = saved })
	Verbose = true
	assignedExec := regexp.MustCompile(`\bexec +[A-Za-z_][A-Za-z0-9_]*=`)
	assignedCall := regexp.MustCompile(`(^|[\s;&|({'"])[A-Za-z_][A-Za-z0-9_]*=[^\s;&|)]*[ \t]+devopsy\b`)
	execed := regexp.MustCompile(`\b(exec|nice|command)[ \t]+devopsy\b`)
	exported := regexp.MustCompile(`\bexport\b[^\n;]*\b(` + ProofEnv + `|` + ProofVar + `)\b`)
	background := regexp.MustCompile(`(^|[;&|{]\s*)devopsy .*[^&]&$`)
	// A call by the head's function, at a command's start.
	function := regexp.MustCompile(`(^|[;&|({]|\$\(|\bthen|\bdo|\belse|!)[ \t]*devopsy[ \t]`)
	// muted says whether the command from line[i:] (up to a ;, &&, ||, | or a background &, a
	// subshell's redirections included) sends its stderr to /dev/null: what a command
	// substitution in its words does is that substitution's.
	end := regexp.MustCompile(`;|&&|\|\|?|[^<>]&`)
	devnull := regexp.MustCompile(`(^|\s)(2>/dev/null|>/dev/null 2>&1)(\s|\)|$)`)
	muted := func(line string, i int) bool {
		rest := withoutSubstitutions(line[i:])
		if j := end.FindStringIndex(rest); j != nil {
			rest = rest[:j[0]+1]
		}
		return devnull.MatchString(rest)
	}
	for name, s := range allScripts() {
		if m := assignedExec.FindString(s); strings.Contains(s, "DEVOPSY_VERBOSE=1 ") && m != "" {
			t.Errorf("%s: %q runs a variable's assignment as its command", name, m)
		}
		for _, line := range strings.Split(s, "\n") {
			if m := assignedCall.FindString(line); m != "" {
				t.Errorf("%s: %q assigns before the devopsy function:\n%s", name, m, line)
			}
			if m := execed.FindStringIndex(line); m != nil && !strings.Contains(line, ProofEnv+"=") && !muted(line, m[0]) {
				t.Errorf("%s: an exec of devopsy not by devopsyCall:\n%s", name, line)
			}
			for _, m := range regexp.MustCompile(regexp.QuoteMeta(proofAssign)).FindAllStringIndex(line, -1) {
				if muted(line, m[0]) {
					t.Errorf("%s: a devopsy call whose stderr is /dev/null gets the token:\n%s", name, line)
				}
			}
			// From the match's end: one that starts with the separator before the call (|| in
			// "a || devopsy ... 2>/dev/null") would end its command there.
			for _, m := range function.FindAllStringIndex(line, -1) {
				if muted(line, m[1]) {
					t.Errorf("%s: a call of the devopsy function whose stderr is /dev/null gets the token:\n%s", name, line)
				}
			}
			if exported.MatchString(line) {
				t.Errorf("%s: exports the session's token:\n%s", name, line)
			}
			if background.MatchString(strings.TrimSpace(line)) {
				t.Errorf("%s: the devopsy function called in the background, which holds the session's stderr while it runs:\n%s", name, line)
			}
		}
	}
}

// TestScriptsMarkTheirDevopsyCalls keeps every devopsy a script starts nested (NestedEnv), so
// the server's activity log takes a script's own compose calls and reads for no command typed:
// a call by name goes through the head's devopsy function, one text in every head
// (headDevopsy), which holds the marker; every call past it (command, exec, exec nice, a
// bounded one) has the marker's assignment in front, or is one that loads no project
// (--activity-write, --release-settings, --watch-session); and the one call without it is
// RunScript's of the operator's typed words (typedCall). A call added by hand with neither
// fails here.
func TestScriptsMarkTheirDevopsyCalls(t *testing.T) {
	t.Parallel()
	for name, head := range map[string]string{"head": proofHead(false), "tty head": proofHead(true), "taken": ProofTaken(), "read": ProofRead()} {
		if strings.Count(head, "devopsy() {") != 1 || !strings.Contains(head, headDevopsy) || !strings.Contains(headDevopsy, nestedAssign) {
			t.Errorf("%s: its devopsy function is not the one that carries the marker:\n%s", name, head)
		}
	}
	unmarked := []string{ActivityWriteFlag, "--release-settings", WatchSessionFlag}
	call := regexp.MustCompile(`((?:[A-Za-z_][A-Za-z0-9_]*=\S* )*)(?:command |exec (?:nice )?|nice |timeout (?:-s \S+ )?\S+ )devopsy\b *'?([^\s'")]*)`)
	typed := typedCall("app", nil)
	scripts := allScripts()
	scripts["head"] = proofHead(false)
	// A release snapshot's detached tar, a script of its own in a quoted line.
	scripts["release tar"] = releaseTarDetached("app", `"$1"`)
	for name, s := range scripts {
		for _, line := range strings.Split(s, "\n") {
			if strings.Contains(line, "devopsy() {") {
				continue
			}
			for _, m := range call.FindAllStringSubmatch(line, -1) {
				first := m[2]
				switch {
				case strings.Contains(m[1], nestedAssign):
				case slices.Contains(unmarked, first):
				case name == "run" && strings.Contains(line, typed):
				default:
					t.Errorf("%s: a devopsy call with no nested marker:\n%s", name, line)
				}
			}
		}
	}
	if !strings.Contains(scripts["run"], typed) || strings.Contains(typed, nestedAssign) {
		t.Errorf("RunScript's call is not typedCall's, unmarked:\n%s", scripts["run"])
	}
}

// TestRoleHoldersChecksServer keeps the role check, the first session of
// a release with a role, a session like the others: what the release
// needs is checked there (Call.AlsoNeeds), so a server whose devopsy
// lacks it refuses before Docker is asked anything.
func TestRoleHoldersChecksServer(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then printf 'root=/nowhere\\nfeatures=release-settings\\n'; fi\nexit 0\n")
	log := filepath.Join(bin, "docker.log")
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\necho \"$*\" >>"+log+"\n")
	for _, name := range []string{"devopsy", "docker"} {
		if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tg := &Target{Name: "prod", Host: "h", Path: "app/prod", Project: &Project{Name: "app"}}
	cmd := exec.Command("sh", "-c", WithNeeds(RoleHoldersScript(tg, "proxy"), "release-id"))
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "the server's devopsy lacks what this needs (release-id)") || fileExists(log) {
		docker, _ := os.ReadFile(log)
		t.Errorf("the role check on a server lacking release-id (%v), docker %q:\n%s", err, docker, out)
	}
}

// A refusal of a sync's images names what the operator ran (img's
// --again): a release that syncs its own flag (--release-sync, or
// --release for a first one), a sync --sync or --reset.
func TestImagesAgain(t *testing.T) {
	t.Parallel()
	s := allScripts()
	if !strings.Contains(s["activate+sync"], `img_checked check --again '--release-sync' "$1"`) {
		t.Errorf("a release that syncs: no --again on its img check")
	}
	if !strings.Contains(s["holder"], `(export `+InheritPendingEnv+`="$base"/'.devopsy-sync.inherit.1.2.env'; img_checked sync-check --again '--reset' "$rel")`) {
		t.Errorf("a --reset: no --again on its img sync-check")
	}
	// A reset's wipe lands on every data service, whatever the parent's
	// windows (none, every copy custom): its check runs all the same, or
	// what it derives fails only once the data is wiped.
	reset := HolderScript(&Target{Name: "dev", Host: "h", Path: "app/dev", Project: &Project{Name: "app"}}, "app-dev", &SyncOptions{ID: "1.2", Reset: true}, activity.KindReset)
	if !strings.Contains(reset, `if [ -n "${`+images.SyncImagesEnv+`:-}" ] || :; then`) {
		t.Errorf("a --reset's img sync-check goes by the parent's windows:\n%s", reset)
	}
	if strings.Contains(s["holder plain"], "--again") || strings.Contains(s["sync only"], "--again") {
		t.Errorf("--again where nothing says what the operator ran")
	}
}

// The devopsy.data labels are a named feature: exactly the scripts that
// read labels need it (an older devopsy reads them as none), so an older
// server refuses those before anything changes, and runs the rest:
// settle, which every activation calls, stays out.
func TestDataCopyFeature(t *testing.T) {
	t.Parallel()
	need := []string{"activate+sync", "export", "exec", "exec list", "holder", "holder keyed", "holder plain", "import", "push", "push keyed", "resolved", "sync only"}
	for name, s := range allScripts() {
		got := slices.Contains(Needs(s), DataCopyFeature)
		if got != slices.Contains(need, name) {
			t.Errorf("%s needs %s: %v", name, DataCopyFeature, got)
		}
	}
	// A project's remote step calling --export reads labels too; settle
	// alone does not.
	steps := ActivateScript(&Target{Name: "prod", Host: "h", Path: "app/prod"}, "20261005120000", "app", Phases{Before: [][]string{{"--export", "db"}}, Run: []string{"deploy"}}, nil)
	if !slices.Contains(Needs(steps), DataCopyFeature) {
		t.Errorf("a step calling --export: %v", Needs(steps))
	}
	if got := Needs("devopsy '--sync-services' 'settle'"); slices.Contains(got, DataCopyFeature) {
		t.Errorf("settle: %v", got)
	}
	// The parent's check carries the push's needs.
	if s := CurrentExistsScript(&Target{Path: "app/prod"}, Needs(PushScript(&Target{Path: "app/prod"}, "app-prod", nil))); !strings.Contains(s, needsEnv+`="${`+needsEnv+`:-} `) || !strings.Contains(s, DataCopyFeature) {
		t.Errorf("the parent's check:\n%s", s)
	}
}

// devopsy.mnt.owner in copies is a named feature: the push (whose rsync
// applies the child's owners), the child's list (which says them) and
// imports (which give what they extract away) need it; a release's
// owners and mounts check are flags of their own.
func TestMntOwnerFeature(t *testing.T) {
	t.Parallel()
	need := []string{"exec list", "import", "push", "push keyed", "resolved"}
	for name, s := range allScripts() {
		if got := slices.Contains(Needs(s), MntOwnerFeature); got != slices.Contains(need, name) {
			t.Errorf("%s needs %s: %v", name, MntOwnerFeature, got)
		}
	}
	for _, name := range []string{"activate", "activate+sync", "rollback"} {
		if got := Needs(allScripts()[name]); !slices.Contains(got, "mnt-owners") || !slices.Contains(got, "check-mounts") {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// A sync copies no device node or FIFO into the child's mnt, as an mnt
// import extracts none (errMember in cmd/devopsy): rsync -a is -D, and as
// root in UtilImage it makes them on the child's host, where bind mounts
// are not nodev, and --chown then gives them to the entry's owner, a
// block device of the server's disk the raw disk for that UID. Checked
// in devopsy.internal/util:5: a parent's `mknod disk b 8 0` and `mkfifo fifo`,
// copied by RsyncCopy with --chown=10001:10001, land as `brw-r--r--
// 10001 10001 8, 0 disk` and `prw-r--r-- 10001 10001 fifo` (review of
// 2026-10-23, round 4). Both paths, the same server's and the receive
// script, copy with RsyncCopy.
func TestRsyncCopySkipsDevices(t *testing.T) {
	t.Parallel()
	devices := !slices.Contains(RsyncCopy, "--no-D") && !slices.Contains(RsyncCopy, "--no-devices")
	specials := !slices.Contains(RsyncCopy, "--no-D") && !slices.Contains(RsyncCopy, "--no-specials")
	if devices || specials {
		t.Errorf("RsyncCopy %q copies device nodes (%v) and FIFOs or sockets (%v): rsync -a includes -D", RsyncCopy, devices, specials)
	}
}

// A reset needs its feature on both servers: the parent's push wipes at
// its first write (an older one would sync without wiping), the child's
// devopsy runs the wipe. A sync needs neither.
// The images' history: every activation needs it (img record,
// restore, ran), a sync's holder (sync-check, sync-done),
// the parent's check (data), and the removals, whose img passes options
// an older devopsy refuses.
func TestDataImagesFeature(t *testing.T) {
	t.Parallel()
	for name, s := range allScripts() {
		wants := strings.HasPrefix(name, "activate") || strings.HasPrefix(name, "holder") || name == "rollback" || name == "sync only" || name == "parent check" || name == "destroy" || name == "reload" || name == "releases remove" || strings.HasPrefix(name, "restore")
		if slices.Contains(Needs(s), DataImagesFeature) != wants {
			t.Errorf("%s: needs %v", name, Needs(s))
		}
	}
}

// Data following its version: every activation (img check, ran,
// restore --restart, a rollback's rollback-target, a full restore's
// restore --restore), a sync's holder and the parent's check, an export
// and an import (the header's lines, --resolved's too), a reload's img
// ran, and a --no-code restore (--check-images --restore, ran).
func TestDataVersionFeature(t *testing.T) {
	t.Parallel()
	for name, s := range allScripts() {
		wants := strings.HasPrefix(name, "activate") || strings.HasPrefix(name, "holder") || name == "rollback" || name == "sync only" || name == "parent check" || name == "export" || name == "import" || name == "resolved" || name == "reload" || strings.HasPrefix(name, "restore")
		if got := slices.Contains(Needs(s), DataVersionFeature); got != wants {
			t.Errorf("%s: needs %v", name, Needs(s))
		}
	}
}

// The checks come before anything is built or pulled, or run: a
// release's img check before its fetch, a rollback's lenient check (img
// rollback-target, its refusal exit 3 ending the script) before its
// before and prepare steps, a full restore's restore --restore, the
// restart's restore --restart in all three of get_images' tries, and a
// --no-code restore's --check-images --restore, with --accept-image
// exported for it and its data step.
func TestDataChecksFirst(t *testing.T) {
	t.Parallel()
	tg := &Target{Name: "prod", Host: "h", Path: "app/prod", Mode: ModeImage}
	order := func(s string, words ...string) {
		t.Helper()
		at := 0
		for _, w := range words {
			i := strings.Index(s[at:], w)
			if i < 0 {
				t.Fatalf("%q missing after offset %d, or out of order", w, at)
			}
			at += i + len(w)
		}
	}
	release := ActivateScript(tg, "20261005120000", "app", Phases{Run: []string{"deploy"}}, nil)
	order(release, `img_checked check "$1"`, `fetch_images "$1"`, `img record "$1"`)
	if strings.Contains(release, "img names") {
		t.Errorf("a release still saves its names")
	}
	rollback := RollbackScript(tg, "app")
	order(rollback, `id=$(img_checked rollback-target "$base") || {`, `'rollback' 'before'`, `'rollback' 'prepare'`, `img_checked restore "$1" "$base/$rb_from"`)
	order(release, `img restore --restart "$1" "$2"`, `img restore --restart --fetched "$1" "$2"`, `img restore --restart --as-built "$1" "$2"`)
	full := RestoreScript(tg, "app", &RestoreOptions{Snapshot: "20261025120000"})
	order(full, `img_checked restore --restore "$1" "$base/$rb_from"`, `img_checked restore --restore --fetched "$1"`)
	data := RestoreDataScript(tg, "app", &RestoreOptions{Snapshot: "20261025120000"})
	order(data, "export "+ImagesAcceptEnv, `'--check-images' '--restore' '20261025120000'`, `'restore-data'`)
}

// A sync across servers goes by a key of its own: the push that takes it
// on its stdin needs sync-push-key, and every script holding a sync's
// child side calls --sync-key, so a server whose devopsy predates them
// refuses before anything changes. The holder authorizes the key once
// prepared, sends the host keys with its marker, removes the key once it
// decided, and checks the two sides' kinds before its prepare.
func TestSyncKeyFeature(t *testing.T) {
	t.Parallel()
	s := allScripts()
	for name, script := range s {
		if slices.Contains(Needs(script), SyncKeyFeature) != (name == "push keyed") {
			t.Errorf("%s needs %s: %v", name, SyncKeyFeature, !slices.Contains(Needs(script), SyncKeyFeature))
		}
		holds := strings.HasPrefix(name, "holder") || name == "activate+sync" || name == "sync only"
		if slices.Contains(Needs(script), "sync-key") != holds {
			t.Errorf("%s needs sync-key: %v", name, !holds)
		}
	}
	if !strings.Contains(s["push keyed"], "'--sync-push' 'reset' 'key'") {
		t.Errorf("the keyed push's words:\n%s", s["push keyed"])
	}
	h := s["holder keyed"]
	order := []string{"export " + SyncKeyEnv + "=", "export " + SyncParentKindEnv + "=yes", `if [ "$sync_me" != "$` + SyncParentKindEnv + `" ]; then`, "sync_hostkeys=$(", "'--sync-services' 'prepare'", "devopsy --sync-key add \"$sync_id\" \"$base\"", "ready for sync in", `${sync_hostkeys:-}"`, `mv -f "$base/.devopsy-sync.started"`, `devopsy --sync-key remove "$sync_id"`}
	at := 0
	for _, w := range order {
		i := strings.Index(h[at:], w)
		if i < 0 {
			t.Fatalf("%q missing or out of order in the keyed holder:\n%s", w, h)
		}
		at += i + len(w)
	}
	if strings.Contains(s["holder plain"], "export "+SyncKeyEnv) {
		t.Error("a holder on the parent's server authorizes a key")
	}
}

func TestResetFeature(t *testing.T) {
	t.Parallel()
	tg := &Target{Path: "app/prod"}
	for name, s := range allScripts() {
		if name != "receive reset" && name != "push keyed" && slices.Contains(Needs(s), ResetFeature) {
			t.Errorf("%s needs %s", name, ResetFeature)
		}
	}
	push := PushScript(tg, "app-prod", map[string]string{SyncResetEnv: "1", SyncIDEnv: "1.2"})
	if !slices.Contains(Needs(push), ResetFeature) || strings.Contains(push, SyncResetEnv) || !strings.Contains(push, "'--sync-push' 'reset'") {
		t.Errorf("a reset's push: %v\n%s", Needs(push), push)
	}
	if got := Needs(allScripts()["receive reset"]); !slices.Contains(got, ResetFeature) {
		t.Errorf("a reset's receive: %v", got)
	}
}

// A script taking the image lock needs the server's devopsy to name where it is (images=): an
// older one names none, and the lock would be taken at the filesystem's root. One that takes
// no image lock needs nothing of it.
func TestImagesDirFeature(t *testing.T) {
	t.Parallel()
	tg := &Target{Name: "prod", Path: "app/prod", Project: &Project{Name: "app"}}
	if got := Needs(ActivateScript(tg, "1", "app-prod", Phases{Run: []string{"deploy"}}, nil)); !slices.Contains(got, ImagesDirFeature) {
		t.Errorf("an activation's needs: %v", got)
	}
	if got := Needs(ProjectUsersScript(tg, []string{"list"})); slices.Contains(got, ImagesDirFeature) {
		t.Errorf("--project-users list needs %v", got)
	}
}

// --project-users setup needs its named feature, which an older server's step reads as a usage
// error; its other words do not.
func TestProjectUsersSetupFeature(t *testing.T) {
	t.Parallel()
	tg := &Target{Host: "vm1"}
	for _, words := range [][]string{{"setup", "facts"}, {"setup", "apply", "--yes"}} {
		if got := Needs(ProjectUsersScript(tg, words)); !slices.Contains(got, ProjectUsersSetupFeature) {
			t.Errorf("%v: needs %v", words, got)
		}
	}
	if got := Needs(ProjectUsersScript(tg, []string{"add", "shop"})); slices.Contains(got, ProjectUsersSetupFeature) {
		t.Errorf("add needs %v", got)
	}
}

// A script saying a time needs --since from the server's devopsy, and
// one saying fixes or hints --fix and --hint: an older --say would print
// "--since" as the line, and "--fix" and what follows as details.
func TestSayFeatures(t *testing.T) {
	t.Parallel()
	tg := &Target{Path: "app/prod"}
	if got := Needs(ActivateScript(tg, "1", "app-prod", Phases{Run: []string{"deploy"}}, nil)); !slices.Contains(got, SaySinceFeature) || !slices.Contains(got, SayRemediesFeature) {
		t.Errorf("an activation's needs: %v", got)
	}
	if got := Needs(UploadScript(tg, activity.KindRelease, false)); !slices.Contains(got, SayRemediesFeature) {
		t.Errorf("an upload's needs: %v", got)
	}
	if got := Needs("devopsy --say info 'x'\ndevopsy --say error \"use --fix later\"\n"); slices.Contains(got, SaySinceFeature) || slices.Contains(got, SayRemediesFeature) {
		t.Errorf("a plain --say needs %v", got)
	}
}

// A script offers a command only as a remedy, after a --fix or a --hint
// of its --say (sayRemedies), never in a message's or a detail's words,
// nor as a flag to run again:
// report lays out a remedy as every local error's, under "to fix it:",
// numbered, its command bold.
func TestScriptsOfferCommandsAsRemedies(t *testing.T) {
	t.Parallel()
	for name, s := range allScripts() {
		for _, l := range strings.Split(s, "\n") {
			say := strings.Index(l, SayFlag+" ")
			cmd := strings.Index(l, "devopsy @")
			if run := strings.Index(l, "run --"); run >= 0 && (cmd < 0 || run < cmd) {
				cmd = run // a flag to run again, its command left out
			}
			if say < 0 || cmd < say {
				continue
			}
			remedy := strings.Index(l, " "+SayFixFlag+" ")
			if h := strings.Index(l, " "+SayHintFlag+" "); h >= 0 && (remedy < 0 || h < remedy) {
				remedy = h
			}
			if remedy < 0 || cmd < remedy {
				t.Errorf("%s offers a command in its words:\n%s", name, l)
			}
		}
	}
}

// A lock wait says its time once it ends, and nothing when there was no
// wait, or when the wait gave up, which says its error after its note
// (act_gave_up, the lock by its name and the wait's words), exiting 75; a wait a
// signal ended writes no note, says nothing and exits 130 (waitEnded).
func TestLockWaitSaysItsTime(t *testing.T) {
	t.Parallel()
	code := 0
	run := func(flock string) string {
		t.Helper()
		cmd := exec.Command("sh", "-c", "set -eu\ndevopsy() { echo \"$*\"; }\nact_gave_up() { echo \"gave up $*\"; }\nflock() { "+flock+"; }\n"+lockWait(9, activity.LockRelease, false, "x"))
		out, _ := cmd.CombinedOutput()
		code = cmd.ProcessState.ExitCode()
		return string(out)
	}
	if out := run("true"); out != "" {
		t.Errorf("a free lock said:\n%s", out)
	}
	waited := regexp.MustCompile(`^--say info waiting for x, up to 10 minutes\n--say info --since [0-9]+ done waiting for x\n$`)
	if out := run(`[ "$1" != -n ]`); !waited.MatchString(out) {
		t.Errorf("a wait that ended said:\n%s", out)
	}
	if out := run("false"); out != "--say info waiting for x, up to 10 minutes\ngave up release x\n--say error x did not end in 10 minutes\n" || code != LockGaveUpExit {
		t.Errorf("a wait that gave up said (%d):\n%s", code, out)
	}
	if out := run(`[ "$1" != -n ] || return 1; return 130`); out != "--say info waiting for x, up to 10 minutes\n" || code != 130 {
		t.Errorf("a wait a signal ended (%d):\n%s", code, out)
	}
	// A wait on an environment's lock names it by the session's address, which the operator
	// knows it by, else by its directory.
	for address, want := range map[string]string{"prod": "waiting for a snapshot of @prod,", "": "waiting for a snapshot of /srv/shop/prod,"} {
		script := "set -eu\ndevopsy() { echo \"$*\"; }\nflock() { [ \"$1\" != -n ]; }\nbase=/srv/shop/prod\n" + AddressEnv + "=" + Quote(address) + "\n" + envOn + lockWait(6, activity.LockSnapshot, false, "a snapshot of ${env_on:-$base}")
		if out, _ := exec.Command("sh", "-c", script).CombinedOutput(); !strings.Contains(string(out), want) {
			t.Errorf("a wait, the session's address %q:\n%s", address, out)
		}
	}
}

// The activity's optional lines are gated by a feature the server lists (act_try's first word,
// one FeaturesList names), and activity-access is a script's need only for a --vars edit: a read,
// a key's edit, a lock wait's note or any other script is never refused for the log. A kind
// written through act_try anywhere is optional everywhere: no script writes it otherwise (a
// writer's call, act_line, act_note), where a server's writer without it would fail the script.
func TestActivityAccessGates(t *testing.T) {
	t.Parallel()
	tried := regexp.MustCompile(`act_try (\S+)`)
	listed := strings.Fields(FeaturesList())
	scripts := allScripts()
	optional := map[string]bool{}
	for _, s := range scripts {
		for _, m := range regexp.MustCompile(`act_try \S+ (?:line|note) ([a-z-]+)`).FindAllStringSubmatch(headDevopsy+s, -1) {
			optional[m[1]] = true
		}
	}
	if len(optional) < 4 {
		t.Fatalf("optional kinds: %v", optional)
	}
	written := regexp.MustCompile(`(\S+ \S+ )?\b(?:line|note|act_line|act_note) ([a-z-]+)\b`)
	for name, s := range scripts {
		for _, m := range tried.FindAllStringSubmatch(headDevopsy+s, -1) {
			if !slices.Contains(listed, m[1]) && m[1] != `"$1"` && !strings.HasPrefix(m[1], "<") {
				t.Errorf("%s: act_try %s, no feature listed", name, m[1])
			}
		}
		for _, m := range written.FindAllStringSubmatch(s, -1) {
			if optional[m[2]] && !strings.HasPrefix(m[1], "act_try ") {
				t.Errorf("%s: an optional kind written but through act_try: %q", name, m[0])
			}
		}
		edit := name == "vars set" || name == "vars unset"
		if slices.Contains(Needs(s), ActivityAccessFeature) != edit {
			t.Errorf("%s: needs %v", name, Needs(s))
		}
	}
}

// Every lock wait of a script names its lock (activity.Locks) to act_gave_up: the release lock,
// the snapshot and sync locks, the server's images, a keys file's; each through waitEnded, which
// alone tells a wait a signal ended (130, no note) from one its bound ended (75).
func TestScriptsNameTheirLocks(t *testing.T) {
	t.Parallel()
	gaveUp := regexp.MustCompile(`act_gave_up (\S+)`)
	ended := "wait_rc=" + strconv.Itoa(LockGaveUpExit) + "; act_gave_up "
	seen := map[string]bool{}
	for name, s := range allScripts() {
		if n, m := strings.Count(s, "act_gave_up "), strings.Count(s, ended); n != m {
			t.Errorf("%s: %d notes of a wait given up, %d through waitEnded", name, n, m)
		}
		for _, m := range gaveUp.FindAllStringSubmatch(s, -1) {
			if !slices.Contains(activity.Locks, m[1]) && m[1] != `"$1"` {
				t.Errorf("%s: act_gave_up %s", name, m[1])
			}
			seen[m[1]] = true
		}
	}
	for _, l := range []string{activity.LockRelease, activity.LockSnapshot, activity.LockSync, activity.LockImages, activity.LockKeys} {
		if !seen[l] {
			t.Errorf("no script gives up the %s lock with a note", l)
		}
	}
}

// devopsy's containers found by their labels: only the push needs it,
// since the child's receive labels its rsync, which the child's holder
// removes by them (TestSyncDifferentHosts).
func TestContainerLabelsFeature(t *testing.T) {
	t.Parallel()
	for name, s := range allScripts() {
		if slices.Contains(Needs(s), ContainerLabelsFeature) != (name == "push" || name == "push keyed") {
			t.Errorf("%s: needs %v", name, Needs(s))
		}
	}
}

func TestScriptsParse(t *testing.T) {
	t.Parallel()
	for name, s := range allScripts() {
		if out, err := exec.Command("sh", "-n", "-c", WithNeeds(s)).CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s\n%s", name, err, out, s)
		}
	}
}

// Every devopsy flag a script calls is a feature this devopsy reports
// (featureFlags), so a server's devopsy that lacks one refuses the
// scripts that call it, by name, and only those.
func TestFeaturesCoverScripts(t *testing.T) {
	t.Parallel()
	have := " " + FeaturesList() + " "
	// Scripts whose calls no feature gates: --version, which every release answers, and the
	// door's pieces, which a root run writes on the host, calling the devopsy put with them.
	ungated := []string{"version", "door pieces"}
	for name, s := range allScripts() {
		if slices.Contains(ungated, name) {
			continue
		}
		for _, f := range flagsCalled(s) {
			if !strings.Contains(have, " "+f+" ") {
				t.Errorf("%s calls devopsy --%s, which is no feature (featureFlags)", name, f)
			}
		}
	}
	// A sync across servers needs its receive over the session on both sides: the
	// parent's push and the child's key.
	push := PushScript(&Target{Path: "app/prod"}, "app-prod", map[string]string{SyncKeyedEnv: "1"})
	holder := HolderScript(&Target{Path: "app/dev", Project: &Project{Name: "app"}}, "app-dev", &SyncOptions{From: "vm1:prod", Key: "AAAA"}, activity.KindSync)
	for name, s := range map[string]string{"push": push, "holder": holder} {
		if got := Needs(s); !slices.Contains(got, SyncSessionFeature) {
			t.Errorf("the %s's needs: %v", name, got)
		}
	}
	// The operator's own command is no need of the script's.
	if got := Needs(RunScript(&Target{Path: "app/prod"}, "app", []string{"--env"})); slices.Contains(got, "env") {
		t.Errorf("a command's own flag read as a need: %v", got)
	}
	// Nor is a word of it after a service named devopsy (compose's
	// logs devopsy --follow).
	if got := Needs(RunScript(&Target{Path: "app/prod"}, "app", []string{"logs", "devopsy", "--follow"})); slices.Contains(got, "follow") {
		t.Errorf("a command's own argument read as a need: %v", got)
	}
	// Nor the project's steps: compose flags may go first (--profile web
	// up -d), and a release of them must not need --profile of the
	// server's devopsy, which no devopsy reports: every server would
	// refuse it.
	steps := ActivateScript(&Target{Name: "prod", Host: "h", Path: "app/prod"}, "20261005120000", "app", Phases{Before: [][]string{{"--profile", "tools", "run", "--rm", "jq"}}, Prepare: [][]string{{"--env-file", "x", "config"}}, Run: []string{"--profile", "web", "up", "-d"}}, nil)
	for _, f := range Needs(steps) {
		if !strings.Contains(have, " "+f+" ") {
			t.Errorf("a release step's own flag read as a need: --%s", f)
		}
	}
	// Quoted, inside a quoted command too (the fetch's); once each; the data
	// labels' feature by what reads them, quoted or not.
	if got := Needs("devopsy --say x; fi_cmd='COMPOSE_PROJECT_NAME=a devopsy '\\''--release-steps'\\'' run'; devopsy --say y; devopsy '--images' x"); !slices.Equal(got, []string{"images", RecordModeFeature, "release-steps", "say"}) {
		t.Errorf("needs: %v", got)
	}
	if got := Needs("fi_cmd='devopsy '\\''--export'\\'' db'; devopsy '--sync-services' 'list'"); !slices.Equal(got, []string{DataCopyFeature, DataVersionFeature, "export", ExportImagesFeature, MntOwnerFeature, RecordModeFeature, "sync-services"}) {
		t.Errorf("needs, quoted: %v", got)
	}
}

// --releases shows each release, then the names its project's removals left, and apart the
// names they kept for a release's tool, which read as no failure.
func TestFormatReleases(t *testing.T) {
	t.Parallel()
	out := "left\t1760000000\tapp-prod\t20261001000000\tmariadb:11\tsha256:m\ta container of app-prod uses its image\n" +
		"left\t1760000000\tapp-prod\t20261001000000\tjq:1.8\tsha256:j\t" + images.ToolKeeps + "\n" +
		"20261005120000\tcurrent\t-\tregistry/app:abc mariadb:11=11.8.9 \t" + `{"id":"20261005120000","mode":"image","by":"user@laptop","commit":"0123456789abcdef","branch":"main","dirty":true}` + "\n" +
		"20261004120000\t-\tfailed\t\t\n"
	got := FormatReleases(out, false, 0)
	for _, want := range []string{"* 20261005120000", "main@0123456789+dirty", "\n    registry/app:abc mariadb:11 (11.8.9)\n  20261004120000", "FAILED",
		"Images the project's removals left (each pruning retries):\n  mariadb:11  app-prod, release 20261001000000, ", "\n    a container of app-prod uses its image\n",
		"Images kept after their release went, for the tools still running on them (each pruning removes one once no tool runs on it):\n  jq:1.8  app-prod, release 20261001000000, "} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if FormatReleases("", false, 0) != "No releases yet.\n" {
		t.Error("empty output")
	}
}

// fakeDevopsy puts a devopsy on PATH that prints where it runs.
func fakeDevopsy(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	fake := "#!/bin/sh\n" + sayCase() + "if [ \"$1\" = --release-settings ]; then printf 'root=%s\\nimages=%s\\nkeep=5\\nmax_keep=5\\n' \"${FAKE_ROOT:-/nowhere}\" \"${FAKE_ROOT:-/nowhere}\"; exit; fi\necho \"ran in $PWD: $*\"\n"
	if err := testfile.Write(filepath.Join(bin, "devopsy"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	return "PATH=" + bin + ":/usr/bin:/bin"
}

// --log's read of a release's file that is there but does not read fails, saying so with the
// file's name, the tool's own words beside it, and prints no part of it: never an empty log, as
// if the release had logged nothing (a file not there is an empty part, TestAfterSwitchSurvives).
// On a server whose disk is full it prints the log whole, or fails saying so: it writes no file
// of its own (LogReadScript), so a full disk takes nothing from it.
func TestLogReadFailsNamingTheFile(t *testing.T) {
	t.Parallel()
	path := fakeDevopsy(t)
	tg := &Target{Name: "prod", Path: "shop/prod", Project: &Project{Name: "shop"}}

	full, tmp := t.TempDir(), t.TempDir()
	const line = "2026-10-01 00:00:00=devopsy: current is now 20261001000000\n"
	write(t, filepath.Join(full, "shop/prod/releases/20261001000000", LogFile), strings.Repeat(line, 200))
	read := func(head string) ([]byte, string, error) {
		cmd := exec.Command("sh", "-c", head+LogReadScript(tg, ""))
		cmd.Env = []string{path, "FAKE_ROOT=" + full, "TMPDIR=" + tmp}
		var said bytes.Buffer
		cmd.Stderr = &said
		out, err := cmd.Output()
		return out, said.String(), err
	}
	// The premise: with room, the read prints the log.
	if out, said, err := read(""); err != nil || !bytes.Contains(out, []byte(line)) {
		t.Fatalf("the read with room (%v) said:\n%s", err, said)
	}
	// No file the read writes gets past 512 bytes, as on a full disk (a copy's cat would fail,
	// here ended by the limit's signal, there by its write's error); the session's pipe takes any.
	if out, said, err := read("ulimit -f 1\n"); err == nil && !bytes.Contains(out, []byte(line)) {
		t.Errorf("the read on a full disk exited 0 and printed no line of the log: printed %q, said:\n%s", out, said)
	}

	if os.Geteuid() == 0 {
		t.Skip("root reads a file of mode 0")
	}
	root := t.TempDir()
	rel := filepath.Join(root, "shop/prod/releases/20261001000000")
	write(t, filepath.Join(rel, ProofsFile), "0123456789abcdef0123456789abcdef\n")
	write(t, filepath.Join(rel, LogFile), "2026-10-01 00:00:00=devopsy: current is now 20261001000000\n")
	if err := os.Chmod(filepath.Join(rel, LogFile), 0); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", LogReadScript(tg, ""))
	cmd.Env = []string{path, "FAKE_ROOT=" + root}
	var said bytes.Buffer
	cmd.Stderr = &said
	out, err := cmd.Output()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 || string(out) != "0\n0\n33\n0123456789abcdef0123456789abcdef\n" ||
		!strings.Contains(said.String(), "devopsy: error: could not read "+filepath.Join(rel, LogFile)+"\n") || !strings.Contains(said.String(), "ermission denied") {
		t.Errorf("a log that does not read (%v) printed %q, said:\n%s", err, out, said.String())
	}
}

// --log with no id shows the release whose session's or server's log was written last, never by
// its snapshot log, which a release snapshot's detached tar writes after its session (a rollback
// meanwhile is the activation to show); with an id, a release whose snapshot log is its only log
// (cut before its switch, its session's log never saved) shows that one, never "no log", and one
// whose only logs are an empty server log and an empty snapshot log (made at its fetch's start,
// cut there before its tar started) has no log, said, exit 1, never an empty log shown.
func TestLogReadPicksAnActivationsLog(t *testing.T) {
	t.Parallel()
	path := fakeDevopsy(t)
	tg := &Target{Name: "prod", Path: "shop/prod", Project: &Project{Name: "shop"}}
	root := t.TempDir()
	releases := filepath.Join(root, "shop/prod/releases")
	at := time.Now().Add(-time.Hour)
	for i, f := range []struct{ id, name string }{
		{"20261001000000", LogFile},
		{"20261002000000", ServerLogFile},
		{"20261001000000", SnapshotLogFile},
		{"20261003000000", SnapshotLogFile},
	} {
		file := filepath.Join(releases, f.id, f.name)
		write(t, file, f.name+" of "+f.id+"\n")
		if err := os.Chtimes(file, at.Add(time.Duration(i)*time.Minute), at.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	read := func(prefix string) (string, string, error) {
		cmd := exec.Command("sh", "-c", LogReadScript(tg, prefix))
		cmd.Env = []string{path, "FAKE_ROOT=" + root}
		var said bytes.Buffer
		cmd.Stderr = &said
		out, err := cmd.Output()
		return string(out), said.String(), err
	}
	if out, said, err := read(""); err != nil || !strings.Contains(said, filepath.Join(releases, "20261002000000")) || !strings.Contains(out, ServerLogFile+" of 20261002000000") {
		t.Errorf("--log with no id (%v) printed %q, said:\n%s", err, out, said)
	}
	if out, said, err := read("20261003"); err != nil || out != "0\n"+strconv.Itoa(len(SnapshotLogFile+" of 20261003000000\n"))+"\n"+SnapshotLogFile+" of 20261003000000\n0\n0\n" {
		t.Errorf("--log of a release with only a snapshot log (%v) printed %q, said:\n%s", err, out, said)
	}
	write(t, filepath.Join(releases, "20261004000000", ServerLogFile), "")
	write(t, filepath.Join(releases, "20261004000000", SnapshotLogFile), "")
	out, said, err := read("20261004")
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 || out != "" || !strings.Contains(said, "release 20261004000000 has no log") {
		t.Errorf("--log of a release whose only logs are an empty server log and snapshot log (%v) printed %q, said:\n%s", err, out, said)
	}
	// --log with no id shows the newest log with something in it: a release whose server log was
	// made before its switch and left empty (cut there, its operator gone, its session's log never
	// saved) has no log, as --log <id> of it says.
	write(t, filepath.Join(releases, "20261005000000", ServerLogFile), "")
	if out, said, err := read(""); err != nil || !strings.Contains(said, filepath.Join(releases, "20261002000000")) || !strings.Contains(out, ServerLogFile+" of 20261002000000") {
		t.Errorf("--log with no id beside a newer empty server log (%v) printed %q, said:\n%s", err, out, said)
	}
}

func TestPlainDirectories(t *testing.T) {
	t.Parallel()
	path := fakeDevopsy(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := func(script string) (string, error) {
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{path, "FAKE_ROOT=" + root}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	plain := filepath.Join(root, "traefik", "main")
	if err := os.MkdirAll(filepath.Join(plain, ".devopsy"), 0o755); err != nil {
		t.Fatal(err)
	}
	tg := &Target{Name: "vm1-traefik", Host: "h", Path: "traefik/main"}
	if out, err := run(RunScript(tg, "", []string{"proxies"})); err != nil || !strings.Contains(out, "ran in "+plain+": proxies") {
		t.Fatalf("plain run: %v\n%s", err, out)
	}
	for name, script := range map[string]string{
		"upload":   UploadScript(tg, activity.KindRelease, false),
		"rollback": RollbackScript(tg, ""),
		"releases": ReleasesScript(tg),
	} {
		out, err := run(script)
		if err == nil || !strings.Contains(out, "plain devopsy directory") {
			t.Errorf("%s on a plain directory must refuse: %v\n%s", name, err, out)
		}
	}
	if _, err := os.Stat(filepath.Join(plain, "releases")); err == nil {
		t.Error("refusing must not create releases/")
	}

	released := filepath.Join(root, "app", "prod")
	if err := os.MkdirAll(filepath.Join(released, "current"), 0o755); err != nil {
		t.Fatal(err)
	}
	tr := &Target{Name: "prod", Host: "h", Path: "app/prod"}
	if out, err := run(RunScript(tr, "", []string{"ps"})); err != nil || !strings.Contains(out, "ran in "+released+"/current: ps") {
		t.Fatalf("release run: %v\n%s", err, out)
	}

	// --shell opens $SHELL where commands run, after its session's head (headDevopsy).
	bin := t.TempDir()
	if err := testfile.Write(filepath.Join(bin, "fakeshell"), []byte("#!/bin/sh\necho \"shell $* in $PWD\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for dir, tg := range map[string]*Target{plain: tg, released + "/current": tr} {
		if out, err := run("SHELL=" + bin + "/fakeshell\n" + headDevopsy + ShellScript(tg)); err != nil || !strings.Contains(out, "shell -l in "+dir) {
			t.Errorf("shell in %s: %v\n%s", dir, err, out)
		}
	}

	if err := os.MkdirAll(filepath.Join(root, "app", "new"), 0o755); err != nil {
		t.Fatal(err)
	}
	empty := &Target{Name: "new", Host: "h", Path: "app/new"}
	if out, err := run(RunScript(empty, "", []string{"ps"})); err == nil || !strings.Contains(out, "no release and no .devopsy/") {
		t.Fatalf("empty: %v\n%s", err, out)
	}
}

func TestDirtyOutsideDevopsy(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	repo := t.TempDir()
	root := filepath.Join(repo, "app")
	git := func(args ...string) { testfile.Git(t, repo, args...) }
	git("init", "-q")
	write(t, filepath.Join(root, ".devopsy", "compose.yaml"), "services: {}\n")
	write(t, filepath.Join(root, "index.php"), "<?php\n")
	write(t, filepath.Join(repo, "elsewhere.txt"), "x\n")
	git("add", "-A")
	git("commit", "-q", "-m", "init")

	dirty := func() bool {
		d, err := DirtyOutsideDevopsy(repoAt(root))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if dirty() {
		t.Error("clean tree reported dirty")
	}
	write(t, filepath.Join(root, ".devopsy", "compose.yaml"), "services: {web: {}}\n")
	write(t, filepath.Join(repo, "elsewhere.txt"), "changed\n")
	if dirty() {
		t.Error("changes in .devopsy/ or outside the project count as dirty")
	}
	write(t, filepath.Join(root, "index.php"), "<?php echo 1;\n")
	if !dirty() {
		t.Error("a changed project file is not reported")
	}
}

// A new release runs devopsy --prepare-release before it becomes current,
// only with role or import labels, and stops there when it fails.
func TestPrepareScript(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	// The fake devopsy records where it ran, and fails in a FAIL directory.
	fake := "#!/bin/sh\n" + sayCase() + "pwd > ran\n[ ! -f .devopsy/FAIL ]\n"
	if err := testfile.Write(filepath.Join(bin, "devopsy"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	script := activityHelpers(activity.KindRelease, "app/prod") + NotLive + fmt.Sprintf(PrepareScript, "devopsy --prepare-release")
	for name, c := range map[string]struct {
		compose, override string
		fail, runs        bool
	}{
		"no labels":       {compose: "services: {}\n"},
		"import":          {compose: "services:\n  a:\n    labels: [devopsy.import.X=proxy/X]\n", runs: true},
		"role":            {compose: "services:\n  a:\n    labels: {devopsy.role: proxy}\n", runs: true},
		"in the override": {compose: "services: {}\n", override: "services:\n  a:\n    labels: [devopsy.role=proxy]\n", runs: true},
		"fails":           {compose: "services:\n  a:\n    labels: [devopsy.role=proxy]\n", runs: true, fail: true},
		"in a comment":    {compose: "# devopsy.role=proxy\nservices: {}\n"},
	} {
		base := t.TempDir()
		rel := filepath.Join(base, "releases", "1")
		write(t, filepath.Join(rel, CodeDir, ".devopsy", "compose.yaml"), c.compose)
		if c.override != "" {
			write(t, filepath.Join(rel, CodeDir, ".devopsy", "compose.override.yaml"), c.override)
		}
		if c.fail {
			write(t, filepath.Join(rel, CodeDir, ".devopsy", "FAIL"), "")
		}
		cmd := exec.Command("sh", "-c", "set -eu\nbase="+Quote(base)+"\nid=1\nprev=releases/0\nrel="+Quote(rel)+"\ncode="+Quote(filepath.Join(rel, CodeDir))+"\n"+script+"echo after\n")
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		_, ranErr := os.Stat(filepath.Join(rel, CodeDir, "ran"))
		if (ranErr == nil) != c.runs {
			t.Errorf("%s: ran %v, want %v", name, ranErr == nil, c.runs)
		}
		_, failedErr := os.Stat(filepath.Join(rel, FailedFile))
		if c.fail != (err != nil) || c.fail != (failedErr == nil) || c.fail == strings.Contains(string(out), "after") {
			t.Errorf("%s: err %v, marked failed %v:\n%s", name, err, failedErr == nil, out)
		}
	}
}

// A first release that fails before going live is marked failed, its
// directory kept, whatever shared/ has: --destroy removes it.
func TestPrepareScriptFirstRelease(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(filepath.Join(bin, "devopsy"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := activityHelpers(activity.KindRelease, "app/prod") + NotLive + fmt.Sprintf(PrepareScript, "devopsy --prepare-release")
	root := t.TempDir()
	base := filepath.Join(root, "shop", "b", "prod")
	rel := filepath.Join(base, "releases", "1")
	write(t, filepath.Join(rel, CodeDir, ".devopsy", "compose.yaml"), "services:\n  a:\n    labels: [devopsy.role=proxy]\n")
	write(t, filepath.Join(base, "shared", ".env"), "")
	cmd := exec.Command("sh", "-c", "set -eu\nbase="+Quote(base)+"\nid=1\nprev=\nrel="+Quote(rel)+"\ncode="+Quote(filepath.Join(rel, CodeDir))+"\n"+script)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	if err == nil || !fileExists(filepath.Join(rel, FailedFile)) || !strings.Contains(string(out), "release 1 not made current") {
		t.Errorf("first release failing (%v):\n%s", err, out)
	}
}

// A release with a sync: once current, the services are prepared, the
// marker printed, and devopsy's answer decides: go finishes and runs the
// run step; abort, or a failing prepare, restores and does not go live.
func TestActivateSync(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	// The fake devopsy logs its calls (cwd basename and arguments), and fails
	// --sync-services prepare when told.
	fake := `#!/bin/sh
` + testfile.Waits + `if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
echo "$* from=${DEVOPSY_SYNC_FROM_TARGET:-} to=${DEVOPSY_SYNC_TO_TARGET:-}${DEVOPSY_INTERNAL_INHERIT_FILE:+ file=$DEVOPSY_INTERNAL_INHERIT_FILE}" >> "$FAKE_ROOT/calls"
if [ "${1:-} ${2:-}" = "--sync-services prepare" ] && [ -n "${FAKE_HANGUP:-}" ]; then
  echo PREPARING >&2
  waitFor "$FAKE_ROOT/closed"
fi
# What the push writes into the child, as if during the copy.
if [ "${1:-} ${2:-}" = "--sync-services prepare" ] && [ -n "${FAKE_WRITE:-}" ]; then
  # started claims the gate; done and other-done append the copy's last
  # write to the record, this sync's or another's.
  rec="$FAKE_ROOT/app/dev/.devopsy-sync.started"
  for f in $FAKE_WRITE; do
    case $f in
      started) echo "vm1:prod $DEVOPSY_INTERNAL_SYNC_ID" >"$rec" ;;
      done) echo "done $DEVOPSY_INTERNAL_SYNC_ID" >>"$rec" ;;
      other-done) echo "done 123.45" >>"$rec" ;;
    esac
  done
fi
[ "$*" = "--sync-services finish partial" ] && { [ -e "$FAKE_ROOT/app/dev/.devopsy-sync.incomplete" ] || : >"$FAKE_ROOT/app/dev/.devopsy-sync.incomplete"; }
[ "${1:-} ${2:-}" = "--sync-services prepare" ] && exit ${FAIL_PREPARE:-0}
[ "$*" = --mnt-owners ] && exit ${FAIL_OWNERS:-0}
exit 0
`
	write(t, filepath.Join(bin, "devopsy"), fake)
	// flock, mv -T, a fake docker, and the real --images.
	fakeImageTools(t, bin)
	tg := &Target{Name: "dev", Address: "vm2:dev", Path: "app/dev"}
	phases := Phases{Run: []string{"deploy"}}
	opts := &SyncOptions{From: "vm1:prod", ID: "1.2"}
	run := func(root, id, stdin string, extra ...string) (stdout, stderr string, err error) {
		t.Helper()
		write(t, filepath.Join(root, tg.Path, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		cmd := exec.Command("sh", "-c", ActivateScript(tg, id, "app-dev", phases, opts))
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}, extra...)
		// As devopsy does: stdin a pipe it keeps open until the script
		// ends, the answer in it; none means devopsy is gone.
		r, w, perr := os.Pipe()
		if perr != nil {
			t.Fatal(perr)
		}
		defer w.Close()
		cmd.Stdin = r
		_, _ = w.WriteString(stdin)
		if stdin == "" {
			w.Close()
		}
		var o, e strings.Builder
		cmd.Stdout, cmd.Stderr = &o, &e
		err = cmd.Run()
		r.Close()
		return o.String(), e.String(), err
	}
	calls := func(root string) string {
		data, _ := os.ReadFile(filepath.Join(root, "calls"))
		os.Remove(filepath.Join(root, "calls"))
		return string(data)
	}
	current := func(root string) string {
		l, _ := os.Readlink(filepath.Join(root, tg.Path, "current"))
		return l
	}

	// go, on a first release. A cut edit of the variables left its temporary in shared/,
	// which is never linked; the project's own .tmp there is.
	root := t.TempDir()
	write(t, filepath.Join(root, tg.Path, "shared", ".env.tmp"), "A='secret'\n")
	write(t, filepath.Join(root, tg.Path, "shared", "x.tmp"), "mine\n")
	out, errOut, err := run(root, "1", "go\n")
	base := filepath.Join(root, tg.Path)
	if _, err := os.Lstat(filepath.Join(base, "releases", "1", CodeDir, ".devopsy", ".env.tmp")); err == nil {
		t.Errorf("devopsy's own temporary in shared/ linked into the release")
	}
	if got := readFile(filepath.Join(base, "releases", "1", CodeDir, ".devopsy", "x.tmp")); got != "mine\n" {
		t.Errorf("the project's x.tmp in shared/ not linked: %q", got)
	}
	// The marker on stderr, which is all the operator reads for it:
	// nothing on stdout.
	if err != nil || out != "" || !strings.Contains(errOut, SyncMarker+base+"\t") || current(root) != "releases/1/code" {
		t.Fatalf("go (%v), current %q:\nstdout %q\n%s", err, current(root), out, errOut)
	}
	// The capability's hooks run from --sync-services, never the script;
	// the run step after it is no sync's: none of its variables.
	file := " file=" + filepath.Join(base, SyncInheritPending("1.2"))
	// Nothing builds in this release (services: {}), so the build-mode fetch only pulls.
	// The pending files' path from before the checks (where the sync's
	// inherited variables and its copy of the parent's server's levels
	// are read, when they exist), to the run step; the record of what
	// ran on the data after it (img ran) reads the listing, not compose.
	if got := calls(root); got != "--missing-vars from= to="+file+"\n--check-names "+base+" from= to="+file+"\n--check-mounts from= to="+file+"\n--check-start from= to="+file+"\n-- config --format json from= to="+file+"\n-- --profile * config --format json from= to="+file+"\n-- --profile * pull --quiet --ignore-buildable from= to="+file+"\n-- config --format json from= to="+file+"\n-- --profile * config --format json from= to="+file+"\n--check-start images from= to="+file+"\n--mnt-owners from= to="+file+"\n--sync-services prepare first from=vm1:prod to=vm2:dev"+file+"\n--sync-services finish go from=vm1:prod to=vm2:dev"+file+"\ndeploy from= to=\n" {
		t.Errorf("go calls:\n%s", got)
	}

	// abort, on a later release: back to the previous one, restarted.
	_, errOut, err = run(root, "2", "abort\n")
	if err == nil || current(root) != "releases/1/code" || !strings.Contains(errOut, "the sync failed (1), current is back to 1") {
		t.Fatalf("abort (%v), current %q:\n%s", err, current(root), errOut)
	}
	if _, err := os.Stat(filepath.Join(base, "releases", "2", FailedFile)); err != nil {
		t.Errorf("not marked failed: %v", err)
	}
	if got := calls(root); !strings.Contains(got, "--sync-services finish abort") || !strings.Contains(got, "--release-steps restart run") || strings.Contains(got, "deploy from") {
		t.Errorf("abort calls:\n%s", got)
	}

	// The owners failing after the switch: no sync (nothing stopped,
	// no marker), back to the previous release.
	_, errOut, err = run(root, "21", "go\n", "FAIL_OWNERS=6")
	if err == nil || current(root) != "releases/1/code" || strings.Contains(errOut, SyncMarker) || !strings.Contains(errOut, "giving the entries of mnt and the named volumes to their owners failed (6), current is back to 1") {
		t.Fatalf("failed owners (%v), current %q:\n%s", err, current(root), errOut)
	}
	if got := calls(root); strings.Contains(got, "--sync-services") || strings.Contains(got, "deploy from") {
		t.Errorf("failed owners calls:\n%s", got)
	}

	// abort on a first release: nothing current, the directory kept
	// (the data is partly there).
	root = t.TempDir()
	_, errOut, err = run(root, "1", "abort\n")
	if err == nil || current(root) != "" || !strings.Contains(errOut, "no previous release to go back to") {
		t.Fatalf("first abort (%v), current %q:\n%s", err, current(root), errOut)
	}
	if got := calls(root); !strings.Contains(got, "--sync-services finish") || strings.Contains(got, "deploy") {
		t.Errorf("first abort calls:\n%s", got)
	}
	// The files decide, not the answer: a copy that completed goes on
	// whatever devopsy said; one written in part is partial, its data
	// run on by nothing, the previous release not restarted.
	root = t.TempDir()
	if _, errOut, err := run(root, "1", "go\n"); err != nil {
		t.Fatalf("first (%v):\n%s", err, errOut)
	}
	calls(root)
	if _, errOut, err := run(root, "2", "abort\n", "FAKE_WRITE=started done"); err != nil || current(root) != "releases/2/code" || !strings.Contains(errOut, "the copy had completed") {
		t.Fatalf("abort after a complete copy (%v), current %q:\n%s", err, current(root), errOut)
	}
	if got := calls(root); !strings.Contains(got, "--sync-services finish go") || !strings.Contains(got, "deploy from") {
		t.Errorf("abort after a complete copy, calls:\n%s", got)
	}
	// A done this sync's push never wrote (another sync's, 123.45: a push
	// that outlived its holder finishing its copy now) never makes this one
	// go on: that push wrote into the child meanwhile, so it is partial.
	other := t.TempDir()
	if _, errOut, err := run(other, "1", "go\n"); err != nil {
		t.Fatalf("first (%v):\n%s", err, errOut)
	}
	calls(other)
	if _, errOut, err := run(other, "2", "abort\n", "FAKE_WRITE=started other-done"); err == nil || current(other) != "releases/1/code" || strings.Contains(errOut, "the copy had completed") || !fileExists(filepath.Join(other, tg.Path, SyncIncompleteFile)) {
		t.Errorf("another sync's done (%v), current %q:\n%s", err, current(other), errOut)
	}
	_, errOut, err = run(root, "3", "go\n", "FAKE_WRITE=started")
	if err == nil || current(root) != "releases/2/code" || !strings.Contains(errOut, "the copy was cut") || !strings.Contains(errOut, "not restarting 2") {
		t.Fatalf("a partial copy (%v), current %q:\n%s", err, current(root), errOut)
	}
	if got := calls(root); !strings.Contains(got, "--sync-services finish partial") || strings.Contains(got, "--release-steps restart run") || strings.Contains(got, "deploy from") {
		t.Errorf("a partial copy, calls:\n%s", got)
	}
	for _, f := range []string{SyncStartedFile, SyncTakenFile} {
		if fileExists(filepath.Join(root, tg.Path, f)) {
			t.Errorf("%s left", f)
		}
	}
	// The mark names the parent that wrote, never the sync's id, and why; its op is the sync's
	// id, which the sweep tells its own mark by.
	mark := readFile(filepath.Join(root, tg.Path, SyncIncompleteFile))
	if m := ParseMark(mark); m.From != "vm1:prod" || m.Code != IncompleteCopy || !strings.Contains(m.Why, "was cut") || m.Op != opts.ID {
		t.Errorf("the mark: %q", mark)
	}
	// Nothing but a sync runs on it.
	write(t, filepath.Join(root, tg.Path, "releases", "4", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	plain := exec.Command("sh", "-c", ActivateScript(tg, "4", "app-dev", phases, nil))
	plain.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}
	if out, err := plain.CombinedOutput(); err == nil || !strings.Contains(string(out), "did not complete") || current(root) != "releases/2/code" || !fileExists(filepath.Join(root, tg.Path, "releases", "4", FailedFile)) {
		t.Errorf("a release on a partial copy (%v):\n%s", err, out)
	}
	calls(root)
	// A sync that writes nothing (the parent's labels cover nothing now)
	// leaves the earlier sync's partial copy as it was: the mark stays.
	if _, errOut, err := run(root, "5", "go\n"); err == nil || current(root) != "releases/2/code" || !strings.Contains(errOut, "nothing was copied") || !fileExists(filepath.Join(root, tg.Path, SyncIncompleteFile)) {
		t.Errorf("a sync writing nothing on a partial copy (%v), current %q:\n%s", err, current(root), errOut)
	}
	calls(root)

	// devopsy gone before the switch (its stdin ends): the watcher
	// cancels the release before anything of the sync runs.
	root = t.TempDir()
	if _, errOut, err := run(root, "1", ""); err == nil || current(root) != "" {
		t.Fatalf("devopsy gone (%v), current %q:\n%s", err, current(root), errOut)
	}
	if got := calls(root); strings.Contains(got, "--sync-services") || strings.Contains(got, "deploy") {
		t.Errorf("devopsy gone, calls:\n%s", got)
	}

	// A holder whose session is gone before it starts reading (its
	// watcher reads EOF at once and leaves): no answer, never a wait on
	// the fifo, nothing left in $base.
	root = t.TempDir()
	write(t, filepath.Join(root, tg.Path, "releases", "1", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	if err := os.Symlink("releases/1/code", filepath.Join(root, tg.Path, "current")); err != nil {
		t.Fatal(err)
	}
	gone := exec.Command("sh", "-c", HolderScript(tg, "app-dev", opts, activity.KindSync))
	gone.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}
	var goneOut bytes.Buffer
	gone.Stdout, gone.Stderr = &goneOut, &goneOut
	if err := gone.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- gone.Wait() }()
	// Either its watcher ends it before it holds the lock (nothing
	// prepared), or it gets there first and finds no answer.
	select {
	case err := <-waited:
		noAnswer := strings.Contains(readFile(filepath.Join(root, tg.Path, ".devopsy-sync.log")), "no answer from devopsy")
		if err == nil || (!noAnswer && strings.Contains(calls(root), "--sync-services prepare")) {
			t.Errorf("holder with its session gone (%v):\n%s", err, goneOut.String())
		}
	case <-time.After(30 * time.Second):
		_ = gone.Process.Kill()
		t.Fatalf("holder with its session gone hangs:\n%s", goneOut.String())
	}
	if left, _ := filepath.Glob(filepath.Join(root, tg.Path, ".devopsy-sync.answer*")); len(left) > 0 {
		t.Errorf("left in $base: %v", left)
	}

	// A failing prepare prints no marker, restores, and does not go live.
	root = t.TempDir()
	out, errOut, err = run(root, "1", "go\n", "FAIL_PREPARE=3")
	if err == nil || strings.Contains(out+errOut, SyncMarker) || current(root) != "" || !strings.Contains(errOut, "preparing the sync failed (3)") {
		t.Fatalf("failing prepare (%v), current %q:\nstdout %q\n%s", err, current(root), out, errOut)
	}
	if got := calls(root); !strings.Contains(got, "--sync-services finish") || strings.Contains(got, "deploy") {
		t.Errorf("failing prepare calls:\n%s", got)
	}

	// A re-sync's pending inherited variables: read by the sync (the
	// variable names them), moved into shared/inherit.env on go and linked
	// into the release, removed on abort; another sync's (its own id) is
	// never read.
	root = t.TempDir()
	base = filepath.Join(root, tg.Path)
	pending := filepath.Join(base, SyncInheritPending("1.2"))
	write(t, pending, "SYNC_DB='stream'\n")
	if _, errOut, err := run(root, "1", "go\n"); err != nil {
		t.Fatalf("pending go (%v):\n%s", err, errOut)
	}
	if got := readFile(filepath.Join(base, "shared", "inherit.env")); got != "SYNC_DB='stream'\n" {
		t.Errorf("not moved into place: %q", got)
	}
	if got := readFile(filepath.Join(base, "current", ".devopsy", "inherit.env")); got != "SYNC_DB='stream'\n" {
		t.Errorf("not linked into the release: %q", got)
	}
	if _, err := os.Stat(pending); err == nil {
		t.Errorf("the pending file stays after go")
	}
	write(t, pending, "SYNC_DB='rsync'\n")
	if _, _, err := run(root, "2", "abort\n"); err == nil {
		t.Fatal("abort succeeded")
	}
	if _, err := os.Stat(pending); err == nil || readFile(filepath.Join(base, "shared", "inherit.env")) != "SYNC_DB='stream'\n" {
		t.Errorf("abort: pending %v, shared %q", err, readFile(filepath.Join(base, "shared", "inherit.env")))
	}
	write(t, filepath.Join(base, SyncInheritPending("9.9")), "STALE=1\n")
	if _, errOut, err := run(root, "3", "go\n"); err != nil || readFile(filepath.Join(base, "shared", "inherit.env")) != "SYNC_DB='stream'\n" {
		t.Errorf("another sync's pending (%v): %q\n%s", err, readFile(filepath.Join(base, "shared", "inherit.env")), errOut)
	}
	if got := calls(root); !strings.Contains(got, "--sync-services prepare from=vm1:prod to=vm2:dev file="+pending) {
		t.Errorf("the pending file's variable:\n%s", got)
	}

	// devopsy goes away while the services are being stopped (its session
	// closed: writes to it fail): they are restored all the same, prepare
	// failing or not, in a release and in --sync.
	hangup := func(root, script string, extra ...string) {
		t.Helper()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root, "FAKE_HANGUP=1"}, extra...)
		// stdin ends with the session, as devopsy's pipe does.
		in, inW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer in.Close()
		cmd.Stdin = in
		cmd.Stdout, cmd.Stderr = w, w
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		w.Close()
		buf := make([]byte, 4096)
		var seen string
		for !strings.Contains(seen, "PREPARING") {
			n, err := r.Read(buf)
			if err != nil {
				t.Fatalf("no PREPARING: %v\n%s", err, seen)
			}
			seen += string(buf[:n])
		}
		r.Close()
		inW.Close()
		write(t, filepath.Join(root, "closed"), "")
		_ = cmd.Wait()
	}
	for _, fail := range []string{"0", "3"} {
		root := t.TempDir()
		write(t, filepath.Join(root, tg.Path, "releases", "1", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		hangup(root, ActivateScript(tg, "1", "app-dev", phases, &SyncOptions{From: "vm1:prod", ID: "1.2"}), "FAIL_PREPARE="+fail)
		if got := calls(root); !strings.Contains(got, "--sync-services finish") || strings.Contains(got, "deploy") {
			t.Errorf("release, session gone, prepare exits %s: calls:\n%s", fail, got)
		}
		root = t.TempDir()
		write(t, filepath.Join(root, tg.Path, "releases", "1", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		if err := os.Symlink("releases/1/code", filepath.Join(root, tg.Path, "current")); err != nil {
			t.Fatal(err)
		}
		hangup(root, HolderScript(tg, "app-dev", &SyncOptions{From: "vm1:prod", ID: "1.2"}, activity.KindSync), "FAIL_PREPARE="+fail)
		if got := calls(root); !strings.Contains(got, "--sync-services finish") || strings.Contains(got, "deploy") {
			t.Errorf("--sync, session gone, prepare exits %s: calls:\n%s", fail, got)
		}
	}
}

// A sync's holder arms its watcher before it waits for the child's
// release lock, so its file is there while a release holds that lock; a
// release that takes the lock meanwhile (the activation after its upload,
// another release's upload) must leave it alone: the holder's session is
// alive, and once the lock comes the sync goes on. Once prelude removed
// every watcher's file as stale, the waiting holder's included, and the
// holder then took its watcher for fired: "the session ended while this
// waited for the release lock", its operator there.
func TestHolderArmedThroughRelease(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
echo "$*" >> "$FAKE_ROOT/calls"
exit 0
`)
	fakeImageTools(t, bin)
	// The holder's release lock is busy until $FAKE_ROOT/free exists;
	// everything else's is free.
	write(t, filepath.Join(bin, "flock"), `#!/bin/sh
`+testfile.Waits+`if [ -n "${FAKE_WAIT:-}" ]; then
  case " $* " in
    *" -n 9 ") exit 1 ;;
    *" -w 600 9 ") : >"$FAKE_ROOT/waiting"; waitFor "$FAKE_ROOT/free" ;;
  esac
fi
exit 0
`)
	if err := os.Chmod(filepath.Join(bin, "flock"), 0o755); err != nil {
		t.Fatal(err)
	}
	tg := &Target{Name: "dev", Address: "vm2:dev", Path: "app/dev"}
	root := t.TempDir()
	base := filepath.Join(root, tg.Path)
	write(t, filepath.Join(base, "releases", "1", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	if err := os.Symlink("releases/1/code", filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}

	holder := exec.Command("sh", "-c", HolderScript(tg, "app-dev", &SyncOptions{From: "vm1:prod", ID: "1.2"}, activity.KindSync))
	holder.Env = append(env, "FAKE_WAIT=1")
	// The operator's pipe, open for as long as the holder runs, the
	// answer in it.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	holder.Stdin = r
	var out bytes.Buffer
	holder.Stdout, holder.Stderr = &out, &out
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	r.Close()
	_, _ = w.WriteString("go\n")
	done := make(chan error, 1)
	go func() { done <- holder.Wait() }()
	for start := time.Now(); !fileExists(filepath.Join(root, "waiting")); {
		if time.Since(start) > startWait {
			_ = holder.Process.Kill()
			t.Fatalf("the holder never waited for the lock:\n%s", out.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
	if armed, _ := filepath.Glob(filepath.Join(base, ".devopsy-watch.*")); len(armed) != 1 {
		t.Fatalf("the holder's watcher is not armed: %v", armed)
	}

	// A release takes the lock meanwhile (its prelude), then frees it.
	release := exec.Command("sh", "-c", prelude(tg, activity.KindRelease, false)+"echo released\n")
	release.Env = env
	if o, err := release.CombinedOutput(); err != nil || !strings.Contains(string(o), "released") {
		t.Fatalf("the release's prelude (%v):\n%s", err, o)
	}
	write(t, filepath.Join(root, "free"), "")

	select {
	case err := <-done:
		if err != nil || strings.Contains(out.String(), "the session ended while this waited") || !strings.Contains(readFile(filepath.Join(root, "calls")), "--sync-services prepare") {
			t.Errorf("the holder, its session alive, after a release took the lock (%v):\n%s", err, out.String())
		}
	case <-time.After(30 * time.Second):
		_ = holder.Process.Kill()
		t.Fatalf("the holder hangs:\n%s", out.String())
	}
}

func readFile(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

// fakeImageTools writes into bin a docker whose image store is a file per
// tag under $FAKE_ROOT/images, holding the image's id (the id of the
// release that built or pulled it): tag, inspect (with the Id and JSON
// formats), image ls of a repository's names, rm (refused for the tags in $FAKE_IN_USE, as for a container's
// image), image prune (logged in $FAKE_ROOT/pruned) and ps -a --filter
// ancestor=<id> (the compose projects in $FAKE_ROOT/users/<id>), every command
// failing as with the daemon down when $FAKE_DOCKER_DOWN is set; plus a
// flock that takes every lock, unless $FAKE_LOCKED fails the image lock's
// (fd 8) exclusive ones (all: shared ones too) or $FAKE_ROOT/locked
// exists (every image lock), and the mv -T the scripts need.
func fakeImageTools(t *testing.T, bin string) {
	t.Helper()
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
f() { echo "$FAKE_ROOT/images/$(echo "$1" | tr '/' '_')"; }
# A name by digest (<repository>@<id>) finds the image a tag of that
# repository holds, as Docker finds an image pulled by tag by its digest.
if [ "$1 $2" = "image inspect" ]; then
  eval "n=\${$#}"
  case $n in *@*)
    if [ ! -f "$(f "$n")" ]; then
      for t in "$FAKE_ROOT"/images/*; do
        [ -f "$t" ] || continue
        tn=$(echo "${t##*/}" | tr '_' '/')
        case $tn in *@*) continue ;; esac
        if [ "${tn%:*}" = "${n%@*}" ] && [ "$(cat "$t")" = "${n#*@}" ]; then
          if [ $# -eq 3 ]; then set -- "$1" "$2" "$tn"; else set -- "$1" "$2" "$3" "$4" "$tn"; fi
          break
        fi
      done
    fi ;;
  esac
fi
if [ -n "${FAKE_DOCKER_DOWN:-}" ]; then
  echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?" >&2
  exit 1
fi
# A docker printing the door's refusal, in devopsy's own words, framed with the session's token
# when it was given one (TestImagesRemoved's door, a link to devopsy, passes it on proven; Docker
# itself saying them is Docker failing); with warning, a warning alone, no refusal. With
# FAKE_DOOR_WARNS, its version answers after that warning.
if [ -n "${FAKE_DOOR_REFUSES:-}" ] || { [ "$1" = version ] && [ -n "${FAKE_DOOR_WARNS:-}" ]; }; then
  set -- "devopsy: error: W0014: the server's settings for project users cannot be read, so every project user is refused" "devopsy: | report W0014 to the server's admin"
  [ "${FAKE_DOOR_REFUSES:-warning}" != warning ] || set -- "devopsy: warning: W0001: the server's firewall is not loaded as devopsy loads it"
  for l; do
    if [ -n "${DEVOPSY_INTERNAL_PROOF:-}" ]; then printf '\036%s:%s\037%s\n' "$DEVOPSY_INTERNAL_PROOF" "$l" "$DEVOPSY_INTERNAL_PROOF" >&2; else printf '%s\n' "$l" >&2; fi
  done
  [ -n "${FAKE_DOOR_REFUSES:-}" ] || exit 0
  exit 2
fi
[ "$1" = version ] && exit 0
case "$1 $2" in
  "ps -a") sed 's/^/c /' "$FAKE_ROOT/users/${4#ancestor=}" 2>/dev/null; exit 0 ;;
  "image inspect")
    if [ "$3" != --format ]; then
      [ -f "$(f "$3")" ] || { echo "Error response from daemon: No such image: $3" >&2; exit 1; }
    elif [ "$4" = '{{.Id}}' ]; then
      # By a name, or by an image's id (the content of some name's file), as Docker answers.
      if [ ! -f "$(f "$5")" ]; then
        for t in "$FAKE_ROOT"/images/*; do
          [ -f "$t" ] && [ "$(cat "$t")" = "$5" ] && { echo "$5"; exit 0; }
        done
        echo "Error response from daemon: No such image: $5" >&2; exit 1
      fi
      cat "$(f "$5")"
    elif [ "$4" = '{{json .}}' ]; then
      # By a name, or by an image's id, as Docker answers: its names as its RepoTags, and every
      # name's repository with the image's id as its digest, as on Docker's containerd store.
      id=
      if [ -f "$(f "$5")" ]; then
        id=$(cat "$(f "$5")")
      else
        for t in "$FAKE_ROOT"/images/*; do
          [ -f "$t" ] && [ "$(cat "$t")" = "$5" ] && { id=$5; break; }
        done
      fi
      [ -n "$id" ] || { echo "Error response from daemon: No such image: $5" >&2; exit 1; }
      ds= ts=
      for t in "$FAKE_ROOT"/images/*; do
        [ -f "$t" ] && [ "$(cat "$t")" = "$id" ] || continue
        n=${t##*/}
        ts="$ts${ts:+,}\"$(echo "${n%:*}" | tr '_' '/'):${n##*:}\""
        case $n in *@*) ds="$ds${ds:+,}\"$(echo "$n" | tr '_' '/')\""; continue ;; esac
        ds="$ds${ds:+,}\"$(echo "${n%:*}" | tr '_' '/')@$id\""
      done
      printf '{"Id":"%s","RepoTags":[%s],"RepoDigests":[%s],"Created":"","Config":{"Labels":{}}}\n' "$id" "$ts" "$ds"
    fi ;;
  "image rm")
    case " ${FAKE_IN_USE:-} " in *" $3 "*) echo "conflict: a container uses $3" >&2; exit 1 ;; esac
    [ -f "$(f "$3")" ] || { echo "Error response from daemon: No such image: $3" >&2; exit 1; }
    rm -f "$(f "$3")" ;;
  "image prune") echo prune >>"$FAKE_ROOT/pruned"; echo "Total reclaimed space: 1MB" ;;
  "image ls")
    # A repository's names: image ls --format {{.Repository}}:{{.Tag}} <repository>.
    for t in "$FAKE_ROOT"/images/"$(echo "$5" | tr '/' '_')":*; do
      [ -f "$t" ] && echo "${t##*/}" | tr '_' '/'
    done
    exit 0 ;;
  *)
    [ "$1" = tag ] || exit 1
    # From a name, or from an image id (the content of some name's file).
    if [ -f "$(f "$2")" ]; then
      cp "$(f "$2")" "$(f "$3")"
    else
      for t in "$FAKE_ROOT"/images/*; do
        [ -f "$t" ] && [ "$(cat "$t")" = "$2" ] && { echo "$2" >"$(f "$3")"; exit 0; }
      done
      exit 1
    fi ;;
esac
`)
	write(t, filepath.Join(bin, "flock"), `#!/bin/sh
# FAKE_RELEASE_BUSY: a pending release's lock (fd 7) is held.
[ -z "${FAKE_RELEASE_BUSY:-}" ] || case " $* " in *" 7 ") exit 1 ;; esac
case " $* " in *[!8]" ") exit 0 ;; esac
[ ! -e "$FAKE_ROOT/locked" ] || exit 1
case " $* " in
  *" -s "*) [ "${FAKE_LOCKED:-}" != all ] ;;
  *) [ -z "${FAKE_LOCKED:-}" ] ;;
esac
`)
	write(t, filepath.Join(bin, "mv"), "#!/bin/sh\nif [ \"$1\" = -Tf ]; then rm -f \"$3\"; exec /bin/mv -f \"$2\" \"$3\"; fi\nexec /bin/mv \"$@\"\n")
	// The rules are devopsy's own: --images goes to the real one, built
	// for the tests, the rest to the test's fake. The real one finds the
	// server's release root itself (its home, without a user config), so
	// its home is the fake's root (FAKE_ROOT), where a test sets one.
	if err := os.Rename(filepath.Join(bin, "devopsy"), filepath.Join(bin, "devopsy.fake")); err != nil {
		t.Fatal(err)
	}
	// A fake that lists nothing (it prints no compose config) runs no
	// services.
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\ncase \"$1\" in --images|"+WatchSessionFlag+") HOME=\"${FAKE_ROOT:-${HOME:-}}\" exec "+Quote(realDevopsy)+" \"$@\" ;; esac\n"+
		`if [ "$*" = '-- config --format json' ] || [ "$*" = '-- --profile * config --format json' ]; then out=$("$(dirname "$0")/devopsy.fake" "$@") || exit; [ -n "$out" ] || out='{"services":{}}'; printf '%s\n' "$out"; exit; fi`+"\n"+
		"exec \"$(dirname \"$0\")/devopsy.fake\" \"$@\"\n")
	for _, f := range []string{"devopsy", "devopsy.fake", "docker", "flock", "mv"} {
		if err := os.Chmod(filepath.Join(bin, f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// cfgJSON is compose config --format json for a project app-prod
// running refs: app-prod-app is service app's build, every other ref a
// service named after it.
func cfgJSON(refs ...string) string {
	svcs := map[string]any{}
	r := strings.NewReplacer(":", "-", "/", "-", "@", "-", ".", "-")
	for _, ref := range refs {
		if ref == "app-prod-app" {
			svcs["app"] = map[string]any{"build": map[string]any{"context": "."}}
			continue
		}
		svcs[r.Replace(ref)] = map[string]any{"image": ref}
	}
	data, err := json.Marshal(map[string]any{"name": "app-prod", "services": svcs})
	if err != nil {
		panic(err)
	}
	return string(data)
}

// writeRecord writes release id's record under base saying mode, as the
// upload does: the server's images follow it (images.ModeOf), never the
// target's Mode, which only says what the operator's checkout is in.
func writeRecord(t *testing.T, base, id, mode string) {
	t.Helper()
	write(t, filepath.Join(base, "releases", id, RecordFile), `{"mode":"`+mode+`","time":"2026-11-02T00:00:00Z","by":"ci"}`+"\n")
}

// fakeImage is the id a tag holds in fakeImageTools' store, "" without
// the tag.
// fakeFetchTag sets t, in a fake devopsy's build run in a release's code/, to the file name of
// the tag the release's fetch file names (images.FetchFile), as compose with that file
// tags a build: empty without one.
const fakeFetchTag = `t=$(sed -n 's/^    image: "\(.*\)"$/\1/p' ../` + images.FetchFile + ` 2>/dev/null | head -1 | tr / _); `

// releaseRuns is the fake image a release's devopsy-compose.yaml runs svc on, by the
// image: it names (the release's bookmark, a hold), else ref: what an up there runs.
func releaseRuns(root, rel, svc, ref string) string {
	data, _ := os.ReadFile(filepath.Join(rel, images.ComposeFile))
	in := false
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") && strings.HasSuffix(line, ":"):
			in = strings.TrimSpace(line) == strconv.Quote(svc)+":"
		case in && strings.HasPrefix(line, "    image: "):
			ref, _ = strconv.Unquote(strings.TrimPrefix(line, "    image: "))
		}
	}
	return fakeImage(root, ref)
}

func fakeImage(root, tag string) string {
	data, _ := os.ReadFile(filepath.Join(root, "images", strings.ReplaceAll(tag, "/", "_")))
	return strings.TrimSpace(string(data))
}

// A release gets its images by mode before it goes live and bookmarks
// them: a failure there puts the live release's names back, a failed run
// step and a rollback restore a release's own images without building or
// pulling, and pruning drops a release's bookmarks.
func TestActivateImages(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	// The fake devopsy logs its calls (cwd basename and arguments); its
	// pull and build put the release's id in the image store, and fail
	// when told. The fake docker's store is a file per tag.
	fake := `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
id=$(pwd -P); id=${id%/code}; id=${id##*/}
case $PWD in */current) at=current ;; *) at=$id ;; esac
echo "$at: $*" >> "$FAKE_ROOT/calls"
mkdir -p "$FAKE_ROOT/images"
case "$*" in
  "-- config --format json"|"-- --profile * config --format json") printf '%s' '` + cfgJSON("app-prod-app", "mariadb:11", "x@sha256:abc") + `' ;;
  "-- --profile * pull --quiet --ignore-buildable" | "-- pull --quiet")
    [ "$*" = "-- pull --quiet" ] || [ -z "${FAIL_PROFILE_PULL:-}" ] || exit 1
    echo "$id${PULLED:-}" > "$FAKE_ROOT/images/mariadb:11"; echo x > "$FAKE_ROOT/images/x@sha256:abc" ;;
  "-- build --pull")
    if [ -n "${FAIL_BUILD:-}" ]; then
      # Another release takes the image lock meanwhile.
      [ -z "${LOCK_AFTER:-}" ] || : >"$FAKE_ROOT/locked"
      exit "$FAIL_BUILD"
    fi
    ` + fakeFetchTag + `echo "$id" >"$FAKE_ROOT/images/${t:-app-prod-app}" ;;
  deploy) exit ${FAIL_RUN:-0} ;;
  --mnt-owners*) [ "$id" != "${FAIL_OWNERS:-}" ] || exit 5 ;;
  "--check-mounts restored restart") exit ${FAIL_RESTART_CHECK:-0} ;;
  --check-start*)
    [ "$at" != current ] || exit ${FAIL_RESTART_START:-0}
    [ "$*" != "--check-start images" ] || exit ${FAIL_START_IMAGES:-0}
    exit ${FAIL_START:-0} ;;
  "--release-steps restart run") exit ${FAIL_RESTART:-0} ;;
esac
exit 0
`
	write(t, filepath.Join(bin, "devopsy"), fake)
	fakeImageTools(t, bin)
	phases := Phases{Run: []string{"deploy"}}
	script := func(tg *Target, id string, rollback bool) string {
		if rollback {
			return RollbackScript(tg, "app-prod")
		}
		return ActivateScript(tg, id, "app-prod", phases, nil)
	}
	run := func(root, script string, extra ...string) (string, error) {
		t.Helper()
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}, extra...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	calls := func(root string) string {
		data, _ := os.ReadFile(filepath.Join(root, "calls"))
		os.Remove(filepath.Join(root, "calls"))
		return string(data)
	}
	// image is what a tag holds: the id of the release that built or
	// pulled it, "" without the tag.
	image := func(root, tag string) string { return fakeImage(root, tag) }

	build := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild}
	root := t.TempDir()
	base := filepath.Join(root, build.Path)
	current := func() string {
		l, _ := os.Readlink(filepath.Join(base, "current"))
		return l
	}
	release := func(id string, extra ...string) (string, error) {
		t.Helper()
		write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		return run(root, script(build, id, false), extra...)
	}

	if out, err := release("1"); err != nil || current() != "releases/1/code" {
		t.Fatalf("build (%v):\n%s", err, out)
	}
	if got, want := calls(root), "1: --missing-vars\n1: --check-names "+base+"\n1: --check-mounts\n1: --check-start\n1: -- config --format json\n1: -- --profile * config --format json\n1: -- --profile * pull --quiet --ignore-buildable\n1: -- build --pull\n1: -- config --format json\n1: -- --profile * config --format json\n1: --check-start images\ncurrent: --mnt-owners\ncurrent: deploy\n"; got != want {
		t.Errorf("build calls:\n%s\nwant:\n%s", got, want)
	}
	if image(root, "app-prod-app:devopsy-app-prod-1") != "1" || image(root, "mariadb:devopsy-app-prod-1") != "1" {
		t.Errorf("release 1 not bookmarked")
	}

	// A failed build: not live, no run step. The pull it made before
	// failing stays: devopsy never moves a pulled name back, which another
	// environment may run (release 1's data services are held by digest).
	// compose's lines are its only words, so devopsy's error names the fetch.
	if out, err := release("2", "FAIL_BUILD=3"); err == nil || current() != "releases/1/code" || !strings.Contains(out, "devopsy: error: release 2 not made current: its images' fetch failed (") {
		t.Fatalf("failed build (%v), current %q:\n%s", err, current(), out)
	}
	if got := calls(root); strings.Contains(got, "deploy") {
		t.Errorf("failed build ran the run step:\n%s", got)
	}
	if got := image(root, "mariadb:11"); got != "2" {
		t.Errorf("after a failed build mariadb:11 is %q's, want 2's: never moved back", got)
	}
	// What it got is bookmarked, so it goes with the release.
	if image(root, "mariadb:devopsy-app-prod-2") != "2" {
		t.Errorf("the failed build's pull is not bookmarked")
	}

	// A failed run step: what its containers were left as reported, then
	// release 1's images restored, nothing built or pulled for it, then
	// its restart: its own image back, the pulled name forward (unchanged
	// in both releases).
	if out, err := release("3", "FAIL_RUN=4"); err == nil || current() != "releases/1/code" || !strings.Contains(out, "images of 1 restored") {
		t.Fatalf("failed run (%v), current %q:\n%s", err, current(), out)
	}
	if got, want := calls(root), "3: --missing-vars\n3: --check-names "+base+"\n3: --check-mounts\n3: --check-start\n3: -- config --format json\n3: -- --profile * config --format json\n3: -- --profile * pull --quiet --ignore-buildable\n3: -- build --pull\n3: -- config --format json\n3: -- --profile * config --format json\n3: --check-start images\ncurrent: --mnt-owners\ncurrent: deploy\ncurrent: -- --profile * ps -a --format {{.Name}} {{.Service}} {{.State}} {{.ExitCode}} {{.Health}}\n1: -- config --format json\n1: -- --profile * config --format json\ncurrent: --check-start\ncurrent: --check-start images\ncurrent: --mnt-owners restored\ncurrent: --check-mounts restored restart\ncurrent: --release-steps restart run\n"; got != want {
		t.Errorf("failed run calls:\n%s\nwant:\n%s", got, want)
	}
	rel1 := filepath.Join(base, "releases", "1")
	if releaseRuns(root, rel1, "app", "app-prod-app") != "1" || image(root, "mariadb:11") != "3" {
		t.Errorf("after a failed run the images are not release 1's: %q %q", releaseRuns(root, rel1, "app", "app-prod-app"), image(root, "mariadb:11"))
	}

	// Giving mnt's entries to their owners fails: a failed run step,
	// never run, and the previous release back, its own owners first.
	if out, err := release("32", "FAIL_OWNERS=32"); err == nil || current() != "releases/1/code" || !strings.Contains(out, "giving the entries of mnt and the named volumes to their owners failed (5), current is back to 1") {
		t.Fatalf("failed owners (%v), current %q:\n%s", err, current(), out)
	}
	if got := calls(root); strings.Contains(got, "current: deploy") || !strings.HasSuffix(got, "current: --mnt-owners restored\ncurrent: --check-mounts restored restart\ncurrent: --release-steps restart run\n") {
		t.Errorf("failed owners calls:\n%s", got)
	}
	// The restart's own owners failing goes on, a warning: the one error is the outcome's.
	if out, err := release("33", "FAIL_RUN=4", "FAIL_OWNERS=1"); err == nil || current() != "releases/1/code" || !strings.Contains(out, "warning: giving the entries of mnt and the named volumes to their owners failed (5): restarting 1 anyway") || strings.Count(out, "error: ") != 1 {
		t.Errorf("the restart's owners failing (%v):\n%s", err, out)
	}

	// The restart's mounts check refusing (a link, or the util image with
	// Docker gone): the previous release stays down, the fix named for
	// whatever the check said, not always a link (review round 9).
	if out, err := release("33", "FAIL_RUN=4", "FAIL_RESTART_CHECK=1"); err == nil || current() != "releases/1/code" || !strings.Contains(out, "not restarting 1") || strings.Contains(out, "once the link is gone") || !strings.Contains(out, "once what the check says is fixed") {
		t.Fatalf("failed run, the restart's check refusing (%v), current %q:\n%s", err, current(), out)
	}

	// The restart failing too: an error that says what may be down and
	// offers what shows it, never a bare "check the site".
	if out, err := release("34", "FAIL_RUN=4", "FAIL_RESTART=6"); err == nil || current() != "releases/1/code" || !strings.Contains(out, "restarting 1 failed too (6): its services may be down") ||
		!strings.Contains(out, " --status") || !strings.Contains(out, " --log") {
		t.Fatalf("failed run, the restart failing too (%v), current %q:\n%s", err, current(), out)
	}

	// The server's judge refusing what the release would start: not
	// live, nothing fetched, nothing run. Refusing its images' own
	// labels once they are here: the fetch failed, not live either.
	calls(root)
	if out, err := release("341", "FAIL_START=1"); err == nil || current() != "releases/1/code" || !strings.Contains(out, "release 341 not made current") {
		t.Fatalf("the judge refusing (%v), current %q:\n%s", err, current(), out)
	}
	if got := calls(root); strings.Contains(got, "pull") || strings.Contains(got, "build") || strings.Contains(got, "deploy") || strings.Contains(got, "--check-start images") {
		t.Errorf("a release the judge refused fetched or ran:\n%s", got)
	}
	if out, err := release("342", "FAIL_START_IMAGES=1"); err == nil || current() != "releases/1/code" || strings.Contains(out, "the images of 342 are ready") || !strings.Contains(out, "release 342 not made current") {
		t.Fatalf("the judge of images refusing (%v), current %q:\n%s", err, current(), out)
	}
	if got := calls(root); strings.Contains(got, "deploy") || !strings.HasSuffix(got, "342: --check-start images\n") {
		t.Errorf("a release whose images the judge refused:\n%s", got)
	}

	// The restart's judge refusing: the previous release not
	// restarted, in the check's words, nothing of it changed (its
	// owners, its run step); to try again for a refusal of the moment
	// or a wait that ran out.
	for _, c := range []struct{ exit, fix, not string }{
		{"1", "once what the check says is fixed:", "try again:"},
		{strconv.Itoa(CheckStartAgain), "try again:", "once what the check says is fixed:"},
		{strconv.Itoa(LockGaveUpExit), "try again:", "once what the check says is fixed:"},
	} {
		out, err := release("343"+c.exit, "FAIL_RUN=4", "FAIL_RESTART_START="+c.exit)
		if err == nil || current() != "releases/1/code" || !strings.Contains(out, "not restarting 1: this server's check refuses it too, for what it says above") ||
			!strings.Contains(out, "what the failed release left running still runs, as its run step left it, until a release goes live") || !strings.Contains(out, c.fix) || strings.Contains(out, c.not) {
			t.Fatalf("the restart's judge exiting %s (%v), current %q:\n%s", c.exit, err, current(), out)
		}
		if got := calls(root); strings.Contains(got, "current: --mnt-owners restored") || strings.Contains(got, "--release-steps restart run") {
			t.Errorf("a restart its judge refused went on:\n%s", got)
		}
	}

	// Another failed run, while another compose project runs the
	// mariadb:11 it pulled: that name stays on it, the rest go back.
	write(t, filepath.Join(root, "users", "35m"), "stage-prod\napp-prod\n")
	if out, err := release("35", "FAIL_RUN=4", "PULLED=m"); err == nil || current() != "releases/1/code" || !strings.Contains(out, "mariadb-11 runs what mariadb:11 holds now") {
		t.Fatalf("failed run with mariadb:11 shared (%v):\n%s", err, out)
	}
	if releaseRuns(root, rel1, "app", "app-prod-app") != "1" || image(root, "mariadb:11") != "35m" {
		t.Errorf("after a failed run with a shared name: app %q, mariadb:11 %q", releaseRuns(root, rel1, "app", "app-prod-app"), image(root, "mariadb:11"))
	}

	// A rollback from 4 to 1 (2, 3 and 35 failed) restores 1's images.
	if out, err := release("4"); err != nil || releaseRuns(root, filepath.Join(base, "releases", "4"), "app", "app-prod-app") != "4" {
		t.Fatalf("release 4 (%v):\n%s", err, out)
	}
	calls(root)
	if out, err := run(root, script(build, "", true)); err != nil || current() != "releases/1/code" || releaseRuns(root, rel1, "app", "app-prod-app") != "1" {
		t.Fatalf("rollback (%v), current %q, app %q:\n%s", err, current(), releaseRuns(root, rel1, "app", "app-prod-app"), out)
	}
	// Its owners from its own labels, as a restored release: labels it
	// cannot read only warn (cmd/devopsy's TestMntOwnersRelease).
	// Judged by the server before its switch, its file then its images.
	if got := calls(root); strings.Contains(got, "pull") || strings.Contains(got, "build") || !strings.Contains(got, "current: --mnt-owners restored\n") ||
		!strings.Contains(got, "1: --check-mounts restored\n1: --check-start\n") || !strings.Contains(got, "1: --check-start images\ncurrent: --mnt-owners restored\n") {
		t.Errorf("rollback fetched images, gave owners as a release, or was not judged:\n%s", got)
	}

	// Pruning drops the bookmarks of the releases it removes.
	keep1 := *build
	keep1.Keep = 1
	write(t, filepath.Join(base, "releases", "5", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	if out, err := run(root, script(&keep1, "5", false)); err != nil {
		t.Fatalf("release 5 (%v):\n%s", err, out)
	}
	if image(root, "app-prod-app:devopsy-app-prod-1") != "" || image(root, "app-prod-app:devopsy-app-prod-4") != "" || image(root, "app-prod-app:devopsy-app-prod-5") != "5" {
		t.Errorf("pruning kept bookmarks of pruned releases, or dropped 5's")
	}

	// A first release whose build fails stays, marked failed, the images
	// it got bookmarked: they go with it (--destroy, --releases remove).
	first := func(env ...string) (string, string, error) {
		root := t.TempDir()
		write(t, filepath.Join(root, build.Path, "releases", "1", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		out, err := run(root, script(build, "1", false), append([]string{"FAIL_BUILD=3"}, env...)...)
		return root, out, err
	}
	r, out, err := first()
	if _, statErr := os.Stat(filepath.Join(r, build.Path, "releases", "1", FailedFile)); err == nil || statErr != nil || image(r, "mariadb:devopsy-app-prod-1") != "1" {
		t.Errorf("failed first release (%v):\n%s", err, out)
	}
	// Never got the lock to fetch: nothing to undo, so no second wait.
	r, out, err = first("FAKE_LOCKED=all")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 75 || strings.Count(out, "waiting for the server's images") != 1 || strings.Contains(out, "-- pull --quiet") {
		t.Errorf("release with the image lock taken (%v):\n%s", err, out)
	}
	if _, statErr := os.Stat(filepath.Join(r, build.Path, "releases", "1", FetchingFile)); statErr == nil {
		t.Errorf("a release that never fetched kept its marker")
	}
	// The fetch failed and another release takes the lock as soon as it
	// goes: the undo ran before (the fetch's pull bookmarked, no marker
	// left), and the directory stays, failed, for a later removal.
	r, out, err = first("LOCK_AFTER=1")
	rel1 = filepath.Join(r, build.Path, "releases", "1")
	if err == nil || !fileExists(filepath.Join(rel1, FailedFile)) || fileExists(filepath.Join(rel1, FetchingFile)) || image(r, "mariadb:devopsy-app-prod-1") != "1" {
		t.Errorf("failed first release, lock taken after the fetch (%v):\n%s", err, out)
	}

	// Image mode: what the release's record says (written by the upload),
	// never the target's (the server decides from the record).
	image2 := &Target{Name: "prod", Path: "app/prod", Mode: ModeImage}
	root = t.TempDir()
	write(t, filepath.Join(root, image2.Path, "releases", "1", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	writeRecord(t, filepath.Join(root, image2.Path), "1", ModeImage)
	if out, err := run(root, script(image2, "1", false)); err != nil {
		t.Fatalf("image (%v):\n%s", err, out)
	}
	// Every profile's services without a build pulled too, never listed.
	if got, want := calls(root), "1: --missing-vars\n1: --check-names "+filepath.Join(root, image2.Path)+"\n1: --check-mounts\n1: --check-start\n1: -- config --format json\n1: -- pull --quiet\n1: -- --profile * pull --quiet --ignore-buildable\n1: -- config --format json\n1: -- --profile * config --format json\n1: --check-start images\ncurrent: --mnt-owners\ncurrent: deploy\n"; got != want {
		t.Errorf("image calls:\n%s\nwant:\n%s", got, want)
	}
	// A profile's image that fails to pull fails the release before it
	// goes live, like any pull, devopsy's error naming the fetch.
	write(t, filepath.Join(root, image2.Path, "releases", "2", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	writeRecord(t, filepath.Join(root, image2.Path), "2", ModeImage)
	if out, err := run(root, script(image2, "2", false), "FAIL_PROFILE_PULL=1"); err == nil || !strings.Contains(out, "devopsy: error: release 2 not made current: its images' fetch failed (") || strings.Contains(calls(root), "deploy") {
		t.Errorf("a profile's pull failing (%v):\n%s", err, out)
	}
	if l, _ := os.Readlink(filepath.Join(root, image2.Path, "current")); l != "releases/1/code" {
		t.Errorf("a profile's pull failing: current %q", l)
	}
}

// Images go with the last release that holds them: two instances share
// an image, and pruning one's release only removes its bookmark; the
// other's pruning removes the names it listed that still point to the
// image, never one that moved on, and never one a container uses.
// Pruning skips while the server's image lock is taken, naming who holds
// it; --destroy then fails having removed nothing.
func TestImagesRemoved(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=1\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
echo "$*" >>"$FAKE_ROOT/calls"
mkdir -p "$FAKE_ROOT/images"
case "$*" in
  "--stdin-guard") exec cat ;;
  "-- config --format json"|"-- --profile * config --format json") printf '{"name":"app","services":{"app":{"image":"registry/app:%s"},"db":{"image":"mariadb:11"}}}' "$TAG" ;;
  "-- pull --quiet") echo "$IMG" >"$FAKE_ROOT/images/registry_app:$TAG"; echo "$IMG" >"$FAKE_ROOT/images/mariadb:11" ;;
esac
exit 0
`)
	fakeImageTools(t, bin)
	root := t.TempDir()
	target := func(instance string) *Target {
		return &Target{Name: "prod", Instance: instance, Path: "app/" + instance + "/prod", Mode: ModeImage, Project: &Project{Name: "app", Instances: true}}
	}
	run := func(script string, env ...string) (string, error) {
		t.Helper()
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}, env...)
		// The ack a gated removal takes once it holds the lock.
		cmd.Stdin = strings.NewReader(AckInput)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	release := func(instance, id, tag, img string, env ...string) string {
		t.Helper()
		tg := target(instance)
		write(t, filepath.Join(root, tg.Path, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		writeRecord(t, filepath.Join(root, tg.Path), id, ModeImage)
		out, err := run(ActivateScript(tg, id, "", Phases{Run: []string{"deploy"}}, nil), append([]string{"TAG=" + tag, "IMG=" + img}, env...)...)
		if err != nil {
			t.Fatalf("release %s of %s (%v):\n%s", id, instance, err, out)
		}
		return out
	}
	exists := func(path string) bool {
		_, err := os.Stat(filepath.Join(root, path))
		return err == nil
	}

	release("a", "1", "abc", "X")
	release("b", "1", "abc", "X")
	if fakeImage(root, "registry/app:devopsy-app-a-prod-1") != "X" || fakeImage(root, "registry/app:devopsy-app-b-prod-1") != "X" {
		t.Fatalf("instances not bookmarked")
	}

	// a's next release prunes a's first: b's bookmark holds X. The release pruned is said, a
	// rollback fewer; the images others keep are no news, said at -v alone.
	if out := release("a", "2", "def", "Y"); !strings.Contains(out, "devopsy: pruned release 1\n") || strings.Contains(out, "kept registry/app:abc") {
		t.Errorf("pruning a release whose images others hold, said:\n%s", out)
	}
	if exists("app/a/prod/releases/1") || fakeImage(root, "registry/app:devopsy-app-a-prod-1") != "" {
		t.Errorf("a's release 1 not pruned")
	}
	if fakeImage(root, "registry/app:abc") != "X" {
		t.Errorf("registry/app:abc went while b's release held it")
	}

	// The server's image lock taken: pruning skips, naming the holder and how long it has held
	// it, 75 seconds and the release's own time. The gone one's pid no process has, past
	// Linux's and macOS's highest.
	holders := filepath.Join(root, ImagesHolders)
	write(t, filepath.Join(holders, strconv.Itoa(os.Getpid())), fmt.Sprintf("%d other-prod fetching\n", time.Now().Unix()-75))
	write(t, filepath.Join(holders, "2147483646"), fmt.Sprintf("%d gone-prod fetching\n", time.Now().Unix()))
	out := release("b", "2", "def", "Y", "FAKE_LOCKED=1")
	if !regexp.MustCompile(`pruning skipped: the server's images are in use by other-prod \(fetching, 1m(1[5-9]|[2-5][0-9])s\)`).MatchString(out) || !strings.Contains(out, "the next release prunes") || !exists("app/b/prod/releases/1") {
		t.Errorf("pruning with the lock taken:\n%s", out)
	}
	if exists(filepath.Join(ImagesHolders, "2147483646")) {
		t.Errorf("a gone holder's file stays")
	}
	os.RemoveAll(holders)

	// b's next release prunes both of b's earlier ones: X loses its last
	// bookmark, so registry/app:abc goes; mariadb:11 moved on to Y and
	// stays, and Y is held by a's and b's live releases: b's release 2's
	// name of it is recorded, retried until nothing holds Y.
	out = release("b", "3", "def", "Y")
	if exists("app/b/prod/releases/1") || exists("app/b/prod/releases/2") {
		t.Errorf("b's releases 1 and 2 not pruned:\n%s", out)
	}
	if fakeImage(root, "registry/app:abc") != "" || !strings.Contains(out, "removed registry/app:abc: no other release used it") {
		t.Errorf("registry/app:abc stays with no release holding it:\n%s", out)
	}
	if fakeImage(root, "mariadb:11") != "Y" || fakeImage(root, "registry/app:def") != "Y" {
		t.Errorf("names of the live releases went")
	}
	// Once per pruning that removed releases: a's and this one.
	if got := readFile(filepath.Join(root, "pruned")); got != "prune\nprune\n" {
		t.Errorf("image prune ran %q", got)
	}

	// --destroy removes every release's images; a name a container uses
	// stays, with Docker's reason. b's release 3 runs Z alone here.
	write(t, filepath.Join(root, "app/b/prod/releases/3", ImagesFile), "registry/app:def\tZ\n")
	write(t, filepath.Join(root, "images", "registry_app:devopsy-app-b-prod-3"), "Z\n")
	write(t, filepath.Join(root, "images", "registry_app:def"), "Z\n")
	// A release whose fetch was cut off is recovered first, so what it
	// got goes too.
	write(t, filepath.Join(root, "app/b/prod/releases/4", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	write(t, filepath.Join(root, "app/b/prod/releases/4", FetchingFile), "")
	out, err := run(DestroyScript(target("b"), ""), "FAKE_IN_USE=registry/app:def", "TAG=ghi")
	if err != nil || !strings.Contains(out, "registry/app:def stays: conflict: a container uses registry/app:def") || exists("app/b/prod") {
		t.Errorf("destroy b (%v):\n%s", err, out)
	}
	// Its uid claim goes last, after the removal; and with nothing left of the environment,
	// as a cut destroy leaves it, the next one frees it still.
	freed := "--free-uids " + filepath.Join(root, "app", "b", "prod") + "\n"
	if calls := readFile(filepath.Join(root, "calls")); !strings.HasSuffix(calls, freed) {
		t.Errorf("destroy b's last call is not its claim's free:\n%s", calls)
	}
	if err := os.Remove(filepath.Join(root, "calls")); err != nil {
		t.Fatal(err)
	}
	if out, err := run(DestroyScript(target("b"), ""), "TAG=ghi"); err != nil || !strings.Contains(out, "nothing at") {
		t.Errorf("destroy of nothing (%v):\n%s", err, out)
	}
	if calls := readFile(filepath.Join(root, "calls")); !strings.Contains(calls, freed) {
		t.Errorf("a destroy finding nothing does not free the claim:\n%s", calls)
	}
	// A part of its path linked to no directory is a disk not mounted, whose environment is
	// back once it is: the destroy refuses, with the fix to mount it, and frees nothing. Linked
	// to one, it finds nothing there and frees the claim.
	disk := filepath.Join(t.TempDir(), "disk")
	if err := os.Symlink(filepath.Join(disk, "c"), filepath.Join(root, "app", "c")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "calls")); err != nil {
		t.Fatal(err)
	}
	if out, err := run(DestroyScript(target("c"), ""), "TAG=ghi"); err == nil || !strings.Contains(out, "links to no directory") || !strings.Contains(out, "mount the disk") ||
		strings.Contains(out, "nothing at") || strings.Contains(readFile(filepath.Join(root, "calls")), "--free-uids") {
		t.Errorf("destroy through a link to no directory (%v):\n%s\n%s", err, out, readFile(filepath.Join(root, "calls")))
	}
	if err := os.MkdirAll(filepath.Join(disk, "c"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := run(DestroyScript(target("c"), ""), "TAG=ghi"); err != nil || !strings.Contains(out, "nothing at") ||
		!strings.Contains(readFile(filepath.Join(root, "calls")), "--free-uids "+filepath.Join(root, "app", "c", "prod")+"\n") {
		t.Errorf("destroy through a link to a directory with nothing in it (%v):\n%s", err, out)
	}
	if err := os.Remove(filepath.Join(root, "app", "c")); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(out, "fetch of release 4 was interrupted") {
		t.Errorf("destroy did not recover release 4:\n%s", out)
	}
	// What Docker refused is recorded in the project's directory, which
	// outlives the environment.
	left := filepath.Join(root, "app", ImagesLeftFile)
	if got := readFile(left); !strings.Contains(got, "\tapp-b-prod\t3\tregistry/app:def\tZ\tconflict: a container uses registry/app:def\n") {
		t.Errorf("registry/app:def not recorded: %q", got)
	}

	// --releases remove checks again under the lock: the current release,
	// or one gone meanwhile, refuses them all.
	write(t, filepath.Join(root, "app/a/prod/releases/1", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	for _, ids := range [][]string{{"1", "2"}, {"1", "9"}} {
		out, err := run(ReleasesRemoveScript(target("a"), "", ids, false))
		if err == nil || !strings.Contains(out, "nothing removed") || !exists("app/a/prod/releases/1") {
			t.Errorf("remove %v (%v):\n%s", ids, err, out)
		}
	}
	// A bookmark Docker refuses to remove (the image's last name, a
	// stopped container using it) says so: nothing lists it again.
	write(t, filepath.Join(root, "app/a/prod/releases/1", ImagesFile), "mariadb:10\n")
	write(t, filepath.Join(root, "images", "mariadb:10"), "W\n")
	write(t, filepath.Join(root, "images", "mariadb:devopsy-app-a-prod-1"), "W\n")
	// Another project's record is its own: left alone.
	write(t, filepath.Join(root, "other", ImagesLeftFile), "1\tother-prod\t9\tother:1\tV\tconflict\n")
	write(t, filepath.Join(root, "images", "other:1"), "V\n")
	// The recorded registry/app:def is retried: no container uses it now.
	if out, err := run(ReleasesRemoveScript(target("a"), "", []string{"1"}, false), "FAKE_IN_USE=mariadb:devopsy-app-a-prod-1"); err != nil || exists("app/a/prod/releases/1") || !strings.Contains(out, "removed release 1") || !strings.Contains(out, "mariadb:devopsy-app-a-prod-1 stays: conflict") || !strings.Contains(out, "removed registry/app:def, left by release 3 of app-b-prod") || strings.Contains(out, "other:1") || !exists(filepath.Join("other", ImagesLeftFile)) {
		t.Errorf("remove 1 (%v):\n%s", err, out)
	}
	if got := readFile(left); strings.Contains(got, "registry/app:def") || strings.Count(got, "\n") != 2 || !strings.Contains(got, "\tapp-a-prod\t1\tmariadb:devopsy-app-a-prod-1\tW\t") || !strings.Contains(got, "\tapp-b-prod\t2\tmariadb:11\tY\t") {
		t.Errorf("record after the retry: %q", got)
	}
	out, err = run(ReleasesScript(target("a")))
	if err != nil {
		t.Fatalf("releases (%v):\n%s", err, out)
	}
	if l := ParseLeft(out); len(l) != 2 || l[1].Ref != "mariadb:devopsy-app-a-prod-1" || l[1].Name != "app-a-prod" || l[1].Release != "1" || !strings.HasPrefix(l[1].Why, "conflict") {
		t.Errorf("left parsed: %+v\n%s", l, out)
	}
	if rs := ParseReleases(out); len(rs) != 1 || rs[0].ID != "2" {
		t.Errorf("releases parsed: %+v", rs)
	}
	// Each image with its version, else its short digest, once however many services run it.
	write(t, filepath.Join(root, "app/a/prod/releases/2", ImagesFile), "registry/app:abc\tI1\tapp\tpulled\tregistry/app@sha256:0123456789abcdef\t1.2\nmariadb:11\tI2\tdatabase\tpulled\tmariadb@sha256:0123456789abcdef\nmariadb:11\tI2\treplica\tpulled\tmariadb@sha256:0123456789abcdef\napp-a-prod-x\tI3\tx\town\n")
	out, _ = run(ReleasesScript(target("a")))
	if rs := ParseReleases(out); len(rs) != 1 || strings.Join(rs[0].Images, " ") != "registry/app:abc=1.2 mariadb:11=sha256:0123456789ab app-a-prod-x" {
		t.Errorf("images with versions: %+v", rs)
	}
	if f := FormatReleases(out, false, 0); !strings.Contains(f, "Images the project's removals left") || !strings.Contains(f, "  mariadb:devopsy-app-a-prod-1  app-a-prod, release 1, ") {
		t.Errorf("formatted:\n%s", f)
	}
	// A release never made current, cut off mid-fetch: in progress while
	// its activation holds its marker's lock, else failed (a fetch cut
	// off).
	write(t, filepath.Join(root, "app/a/prod/releases/5", PendingFile), "")
	write(t, filepath.Join(root, "app/a/prod/releases/5", FetchingFile), "")
	for env, want := range map[string]string{"FAKE_UNUSED=1": "FAILED", "FAKE_RELEASE_BUSY=1": "IN PROGRESS"} {
		out, err := run(ReleasesScript(target("a")), env)
		if rs := ParseReleases(out); err != nil || len(rs) != 2 || rs[0].State() != want {
			t.Errorf("pending release with %s (%v): %+v\n%s", env, err, rs, out)
		}
	}
	// Pending alone, nothing running it: incomplete.
	os.Remove(filepath.Join(root, "app/a/prod/releases/5", FetchingFile))
	if out, err := run(ReleasesScript(target("a"))); err != nil || ParseReleases(out)[0].State() != "INCOMPLETE" {
		t.Errorf("pending alone (%v):\n%s", err, out)
	}
	os.RemoveAll(filepath.Join(root, "app/a/prod/releases/5"))

	// --destroy with the lock taken: nothing removed.
	os.Remove(filepath.Join(root, "calls"))
	out, err = run(DestroyScript(target("a"), ""), "FAKE_LOCKED=1")
	if err == nil || !strings.Contains(out, "stays as it was") || !exists("app/a/prod/releases/2") || fakeImage(root, "registry/app:devopsy-app-a-prod-2") != "Y" {
		t.Errorf("destroy with the image lock taken (%v):\n%s", err, out)
	}
	if strings.Contains(readFile(filepath.Join(root, "calls")), "--destroy-data") {
		t.Errorf("destroy took data down without the image lock")
	}

	// A removal cut off after untagging is finished by the next one: the
	// bookmark went, the listing keeps the image's id.
	write(t, filepath.Join(root, "app/a/prod/releases/7", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	write(t, filepath.Join(root, "app/a/prod/releases/7", ImagesFile), "old:1\tO\n")
	write(t, filepath.Join(root, "images", "old:1"), "O\n")
	if out, err := run(ReleasesRemoveScript(target("a"), "", []string{"7"}, false), "FAKE_IN_USE=mariadb:devopsy-app-a-prod-1"); err != nil || fakeImage(root, "old:1") != "" || exists("app/a/prod/releases/7") {
		t.Errorf("remove 7, cut off before (%v):\n%s", err, out)
	}

	// With Docker not answering, nothing is removed, the record included, said in one error.
	out, err = run(DestroyScript(target("a"), ""), "FAKE_DOCKER_DOWN=1")
	if err == nil || !strings.Contains(out, "devopsy: error: Docker is not answering\n") || strings.Count(out, "devopsy: error: ") != 1 || !exists("app/a/prod/releases/2") || !exists(filepath.Join("app", ImagesLeftFile)) {
		t.Errorf("destroy with Docker down (%v):\n%s", err, out)
	}
	// Run in a session, its token taken as a session's head takes it: what devopsy proved, and
	// every other byte.
	const tok = "0123456789abcdef0123456789abcdef"
	inSession := func(script string, env ...string) (*proofSink, error) {
		t.Helper()
		out, err := run(ProofTaken()+script, append(env, ProofEnv+"="+tok)...)
		got := &proofSink{}
		r := report.NewProofReader(got).Token(tok)
		_, _ = r.Write([]byte(out))
		r.Flush()
		return got, err
	}
	// A door that refuses (a project user's docker, devopsy itself: the same file, links
	// resolved) is said as the door said it, proven, not as Docker not answering.
	door := t.TempDir()
	if err := testfile.Write(filepath.Join(door, "devopsy"), []byte("#!/bin/sh\ncase $0 in */docker) exec "+Quote(filepath.Join(bin, "docker"))+" \"$@\" ;; esac\nexec "+Quote(filepath.Join(bin, "devopsy"))+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(door, "devopsy"), filepath.Join(door, "docker")); err != nil {
		t.Fatal(err)
	}
	said, err := inSession(DestroyScript(target("a"), ""), "FAKE_DOOR_REFUSES=1", "PATH="+door+":"+bin+":/usr/bin:/bin")
	if proven := strings.Join(said.proven, "\n"); err == nil || !strings.Contains(proven, "devopsy: error: W0014: the server's settings for project users cannot be read, so every project user is refused\ndevopsy: | report W0014") ||
		strings.Contains(proven+said.plain.String(), "Docker is not answering") || !exists("app/a/prod/releases/2") {
		t.Errorf("destroy with the door refusing (%v):\n%q\n%s", err, said.proven, said.plain.String())
	}
	// A door that proved no error line (a warning, then its exit) refused nothing: Docker is not
	// answering, the warning said as the door said it.
	said, err = inSession(DestroyScript(target("a"), ""), "FAKE_DOOR_REFUSES=warning", "PATH="+door+":"+bin+":/usr/bin:/bin")
	if proven := strings.Join(said.proven, "\n"); err == nil || !strings.Contains(proven, "devopsy: warning: W0001") || !strings.Contains(proven, "devopsy: error: Docker is not answering") || !exists("app/a/prod/releases/2") {
		t.Errorf("destroy with the door proving a warning alone (%v):\n%q\n%s", err, said.proven, said.plain.String())
	}
	// A door that answers after a warning passes the warning on as it said it, proven, and the
	// lock is taken (a removal of a release not there then refuses, after it).
	said, _ = inSession(ReleasesRemoveScript(target("a"), "", []string{"99"}, false), "FAKE_DOOR_WARNS=1", "PATH="+door+":"+bin+":/usr/bin:/bin")
	if proven := strings.Join(said.proven, "\n"); !strings.Contains(proven, "devopsy: warning: W0001") || strings.Contains(proven, "Docker is not answering") || !exists("app/a/prod/releases/2") {
		t.Errorf("a removal with the door answering after a warning:\n%q\n%s", said.proven, said.plain.String())
	}
	// Docker itself saying the door's words is Docker failing: its words pass as they came, never
	// taken for devopsy's.
	said, err = inSession(DestroyScript(target("a"), ""), "FAKE_DOOR_REFUSES=1")
	if proven := strings.Join(said.proven, "\n"); err == nil || !strings.Contains(proven, "devopsy: error: Docker is not answering") || strings.Contains(proven, "W0014") ||
		!strings.Contains(said.plain.String(), "devopsy: error: W0014") || !exists("app/a/prod/releases/2") {
		t.Errorf("destroy with Docker saying the door's words (%v):\n%q\n%s", err, said.proven, said.plain.String())
	}

	// Once its container is gone, the next removal removes what was left,
	// even a line cut short of its newline.
	write(t, left, strings.TrimSuffix(readFile(left), "\n"))
	if out, err := run(ReleasesScript(target("a"))); err != nil || len(ParseReleases(out)) != 1 || len(ParseLeft(out)) != 2 {
		t.Errorf("releases with a record cut short (%v):\n%s", err, out)
	}
	// Holder files are for messages only: one that cannot be written
	// (a full disk) does not stop the removal.
	os.RemoveAll(filepath.Join(root, ImagesHolders))
	write(t, filepath.Join(root, ImagesHolders), "")
	out, err = run(DestroyScript(target("a"), ""))
	if err != nil || !strings.Contains(out, "removed mariadb:devopsy-app-a-prod-1, left by release 1 of app-a-prod") {
		t.Errorf("destroy a (%v):\n%s", err, out)
	}
	// b's name of Y stays recorded: the bookmarks of a's release 2 and b's release 3, whose
	// listings were rewritten above, still hold Y.
	if got := readFile(left); strings.Count(got, "\n") != 1 || !strings.Contains(got, "\tapp-b-prod\t2\tmariadb:11\tY\t") || fakeImage(root, "mariadb:devopsy-app-b-prod-3") != "Y" {
		t.Errorf("after destroying a, the record holds %q", got)
	}
}

// A release writes devopsy's compose file, its database labeled with
// the image it was given and held by nothing; one whose database's
// version is lower than its data's is refused before its fetch (its
// image never pulled), and goes through with --accept-image, which
// starts its data's history over; a release that syncs from a parent at
// a higher version is refused before anything of the sync.
func TestActivateDataImages(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
mkdir -p "$FAKE_ROOT/images"
case "$*" in
  "-- config --format json"|"-- --profile * config --format json") printf '{"name":"app-prod","services":{"db":{"image":"%s","labels":{"devopsy.data":"true","devopsy.data.version":"%s"}}}}' "$DB" "${DB#*:}" ;;
  "-- --profile * pull --quiet --ignore-buildable") echo "$IMG" >"$FAKE_ROOT/images/$DB" ;;
esac
exit 0
`)
	fakeImageTools(t, bin)
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild, Address: "vm1:prod", Project: &Project{Name: "app"}}
	base := filepath.Join(root, tg.Path)
	release := func(id string, env ...string) (string, error) {
		t.Helper()
		write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		cmd := exec.Command("sh", "-c", ActivateScript(tg, id, "app-prod", Phases{Run: []string{"deploy"}}, nil))
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	current := func() string { l, _ := os.Readlink(filepath.Join(base, "current")); return l }
	if out, err := release("1", "DB=mariadb:11.8", "IMG=I1"); err != nil || current() != "releases/1/code" {
		t.Fatalf("release 1 (%v):\n%s", err, out)
	}
	if got := readFile(filepath.Join(base, "releases", "1", images.ComposeFile)); heldIn(got, "mariadb:11.8") || !strings.Contains(got, `"devopsy.digest": "mariadb@I1"`) {
		t.Errorf("devopsy's compose file:\n%s", got)
	}
	// What ran on the data: none here (no container), so written by hand,
	// then this one.
	write(t, filepath.Join(base, images.HistoryFile), "1\tdb\tran\tmariadb:11.8\tI1\tmariadb@I1\t11.8\t11.8\n")
	out, err := release("2", "DB=mariadb:11.4", "IMG=I0")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || current() != "releases/1/code" || !strings.Contains(out, "db: devopsy.data.version=11.4 is lower than its data's version, 11.8") || !strings.Contains(out, "release 2 not made current") || !strings.Contains(out, "devopsy @"+HintAddress(tg)+" --release --accept-image db") || strings.Contains(out, "pulling") || strings.Count(out, "devopsy: error: ") != 1 {
		t.Fatalf("refused release 2 (%v), current %q:\n%s", err, current(), out)
	}
	if fakeImage(root, "mariadb:11.4") != "" {
		t.Errorf("the refused release pulled its image")
	}
	if out, err := release("3", "DB=mariadb:11.4", "IMG=I0", ImagesAcceptEnv+"=db"); err != nil || current() != "releases/3/code" || !strings.Contains(out, "accepted (--accept-image): running them anyway") {
		t.Fatalf("release 3 with --accept-image (%v):\n%s", err, out)
	}
	// What --accept-image let through is the activation's: read after its run
	// step, then gone, so a rollback to the release forces nothing.
	if fileExists(filepath.Join(base, "releases", "3", images.ForcedFile)) {
		t.Errorf("the forced file outlived its activation")
	}
	// A release that syncs from a parent whose data is at a higher
	// version: refused at its check, before its fetch, before anything of
	// the sync (S59).
	parent := "data\tdb\nran\t1\tdb\tran\tmariadb:12.1\tP1\tmariadb@P1\t12.1\t12.1\n"
	write(t, filepath.Join(base, "releases", "4", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	cmd := exec.Command("sh", "-c", ActivateScript(tg, "4", "app-prod", Phases{Run: []string{"deploy"}}, &SyncOptions{From: "vm1:prod", ID: "1.2", Images: parent}))
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root, "DB=mariadb:11.4", "IMG=I0"}
	// Its stdin is the answer's pipe, open for as long as devopsy runs.
	r, w, perr := os.Pipe()
	if perr != nil {
		t.Fatal(perr)
	}
	defer w.Close()
	cmd.Stdin = r
	o, err := cmd.CombinedOutput()
	r.Close()
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || current() != "releases/3/code" || !strings.Contains(string(o), "db: devopsy.data.version=11.4 is lower than the parent's data's version, 12.1") || strings.Contains(string(o), SyncMarker) || strings.Contains(string(o), "pulling") {
		t.Fatalf("a release syncing from a parent that never ran its image (%v):\n%s", err, o)
	}
}

// Bug: syncRestorePipe unsets the sync's variables before the run step
// ("the run and after steps are no sync's"), but not the parent's data
// images (images.SyncImagesEnv), exported for the whole activation: the
// run step and every command and container it starts get the base64 of
// the parent's history, unbounded, and any devopsy --images it runs
// checks against a sync that is over. Nor a --reset's SyncResetEnv: a
// devopsy the run step ran would take itself for part of a reset.
func TestSyncImagesNotInRunStep(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
mkdir -p "$FAKE_ROOT/images"
case "$*" in
  "-- config --format json"|"-- --profile * config --format json") printf '{"name":"app-dev","services":{"db":{"image":"mariadb:11.8","labels":{"devopsy.data":"true","devopsy.data.version":"any"}}}}' ;;
  "-- --profile * pull --quiet --ignore-buildable") echo P1 >"$FAKE_ROOT/images/mariadb:11.8" ;;
  deploy) echo "deploy from=${DEVOPSY_SYNC_FROM_TARGET:-} images=${`+images.SyncImagesEnv+`:-} reset=${`+SyncResetEnv+`:-}" >>"$FAKE_ROOT/calls" ;;
esac
exit 0
`)
	fakeImageTools(t, bin)
	root := t.TempDir()
	tg := &Target{Name: "dev", Address: "vm2:dev", Path: "app/dev", Mode: ModeBuild}
	write(t, filepath.Join(root, tg.Path, "releases", "1", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	parent := "image\tdb\tmariadb:11.8\tP1\tmariadb@P1\nran\t1\tdb\tran\tmariadb:11.8\tP1\tmariadb@P1\n"
	cmd := exec.Command("sh", "-c", ActivateScript(tg, "1", "app-dev", Phases{Run: []string{"deploy"}}, &SyncOptions{From: "vm1:prod", ID: "1.2", Images: parent, Reset: true}))
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	cmd.Stdin = r
	_, _ = w.WriteString("go\n")
	out, err := cmd.CombinedOutput()
	r.Close()
	calls := readFile(filepath.Join(root, "calls"))
	if err != nil || !strings.Contains(calls, "deploy from=") {
		t.Fatalf("the release that syncs (%v), calls %q:\n%s", err, calls, out)
	}
	if !strings.Contains(calls, "deploy from= images= reset=\n") {
		t.Errorf("the run step gets the sync's variables: %q", calls)
	}
}

// Two tags of one repository in a release get a bookmark each, so a
// rollback puts each back on its own image, and a ref by digest gets one
// too, so docker image prune -f leaves a rollback's image alone.
func TestBookmarksPerRef(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
mkdir -p "$FAKE_ROOT/images"
case "$*" in
  "-- config --format json"|"-- --profile * config --format json") printf '%s' '`+cfgJSON("postgres:15", "postgres:16", "x@sha256:abc")+`' ;;
  "-- pull --quiet") echo "A$IMG" >"$FAKE_ROOT/images/postgres:15"; echo "B$IMG" >"$FAKE_ROOT/images/postgres:16"; echo "D$IMG" >"$FAKE_ROOT/images/x@sha256:abc" ;;
esac
exit 0
`)
	fakeImageTools(t, bin)
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeImage, Project: &Project{Name: "app"}}
	run := func(script string, env ...string) {
		t.Helper()
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}, env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v:\n%s", err, out)
		}
	}
	for _, id := range []string{"1", "2"} {
		write(t, filepath.Join(root, tg.Path, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		writeRecord(t, filepath.Join(root, tg.Path), id, ModeImage)
		run(ActivateScript(tg, id, "", Phases{Run: []string{"deploy"}}, nil), "IMG="+id)
	}
	cksum := func(ref string) string {
		out, err := exec.Command("sh", "-c", "printf '%s' \"$0\" | cksum | cut -d ' ' -f 1", ref).Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	if fakeImage(root, "postgres:devopsy-app-prod-1-"+cksum("postgres:15")) != "A1" || fakeImage(root, "postgres:devopsy-app-prod-1-"+cksum("postgres:16")) != "B1" {
		t.Errorf("postgres:15 and postgres:16 do not have a bookmark each")
	}
	if fakeImage(root, "x:devopsy-app-prod-1") != "D1" {
		t.Errorf("the ref by digest has no bookmark")
	}
	run(RollbackScript(tg, ""))
	// Pulled names under the same names in both releases go forward.
	if fakeImage(root, "postgres:15") != "A2" || fakeImage(root, "postgres:16") != "B2" {
		t.Errorf("rollback: postgres:15 is %q, postgres:16 %q", fakeImage(root, "postgres:15"), fakeImage(root, "postgres:16"))
	}
}

// An interrupted fetch leaves no stray images: a signal runs the trap
// (what was fetched bookmarked, the live release's names back, the release
// marked failed, 130), and a fetch whose session dropped without one leaves
// its marker, which the next release recovers the same way.
func TestFetchInterrupted(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
`+testfile.Waits+`if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
id=$(pwd -P); id=${id%/code}; id=${id##*/}
mkdir -p "$FAKE_ROOT/images"
case "$*" in
  "-- config --format json"|"-- --profile * config --format json") printf '%s' '`+cfgJSON("app-prod-app", "mariadb:11")+`' ;;
  "-- --profile * pull --quiet --ignore-buildable") echo "$id" >"$FAKE_ROOT/images/mariadb:11" ;;
  "-- build --pull")
    if [ -n "${FAKE_HANG:-}" ]; then touch "$FAKE_ROOT/building"; sleep 30; exit 1; fi
    if [ -n "${FAKE_DROP:-}" ]; then
      touch "$FAKE_ROOT/building"
      waitFor "$FAKE_ROOT/dropped"
    fi
    `+fakeFetchTag+`echo "$id" >"$FAKE_ROOT/images/${t:-app-prod-app}" ;;
esac
exit 0
`)
	fakeImageTools(t, bin)
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild}
	base := filepath.Join(root, tg.Path)
	command := func(id string, env ...string) *exec.Cmd {
		write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		cmd := exec.Command("sh", "-c", ActivateScript(tg, id, "app-prod", Phases{Run: []string{"deploy"}}, nil))
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}, env...)
		return cmd
	}
	exists := func(path string) bool {
		_, err := os.Stat(filepath.Join(base, path))
		return err == nil
	}
	if out, err := command("1").CombinedOutput(); err != nil {
		t.Fatalf("release 1 (%v):\n%s", err, out)
	}

	// Release 2's session dropped mid-fetch: its marker stays and the
	// names point at what it got.
	write(t, filepath.Join(base, "releases", "2", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	write(t, filepath.Join(base, "releases", "2", FetchingFile), "")
	write(t, filepath.Join(root, "images", "app-prod-app"), "2\n")
	write(t, filepath.Join(root, "images", "mariadb:11"), "2\n")
	out, err := command("3").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "the images' fetch of release 2 was interrupted") {
		t.Fatalf("release 3 (%v):\n%s", err, out)
	}
	if !exists("releases/2/"+FailedFile) || exists("releases/2/"+FetchingFile) || fakeImage(root, "app-prod-app:devopsy-app-prod-2") != "2" {
		t.Errorf("release 2 not recovered:\n%s", out)
	}
	if exists("releases/3/" + FetchingFile) {
		t.Errorf("release 3 kept its marker")
	}

	// Release 3a's session drops while it builds, with no signal (-T):
	// the build ends well and img bookmark ignores SIGPIPE, so the shell
	// must die at a write before the marker goes and current switches.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	dropped := command("3a", "FAKE_DROP=1")
	dropped.Stdout, dropped.Stderr = w, w
	os.Remove(filepath.Join(root, "building"))
	if err := dropped.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	for start := time.Now(); time.Since(start) < startWait && !fileExists(filepath.Join(root, "building")); {
		time.Sleep(50 * time.Millisecond)
	}
	r.Close()
	write(t, filepath.Join(root, "dropped"), "")
	if err := dropped.Wait(); err == nil {
		t.Errorf("release 3a went on without its session")
	}
	if l, _ := os.Readlink(filepath.Join(base, "current")); l != "releases/3/code" || !exists("releases/3a/"+FetchingFile) || fakeImage(root, "app-prod-app:devopsy-app-prod-3a") != "3a" {
		t.Errorf("dropped release 3a: current %q, marker %v, bookmark %q", l, exists("releases/3a/"+FetchingFile), fakeImage(root, "app-prod-app:devopsy-app-prod-3a"))
	}

	// interrupt runs cmd until its build hangs, checks what it can only
	// see then, and sends SIGTERM to its process group.
	interrupt := func(cmd *exec.Cmd, during func()) (string, int) {
		t.Helper()
		os.Remove(filepath.Join(root, "building"))
		var buf bytes.Buffer
		cmd.Stdout, cmd.Stderr = &buf, &buf
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		for start := time.Now(); time.Since(start) < startWait && !fileExists(filepath.Join(root, "building")); {
			time.Sleep(50 * time.Millisecond)
		}
		during()
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait()
		return buf.String(), cmd.ProcessState.ExitCode()
	}

	// Release 4 gets SIGTERM while it builds, after pulling mariadb:11.
	out4, code := interrupt(command("4", "FAKE_HANG=1"), func() {})
	if code != 130 || !strings.Contains(out4, "the images' fetch was interrupted") || !strings.Contains(out4, "release 4 not made current") || strings.Count(out4, "devopsy: error: ") != 1 {
		t.Fatalf("interrupted release 4 (exit %d):\n%s", code, out4)
	}
	if !exists("releases/4/"+FailedFile) || exists("releases/4/"+FetchingFile) {
		t.Errorf("release 4 not marked failed, or kept its marker")
	}
	// Its pull stays on the name: devopsy never moves a pulled name back. The live release
	// runs its own by its bookmark, which the fetch never moved.
	rel3 := filepath.Join(base, "releases", "3")
	if fakeImage(root, "mariadb:devopsy-app-prod-4") != "4" || fakeImage(root, "mariadb:11") != "4" || releaseRuns(root, rel3, "app", "app-prod-app") != "3" {
		t.Errorf("release 4's pull not bookmarked, or its names not as it left them, or 3 not on its own app: %q %q", fakeImage(root, "mariadb:11"), releaseRuns(root, rel3, "app", "app-prod-app"))
	}

	// A rollback to 1 (2 and 4 failed) whose bookmarks are gone fetches
	// again; interrupted, nothing changes: 3 stays current with its
	// images, and 1 is neither marked fetching nor failed, so a later
	// rollback still finds it, nor bookmarked from the names.
	for _, ref := range []string{"app-prod-app", "mariadb"} {
		os.Remove(filepath.Join(root, "images", ref+":devopsy-app-prod-1"))
	}
	rollback := exec.Command("sh", "-c", RollbackScript(tg, "app-prod"))
	rollback.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root, "FAKE_HANG=1"}
	outR, code := interrupt(rollback, func() {
		if exists("releases/1/" + FetchingFile) {
			t.Errorf("the rollback marked release 1 as fetching")
		}
	})
	if code != 130 || !strings.Contains(outR, "rolling back to 1") || !strings.Contains(outR, "the images' fetch was interrupted") || !strings.Contains(outR, "nothing changed: current is still 3") || strings.Count(outR, "devopsy: error: ") != 1 {
		t.Fatalf("interrupted rollback (exit %d):\n%s", code, outR)
	}
	if l, _ := os.Readlink(filepath.Join(base, "current")); l != "releases/3/code" {
		t.Errorf("current is %q after an interrupted rollback", l)
	}
	if exists("releases/1/"+FailedFile) || exists("releases/1/"+FetchingFile) {
		t.Errorf("release 1 marked failed or fetching by an interrupted rollback")
	}
	// Its own image back; the name its fetch pulled stays pulled.
	if fakeImage(root, "mariadb:11") != "1" || releaseRuns(root, rel3, "app", "app-prod-app") != "3" {
		t.Errorf("3's images not back after the rollback: mariadb:11 %q, app %q", fakeImage(root, "mariadb:11"), releaseRuns(root, rel3, "app", "app-prod-app"))
	}
	// 1 keeps the bookmarks it had: what the names held when interrupted
	// (3's app, not built again yet) is not what 1 ran.
	for _, ref := range []string{"app-prod-app", "mariadb"} {
		if img := fakeImage(root, ref+":devopsy-app-prod-1"); img != "" {
			t.Errorf("the interrupted rollback bookmarked %s as release 1's: %q", ref, img)
		}
	}

	// Release 4b gets Ctrl-C right after its fetch (here as the fetching
	// marker goes): ignored until the run step, so nothing of the switch
	// dies halfway, and the release goes live with its names.
	// As a terminal's Ctrl-C does: SIGINT to the whole group, rm too.
	write(t, filepath.Join(bin, "rm"), "#!/bin/sh\ncase \"$*\" in *"+FetchingFile+"*) [ -z \"${FAKE_INT_AT_RM:-}\" ] || kill -INT 0 ;; esac\nexec /bin/rm \"$@\"\n")
	if err := os.Chmod(filepath.Join(bin, "rm"), 0o755); err != nil {
		t.Fatal(err)
	}
	late := command("4b", "FAKE_INT_AT_RM=1")
	late.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	outLate, errLate := late.CombinedOutput()
	os.Remove(filepath.Join(bin, "rm"))
	if l, _ := os.Readlink(filepath.Join(base, "current")); errLate != nil || l != "releases/4b/code" || exists("releases/4b/"+FailedFile) || fakeImage(root, "mariadb:11") != "4b" {
		t.Errorf("Ctrl-C right after the fetch (%v): current %q:\n%s", errLate, l, outLate)
	}

	// Release 5's -T session drops while it builds (watchSession): its
	// stdin ends, the script's group gets SIGTERM, and the fetch is
	// undone at once, not a build later. Setpgid: the shell leads its
	// group, as under sshd.
	r, w, pipeErr := os.Pipe()
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	watched := command("5", "FAKE_HANG=1", WatchEnv+"=1")
	watched.Stdin = r
	var buf5 bytes.Buffer
	watched.Stdout, watched.Stderr = &buf5, &buf5
	watched.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	os.Remove(filepath.Join(root, "building"))
	if err := watched.Start(); err != nil {
		t.Fatal(err)
	}
	r.Close()
	for start := time.Now(); time.Since(start) < startWait && !fileExists(filepath.Join(root, "building")); {
		time.Sleep(50 * time.Millisecond)
	}
	start := time.Now()
	w.Close()
	_ = watched.Wait()
	if code := watched.ProcessState.ExitCode(); code != 130 || time.Since(start) > 10*time.Second || !exists("releases/5/"+FailedFile) || exists("releases/5/"+FetchingFile) {
		t.Errorf("release 5 after its session ended: exit %d in %v, failed %v, fetching %v:\n%s", code, time.Since(start), exists("releases/5/"+FailedFile), exists("releases/5/"+FetchingFile), buf5.String())
	}
	if l, _ := os.Readlink(filepath.Join(base, "current")); l != "releases/4b/code" || fakeImage(root, "mariadb:11") != "5" || releaseRuns(root, filepath.Join(base, "releases", "4b"), "app", "app-prod-app") != "4b" {
		t.Errorf("after release 5's cancel: current %q, mariadb:11 %q", l, fakeImage(root, "mariadb:11"))
	}
	// Nobody reads the session: the undo wrote to the release's server
	// log, never to it.
	if o := readFile(filepath.Join(base, "releases/5", ServerLogFile)); !strings.Contains(o, LogSection) || !strings.Contains(o, "the session is gone: undoing the fetch") || strings.Contains(buf5.String(), "undoing the fetch") {
		t.Errorf("release 5's undo, its log:\n%s\nits session:\n%s", o, buf5.String())
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Pruning counts only releases that went live: a failed one between those
// kept stays, with its log, and older ones go.
func TestActivatePruneFailed(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then printf 'root=%s\\nimages=%s\\nkeep=5\\nmax_keep=5\\n' \"$FAKE_ROOT\" \"$FAKE_ROOT\"; fi\nexit 0\n")
	// flock, mv -T, a fake docker, and the real --images.
	fakeImageTools(t, bin)
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Keep: 3}
	base := filepath.Join(root, tg.Path)
	for _, id := range []string{"1", "2", "3", "4", "5", "6"} {
		write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	}
	for _, id := range []string{"2", "4"} {
		write(t, filepath.Join(base, "releases", id, FailedFile), "")
	}
	if err := os.Symlink("releases/5/code", filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", ActivateScript(tg, "6", "", Phases{Run: []string{"deploy"}}, nil))
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("release (%v):\n%s", err, out)
	}
	entries, _ := os.ReadDir(filepath.Join(base, "releases"))
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if got := strings.Join(left, " "); got != "3 4 5 6" {
		t.Errorf("releases left: %s, want 3 4 5 6", got)
	}
}

// A project's directory left with its .env and the record of images its
// removals left is a leftover too; removing it says what is forgotten.
func TestLeftoverImagesRecord(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\nprintf 'root=%s\\nimages=%s\\nkeep=5\\nmax_keep=5\\n' \"$FAKE_ROOT\" \"$FAKE_ROOT\"\n")
	if err := os.Chmod(filepath.Join(bin, "devopsy"), 0o755); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	write(t, filepath.Join(root, "app", ".env"), "")
	write(t, filepath.Join(root, "app", ImagesLeftFile), "1\tapp-prod\t1\tmariadb:devopsy-app-prod-1\tW\tconflict\n")
	tg := &Target{Name: "prod", Path: "app/prod", Project: &Project{Name: "app"}, Levels: []Level{{Name: "project", Dir: "app", Link: "project.env"}}}
	run := func(script string) string {
		t.Helper()
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v:\n%s", err, out)
		}
		return string(out)
	}
	if out := run(LeftoverScript(tg, false)); strings.TrimSpace(out) != filepath.Join(root, "app")+"\tenv" {
		t.Errorf("leftovers: %q", out)
	}
	// Without a .env, only the record of the images its removals left: said so, so --destroy
	// never warns of a .env that is not there.
	os.Remove(filepath.Join(root, "app", ".env"))
	if out := run(LeftoverScript(tg, false)); strings.TrimSpace(out) != filepath.Join(root, "app")+"\timages" {
		t.Errorf("leftovers without a .env: %q", out)
	}
	write(t, filepath.Join(root, "app", ".env"), "")
	if out := run(LeftoverScript(tg, true)); !strings.Contains(out, "devopsy: forgot the images "+filepath.Join(root, "app")+"'s removals left for a later pruning: mariadb:devopsy-app-prod-1\n") || fileExists(filepath.Join(root, "app")) {
		t.Errorf("purge:\n%s", out)
	}
	// A level holding nothing to ask about (no .env, no record: its lock
	// alone) goes without a word: a warning that its .env stays, about
	// none, misled (found by hand, 2026-10-27).
	write(t, filepath.Join(root, "app", ".lock"), "")
	if out := run(LeftoverScript(tg, false)); strings.TrimSpace(out) != "" || fileExists(filepath.Join(root, "app")) {
		t.Errorf("an empty level: %q, left: %v", out, fileExists(filepath.Join(root, "app")))
	}
	// A level in a directory this user cannot change (a project user's tree, which root made in
	// the deploy user's release root) is emptied and stays, said so, with no tool's words.
	write(t, filepath.Join(root, "app", ".env"), "")
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(root, 0o755) })
	if out := run(LeftoverScript(tg, true)); strings.Contains(out, "rmdir") || !strings.Contains(out, "emptied "+filepath.Join(root, "app")+", which stays") ||
		fileExists(filepath.Join(root, "app", ".env")) || !fileExists(filepath.Join(root, "app")) {
		t.Errorf("a purge in a directory not this user's:\n%s", out)
	}
}

// A release fetched again whose listing changed loses the bookmarks the
// new one no longer makes, and one repository written two ways counts
// as one: each name gets its own bookmark.
func TestRebookmark(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\ncase \"$*\" in \"-- config --format json\"|\"-- --profile * config --format json\") printf '%s' \"$LISTING\" ;; esac\nexit 0\n")
	fakeImageTools(t, bin)
	root := t.TempDir()
	rel := filepath.Join(root, "app", "prod", "releases", "1")
	write(t, filepath.Join(rel, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	for tag, id := range map[string]string{"ghcr.io_x_app:1": "X", "library_nginx:1": "N1", "nginx:2": "N2", "ghcr.io_y_app:1": "Y"} {
		write(t, filepath.Join(root, "images", tag), id+"\n")
	}
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeImage, Project: &Project{Name: "app"}}
	run := func(listing string) {
		t.Helper()
		// What the prelude would set: the root and the environment's
		// directory, from which the real --images finds the project's record.
		cmd := exec.Command("sh", "-c", "set -eu\nroot=$FAKE_ROOT\nexport "+images.BaseEnv+"=\"$root/app/prod\"\n"+releaseImages("", tg)+`img record "$REL"`)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root, "REL=" + rel, "LISTING=" + listing}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v:\n%s", err, out)
		}
	}
	bookmarks := func() []string {
		var bs []string
		entries, _ := os.ReadDir(filepath.Join(root, "images"))
		for _, e := range entries {
			if strings.Contains(e.Name(), ":devopsy-") {
				bs = append(bs, e.Name())
			}
		}
		return bs
	}
	run(cfgJSON("ghcr.io/x/app:1", "library/nginx:1", "nginx:2"))
	bs := bookmarks()
	if len(bs) != 3 || !slices.Contains(bs, "ghcr.io_x_app:devopsy-app-prod-1") {
		t.Fatalf("bookmarks: %v", bs)
	}
	for _, b := range bs {
		if strings.Contains(b, "nginx") && !strings.HasPrefix(strings.TrimPrefix(strings.TrimPrefix(b, "library_"), "nginx:"), "devopsy-app-prod-1-") {
			t.Errorf("%s has no suffix: library/nginx and nginx are one repository", b)
		}
	}
	run(cfgJSON("ghcr.io/y/app:1"))
	if bs := bookmarks(); len(bs) != 1 || bs[0] != "ghcr.io_y_app:devopsy-app-prod-1" {
		t.Errorf("bookmarks after the listing changed: %v", bs)
	}
}

// image_lock's wait given up is a lock-gave-up note with its holders, before its error; one a
// signal ended none, returning 130.
func TestImageLockGaveUpNote(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for s, want := range map[string]string{
		"1":   "gave up images another release\n--say error the server's images are still held by another release after 10 minutes\nrc 75\n",
		"130": "rc 130\n",
	} {
		c := exec.Command("sh", "-c", "set -u\nroot=$R\nimages_dir=$R\nact_gave_up() { echo \"gave up $*\"; }\ndevopsy() { [ \"$2\" = info ] || echo \"$*\"; }\nflock() { [ \"$1\" != -n ] || return 1; return "+s+"; }\n"+
			releaseImages("shop", &Target{Name: "prod", Path: "shop/prod", Project: &Project{Name: "shop"}})+"image_lock shared fetching && echo took || echo \"rc $?\"\n")
		c.Env = []string{"PATH=/usr/bin:/bin", "R=" + root}
		if out, _ := c.CombinedOutput(); string(out) != want {
			t.Errorf("flock exiting %s:\n%s", s, out)
		}
	}
}

// The image lock is a user's own release root's ($root), and across the users of the server's
// Docker (the deploy user, its project users) each direction is kept apart its own way:
//
//   - a project user's fetch from the deploy user's removals by the door's claim, which holds
//     the deploy user's lock shared (claimLock, as here: the lock and a holder's line,
//     remote.HolderLine) from the image's landing to the claim's hold, which every removal
//     counts: the deploy user's removal waits for it, naming the project claiming;
//   - the deploy user's fetch, and another project's, from a project user's removals by the
//     door, which removes only that project's own holds and build names, never a name by
//     digest (TestDecideImagePruneAndOthersDoNothing): a project user's lock is its own root's,
//     and it never holds the deploy user's, whose exclusive holder would hold every removal on
//     the server.
func TestImageLockAcrossUsers(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock")
	}
	bin := t.TempDir()
	for _, f := range []string{"docker", "devopsy"} {
		write(t, filepath.Join(bin, f), "#!/bin/sh\nexit 0\n")
		if err := os.Chmod(filepath.Join(bin, f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	deploy, shop, blog := t.TempDir(), t.TempDir(), t.TempDir()
	target := func(project string) *Target {
		return &Target{Name: "prod", Path: project + "/prod", Project: &Project{Name: project}}
	}
	remove := func(root, project string) string {
		t.Helper()
		c := exec.Command("sh", "-c", "set -u\nroot=$R\nimages_dir=$R\n"+releaseImages(project, target(project))+`if image_lock exclusive removing now; then echo took; else echo "busy $?: $il_busy"; fi
`)
		c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "R=" + root}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return string(out)
	}

	// The claim, as the door's claimLock holds the deploy user's images.
	lock, err := os.OpenFile(filepath.Join(deploy, ImagesLock), os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	holder := filepath.Join(deploy, ImagesHolders, strconv.Itoa(os.Getpid()))
	write(t, holder, HolderLine(time.Now(), "shop", "claiming"))
	if out := remove(deploy, "app"); !strings.Contains(out, "busy 75: the server's images are in use by shop (claiming, ") {
		t.Errorf("the deploy user's removal took the images while a project's claim held them:\n%s", out)
	}
	os.Remove(holder)
	lock.Close()

	// A project user's, under a release root it cannot write (the deploy user's, with
	// releases: root set): its lock in its home (images_dir), never the root.
	closed, home := t.TempDir(), t.TempDir()
	if err := os.Chmod(closed, 0o555); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("sh", "-c", "set -eu\nroot=$R\nimages_dir=$I\n"+releaseImages("shop", target("shop"))+"image_lock shared fetching\nimage_unlock\necho took\n")
	c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "R=" + closed, "I=" + home}
	if out, err := c.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "took" || !fileExists(filepath.Join(home, ImagesLock)) {
		t.Errorf("a project user's lock under a root it cannot write (%v):\n%s", err, out)
	}
	// The deploy user's lock is its own alone, one made open before closed by a take, and so
	// are its holders: flock takes a read-only descriptor, and another user's exclusive holder
	// would hold every removal on the server.
	if out := remove(deploy, "app"); !strings.Contains(out, "took") {
		t.Fatalf("the deploy user's removal, its images free:\n%s", out)
	}
	for path, want := range map[string]os.FileMode{
		filepath.Join(deploy, ImagesLock):    0o600,
		filepath.Join(deploy, ImagesHolders): 0o700,
	} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v (%v), want %v", filepath.Base(path), fi.Mode(), err, want)
		}
	}

	// A project user's fetch, in its own root.
	for _, c := range []struct {
		what                   string
		fetchRoot, fetchName   string
		removeRoot, removeName string
	}{
		{"the deploy user's fetch, a project user's removal", deploy, "app", shop, "shop"},
		{"a project user's fetch, another's removal", shop, "shop", blog, "blog"},
	} {
		dir := t.TempDir()
		ready, goOn := filepath.Join(dir, "ready"), filepath.Join(dir, "go")
		fetch := exec.Command("sh", "-c", "set -eu\nroot=$R\nimages_dir=$R\n"+releaseImages(c.fetchName, target(c.fetchName))+`image_lock shared fetching
: >"$READY"
`+testfile.Waits+`waitFor "$GO"
`)
		fetch.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "R=" + c.fetchRoot, "READY=" + ready, "GO=" + goOn}
		if err := fetch.Start(); err != nil {
			t.Fatal(err)
		}
		for start := time.Now(); !fileExists(ready); time.Sleep(50 * time.Millisecond) {
			if time.Since(start) > startWait {
				_ = fetch.Process.Kill()
				t.Fatalf("%s: the fetch never took the image lock", c.what)
			}
		}
		out := remove(c.removeRoot, c.removeName)
		write(t, goOn, "")
		if err := fetch.Wait(); err != nil {
			t.Errorf("%s: the fetch: %v", c.what, err)
		}
		if strings.TrimSpace(out) != "took" {
			t.Errorf("%s: a project user's lock reached another root's:\n%s", c.what, out)
		}
	}
}

// A project user's docker is the door's client, devopsy itself (image_lock finds it by its file),
// and what it prints when Docker is not answering is Docker's own words, passed through the door
// unproven: the removal's take of the image lock says its own error ("Docker is not answering"),
// as for a deploy user, and only a refusal the door proved is the door's ("the door refused").
func TestImageLockDockerDownBehindTheDoor(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock")
	}
	bin, root := t.TempDir(), t.TempDir()
	said := filepath.Join(t.TempDir(), "said")
	// One file as both: a project user's docker is devopsy's binary, links resolved.
	write(t, filepath.Join(bin, "client"), "#!/bin/sh\ncase ${0##*/} in\n"+
		"docker) echo 'Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?' >&2; exit 1 ;;\n"+
		"*) printf '%s\\n' \"$*\" >>"+Quote(said)+" ;;\nesac\n")
	if err := os.Chmod(filepath.Join(bin, "client"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"docker", "devopsy"} {
		if err := os.Symlink(filepath.Join(bin, "client"), filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	target := &Target{Name: "prod", Path: "shop/prod", Project: &Project{Name: "shop"}}
	for _, now := range []string{"", " now"} {
		c := exec.Command("sh", "-c", "set -u\nroot=$R\nimages_dir=$R\ndv_proof=\n"+releaseImages("shop", target)+
			`if image_lock exclusive removing`+now+`; then echo took; else echo "busy $?: $il_busy"; fi
`)
		c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "R=" + root}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if strings.Contains(string(out), "the door refused") {
			t.Errorf("image_lock exclusive removing%s took Docker's words through the door for the door's refusal:\n%s", now, out)
		}
		if now == "" && !strings.Contains(readFile(said), "--say error Docker is not answering") {
			t.Errorf("image_lock exclusive removing said no error of its own with Docker down behind the door:\n%s\nsaid:\n%s", out, readFile(said))
		}
	}
}

// The upload takes the release lock: --destroy removes $base meanwhile.
// Every release links inherit.env, so
// --inherit reaches one released before the parent had inherit:. A sync's
// variables stop at its end.
func TestScriptsLockAndLinks(t *testing.T) {
	t.Parallel()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeImage, Project: &Project{Name: "app"}}
	if s := UploadScript(tg, activity.KindRelease, false); !strings.Contains(s, `exec 9>"$base/.lock"`) {
		t.Errorf("upload without the lock:\n%s", s)
	}
	// The upgrade hint names an alias whatever its source: --upgrade
	// needs only a server.
	if s := basePrelude(&Target{Name: "prod", Alias: "vm1-reg", Address: "vm1:prod", Host: "vm1"}, ""); !strings.Contains(s, "devopsy @vm1-reg --upgrade") {
		t.Errorf("upgrade hint without the alias:\n%s", s)
	}
	// Hints in scripts name the alias as typed.
	aliased := &Target{Name: "prod", Alias: "vm1-traefik", Source: "~/traefik", Address: "vm1:prod", Path: "traefik/prod"}
	if s := HolderScript(aliased, "x", &SyncOptions{}, activity.KindSync); !strings.Contains(s, "devopsy @vm1-traefik --release") {
		t.Errorf("hint without the alias:\n%s", s)
	}
	// A release is pending until its switch, and cut uploads go.
	if s := UploadScript(tg, activity.KindRelease, false); !strings.Contains(s, `: >"$rel.tmp/`+PendingFile+`"`) || !strings.Contains(s, `rm -rf "$base"/releases/*.tmp`) || !strings.Contains(s, `for st in .env.tmp inherit.env.tmp; do rm -f "$base/shared/$st"; done`) {
		t.Errorf("upload without its pending marker or the stale uploads' cleanup:\n%s", s)
	}
	act := ActivateScript(tg, "1", "app-prod", Phases{Run: []string{"deploy"}}, &SyncOptions{From: "devopsy@one:prod"})
	if !strings.Contains(act, `ln -sfn "../../../../shared/`+InheritFile+`" "$code/.devopsy/`+InheritFile+`"`) {
		t.Errorf("inherit.env not always linked")
	}
	if !strings.Contains(act, "unset "+SyncFromTargetEnv) {
		t.Errorf("the sync's variables reach the run step")
	}
}

// A release lock taken while the shutdown's gate is closed is let go, the gate waited for
// through the server's devopsy (ShutdownGateFlag), and taken again: nothing begins between a
// shutdown and the start after it. A wait that gives up ends the script with its exit, before
// anything changed.
func TestReleaseLockWaitsForTheShutdownsGate(t *testing.T) {
	t.Parallel()
	bin, root, host := t.TempDir(), t.TempDir(), t.TempDir()
	base := filepath.Join(root, "app", "prod")
	gate := filepath.Join(host, setup.ShutdownGate)
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\necho flock >> \"$ROOT/calls\"\n")
	// The gate's wait opens it, as the start's end does, or gives up.
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\ncase $1 in "+ShutdownGateFlag+") echo \"gate $2\" >> \"$ROOT/calls\"; [ -e \"$ROOT/give-up\" ] && exit 75; rm -f \"$GATE\" ;; esac\n")
	for _, f := range []string{"flock", "devopsy"} {
		if err := os.Chmod(filepath.Join(bin, f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	me, err := exec.Command("id", "-un").Output()
	if err != nil {
		t.Fatal(err)
	}
	// The gate, or the hold beside it of the user the script runs as (the start's, while it
	// starts that user's projects), the wait told that user.
	user := strings.TrimSpace(string(me))
	own := gate + "." + user
	run := func(closed string) (string, int) {
		os.Remove(filepath.Join(root, "calls"))
		write(t, closed, "")
		cmd := exec.Command("sh", "-c", "set -eu\nbase=\"$BASE\"\n"+releaseLock(false, true)+"echo locked\n")
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "ROOT=" + root, "BASE=" + base, "GATE=" + closed, HostRootEnv + "=" + host}
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}
	for _, closed := range []string{gate, own} {
		if out, code := run(closed); code != 0 || !strings.Contains(out, "locked") || readFile(filepath.Join(root, "calls")) != "flock\ngate "+user+"\nflock\n" {
			t.Errorf("%s closed (%d), calls %q, want the lock let go, the gate waited for and the lock taken again:\n%s", closed, code, readFile(filepath.Join(root, "calls")), out)
		}
	}
	// Another user's hold is not this script's.
	os.Remove(filepath.Join(root, "calls"))
	write(t, gate+".devopsy-other", "")
	if out, code := run(filepath.Join(root, "none")); code != 0 || readFile(filepath.Join(root, "calls")) != "flock\n" {
		t.Errorf("another user's hold closed (%d), calls %q, want the lock taken at once:\n%s", code, readFile(filepath.Join(root, "calls")), out)
	}
	os.Remove(gate + ".devopsy-other")
	write(t, filepath.Join(root, "give-up"), "")
	if out, code := run(gate); code != LockGaveUpExit || strings.Contains(out, "locked") {
		t.Errorf("a gate's wait given up (%d), want exit %d before anything:\n%s", code, LockGaveUpExit, out)
	}
}

// A .lock removed while its lock was awaited (--destroy, a failed first
// release removing $base) is opened again: a lock on the removed file
// keeps nothing out. Without create, a $base gone fails.
func TestReleaseLockReopens(t *testing.T) {
	t.Parallel()
	bin, root := t.TempDir(), t.TempDir()
	base := filepath.Join(root, "app", "prod")
	// The first flock "waits" while the file goes; later ones lock.
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\necho flock >> \"$ROOT/calls\"\n[ -e \"$ROOT/once\" ] || { : > \"$ROOT/once\"; rm -rf \"$BASE\"; mkdir -p \"$BASE\"; }\nexit 0\n")
	// The scripts say things through the server's devopsy.
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\n")
	for _, f := range []string{"flock", "devopsy"} {
		if err := os.Chmod(filepath.Join(bin, f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run := func(create bool) (string, error) {
		cmd := exec.Command("sh", "-c", "set -eu\nbase=\"$BASE\"\n"+releaseLock(false, create)+"echo locked\n")
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "ROOT=" + root, "BASE=" + base}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	// Twice where /dev/fd names the open file (Linux, the servers); once
	// on macOS, which cannot tell and never loops.
	want := 2
	if runtime.GOOS == "darwin" {
		want = 1
	}
	if out, err := run(true); err != nil || !strings.Contains(out, "locked") || strings.Count(readFile(filepath.Join(root, "calls")), "flock") != want {
		t.Errorf("reopen (%v), calls %q:\n%s", err, readFile(filepath.Join(root, "calls")), out)
	}
	os.RemoveAll(base)
	if out, err := run(false); err == nil || !strings.Contains(out, "is gone") {
		t.Errorf("gone (%v):\n%s", err, out)
	}

	// removeBase moves $base aside before rm -rf runs, so a release
	// arriving while rm -rf is under way creates and locks a fresh $base
	// instead of putting files inside the directory rm -rf is emptying.
	write(t, filepath.Join(base, "old"), "1")
	concurrent := "set -eu\nbase=\"$BASE\"\n" + releaseLock(false, true) + ": >\"$base/new\"\n"
	write(t, filepath.Join(bin, "rm"), "#!/bin/sh\nsh -c "+Quote(concurrent)+"\nexec /bin/rm \"$@\"\n")
	if err := os.Chmod(filepath.Join(bin, "rm"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", "set -eu\nbase=\"$BASE\"\n"+removeBase+"\n")
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "ROOT=" + root, "BASE=" + base}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("removeBase (%v):\n%s", err, out)
	}
	if fileExists(filepath.Join(base, "old")) || !fileExists(filepath.Join(base, "new")) {
		t.Errorf("after removeBase: old=%v, new=%v", fileExists(filepath.Join(base, "old")), fileExists(filepath.Join(base, "new")))
	}

	// What rm -rf could not remove goes back to $base, so running it
	// again finds it, unless a new $base exists already.
	moved := func() []string { m, _ := filepath.Glob(base + ".rm.*"); return m }
	for _, concurrently := range []bool{false, true} {
		os.RemoveAll(base)
		for _, m := range moved() {
			os.RemoveAll(m)
		}
		write(t, filepath.Join(base, "old"), "1")
		fake := "#!/bin/sh\nexit 1\n"
		if concurrently {
			fake = "#!/bin/sh\nsh -c " + Quote(concurrent) + "\nexit 1\n"
		}
		write(t, filepath.Join(bin, "rm"), fake)
		cmd := exec.Command("sh", "-c", "set -eu\nbase=\"$BASE\"\n"+removeBase+"\n")
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "ROOT=" + root, "BASE=" + base}
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Errorf("removeBase with rm failing (concurrently %v) succeeded:\n%s", concurrently, out)
		}
		if concurrently {
			if !fileExists(filepath.Join(base, "new")) || fileExists(filepath.Join(base, "old")) || len(moved()) != 1 {
				t.Errorf("rm failing beside a new $base: new %v, old %v, aside %v", fileExists(filepath.Join(base, "new")), fileExists(filepath.Join(base, "old")), moved())
			}
		} else if !fileExists(filepath.Join(base, "old")) || len(moved()) != 0 {
			t.Errorf("rm failing: old back %v, aside %v", fileExists(filepath.Join(base, "old")), moved())
		}
	}
}

// followOutput itself keeps its caller alive whatever happens to the session, for every caller:
// with the session's stderr a pipe no one reads (a session gone) and no token, so its marker is
// the shell's own write, the shell goes on to what follows it, exit 0, rather than dying of
// SIGPIPE. GNU's tail only: without it followOutput does nothing.
func TestFollowOutputSurvivesADeadSession(t *testing.T) {
	t.Parallel()
	if exec.Command("/bin/sh", "-c", "PATH=/usr/bin:/bin tail --version").Run() != nil {
		t.Skip("needs GNU tail")
	}
	out := filepath.Join(t.TempDir(), ServerLogFile)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	cmd := exec.Command("sh", "-c", "set -eu\n"+ProofVar+"=\n"+followOutput(Quote(filepath.Dir(out)), ServerLogFile)+"echo went on\n")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.Stdout, cmd.Stderr = w, w
	err = cmd.Run()
	w.Close()
	if err != nil || !strings.Contains(readFile(out), "went on\n") {
		t.Errorf("followOutput into a session gone (%v), its log:\n%s", err, readFile(out))
	}
}

// From the switch on, a release finishes or goes back whatever happens
// to its session (followOutput): one gone without a signal mid-run kills
// only the tails, and the run step ends well; so does one that gets
// Ctrl-C, which nothing there takes (script in a session of its own);
// the session gets the last lines however late its tail. GNU's tail only:
// as before without it.
func TestAfterSwitchSurvives(t *testing.T) {
	t.Parallel()
	// The script's PATH, not the test's: a GNU tail from Homebrew is not
	// the one it finds.
	if exec.Command("/bin/sh", "-c", "PATH=/usr/bin:/bin tail --version").Run() != nil {
		t.Skip("needs GNU tail (--pid)")
	}
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
`+testfile.Waits+`if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
case "$*" in
  "-- config --format json"|"-- --profile * config --format json") printf '%s' '`+cfgJSON("app-prod-app")+`' ;;
  "-- build --pull") id=$(pwd -P); id=${id%/code}; `+fakeFetchTag+`echo "${id##*/}" >"$FAKE_ROOT/images/${t:-app-prod-app}" ;;
  deploy)
    if [ -n "${FAKE_WAIT:-}" ]; then
      touch "$FAKE_ROOT/running"
      waitFor "$FAKE_ROOT/go"
    fi
    [ -z "${FAKE_FAIL:-}" ] || exit 1
    [ -z "${FAKE_LATE:-}" ] || { echo "deployed late"; exit 0; }
    echo "deployed $(pwd -P)"; echo "deploy progress" >&2 ;;
  "--release-steps restart run") echo restarted >>"$FAKE_ROOT/calls" ;;
esac
exit 0
`)
	// FAKE_LATE: GNU's tail started only once what it watches (--pid, else the shell) is
	// ending, as far behind as a loaded server can leave it (at most 10 s).
	lateTail := `#!/bin/sh
if [ -n "${FAKE_LATE:-}" ] && [ "$1" != --version ]; then
  w=$PPID
  for a; do case $a in --pid=*) w=${a#--pid=} ;; esac; done
  n=0
  while st=$(sed -n 's/^State:[[:space:]]*//p' /proc/$w/status 2>/dev/null) && [ -n "$st" ] && [ "${st%% *}" != Z ] && [ $n -lt 100 ]; do sleep 0.1; n=$((n + 1)); done
fi
exec /usr/bin/tail "$@"
`
	if err := testfile.Write(filepath.Join(bin, "tail"), []byte(lateTail), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeImageTools(t, bin)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild}
	base := filepath.Join(root, tg.Path)
	command := func(id string, env ...string) *exec.Cmd {
		write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		cmd := exec.Command("sh", "-c", ActivateScript(tg, id, "app-prod", Phases{Run: []string{"deploy"}}, nil))
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}, env...)
		return cmd
	}
	current := func() string { l, _ := os.Readlink(filepath.Join(base, "current")); return l }
	out, err := command("1").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "deployed") || !strings.Contains(string(out), "deploy progress") {
		t.Fatalf("release 1 (%v), its output through the tails:\n%s", err, out)
	}

	// running starts cmd, waits for its run step, does what it is given
	// and lets the step go on.
	running := func(cmd *exec.Cmd, during func()) {
		t.Helper()
		os.Remove(filepath.Join(root, "running"))
		os.Remove(filepath.Join(root, "go"))
		for i := 0; i < 200 && !fileExists(filepath.Join(root, "running")); i++ {
			time.Sleep(50 * time.Millisecond)
		}
		during()
		write(t, filepath.Join(root, "go"), "")
		_ = cmd.Wait()
	}

	// Release 2's session goes mid-run, no signal.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// With the watcher (WatchEnv, its stdin ending with the session): past
	// the switch it is disarmed, so the drop cancels nothing.
	in, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	dropped := command("2", "FAKE_WAIT=1", WatchEnv+"=1")
	dropped.Stdin = in
	dropped.Stdout, dropped.Stderr = w, w
	dropped.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := dropped.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	in.Close()
	running(dropped, func() { r.Close(); inW.Close() })
	if code := dropped.ProcessState.ExitCode(); code != 0 || current() != "releases/2/code" || fileExists(filepath.Join(base, "releases/2", FailedFile)) {
		t.Errorf("release 2 after its session went: exit %d, current %q", code, current())
	}
	if o := readFile(filepath.Join(base, "releases/2", ServerLogFile)); !strings.Contains(o, "deployed") {
		t.Errorf("release 2's output file: %q", o)
	}

	// Release 3 gets Ctrl-C mid-run: SIGINT to the session's group, which
	// past the switch the run step ignores, going on to its end.
	var buf bytes.Buffer
	interrupted := command("3", "FAKE_WAIT=1")
	interrupted.Stdout, interrupted.Stderr = &buf, &buf
	interrupted.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	os.Remove(filepath.Join(root, "calls"))
	if err := interrupted.Start(); err != nil {
		t.Fatal(err)
	}
	running(interrupted, func() {
		if err := syscall.Kill(-interrupted.Process.Pid, syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
	})
	if interrupted.ProcessState.ExitCode() != 0 || current() != "releases/3/code" || fileExists(filepath.Join(base, "releases/3", FailedFile)) || fileExists(filepath.Join(root, "calls")) || !strings.Contains(readFile(filepath.Join(base, "releases/3", ServerLogFile)), "deployed") {
		t.Errorf("release 3 after Ctrl-C: exit %d, current %q, calls %q:\n%s", interrupted.ProcessState.ExitCode(), current(), readFile(filepath.Join(root, "calls")), buf.String())
	}

	// --log after the drop: no log saved, the output file instead, each file after its size
	// (LogFiles: the server's whole, no snapshot's, no tokens kept by a script with none, no
	// session's log).
	logCmd := exec.Command("sh", "-c", LogReadScript(tg, "2"))
	logCmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}
	serverLog := readFile(filepath.Join(base, "releases/2", ServerLogFile))
	if out, err := logCmd.Output(); err != nil || string(out) != strconv.Itoa(len(serverLog))+"\n"+serverLog+"0\n0\n0\n" || !strings.Contains(serverLog, "deployed") {
		t.Errorf("--log of release 2 (%v):\n%s", err, out)
	}

	// On a terminal (a pty, as on -t), the last lines reach it: the pty
	// hangs up as the shell exits, so the shell waits for the tail.
	pty := command("4", "FAKE_FAIL=1")
	pty.Args = []string{"script", "-qec", "sh -c " + Quote(pty.Args[2]), "/dev/null"}
	pty.Path, _ = exec.LookPath("script")
	if pty.Path == "" {
		t.Skip("needs script")
	}
	if out, _ := pty.CombinedOutput(); !strings.Contains(string(out), "restarting 3 with its own run step") {
		t.Errorf("release 4 on a pty, its last line lost:\n%s", out)
	}

	// A rollback to 2 appends to 2's output, after its own.
	rollback := exec.Command("sh", "-c", RollbackScript(tg, "app-prod"))
	rollback.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}
	rbOut, err := rollback.CombinedOutput()
	if err != nil {
		t.Fatalf("rollback (%v):\n%s", err, rbOut)
	}
	if o := readFile(filepath.Join(base, "releases/2", ServerLogFile)); strings.Count(o, LogSection) != 2 || !strings.Contains(o, "deployed") {
		t.Errorf("release 2's output after a rollback to it:\n%s\nthe rollback's session:\n%s", o, rbOut)
	}

	// A tail that starts only as the shell ends (a loaded server) still copies the last lines:
	// it ends once it has copied everything, never at a fixed time after the shell.
	if out, err := command("5", "FAKE_LATE=1").CombinedOutput(); err != nil || !strings.Contains(string(out), "deployed late") {
		t.Errorf("release 5 with its tail late (%v), its last line lost:\n%s", err, out)
	}
}

// A failed first release is marked failed and leaves the other releases
// (one uploaded meanwhile waits for the lock); an activation whose
// release or environment went while it waited fails, and never makes
// $base again.
func TestActivateGoneAndNeighbours(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
case "$*" in
  fail) exit 3 ;;
  "-- config --format json"|"-- --profile * config --format json") printf '%s' '`+cfgJSON("app-prod-app")+`' ;;
esac
exit 0
`)
	fakeImageTools(t, bin)
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild}
	base := filepath.Join(root, tg.Path)
	run := func(id string) (string, error) {
		cmd := exec.Command("sh", "-c", ActivateScript(tg, id, "app-prod", Phases{Prepare: [][]string{{"fail"}}, Run: []string{"deploy"}}, nil))
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for _, id := range []string{"1", "2"} {
		write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	}
	if out, err := run("1"); err == nil || !fileExists(filepath.Join(base, "releases", "2", CodeDir)) || !fileExists(filepath.Join(base, "releases", "1", FailedFile)) {
		t.Errorf("first release failing beside another (%v):\n%s", err, out)
	}
	os.RemoveAll(base)
	if out, err := run("3"); err == nil || !strings.Contains(out, "is gone") || fileExists(base) {
		t.Errorf("activation of a gone environment (%v), base made again %v:\n%s", err, fileExists(base), out)
	}
	write(t, filepath.Join(base, "releases", "4", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	if out, err := run("5"); err == nil || !strings.Contains(out, "release 5 is gone") {
		t.Errorf("activation of a gone release (%v):\n%s", err, out)
	}
}

// --status's last sync is the child's own record of its last completed
// sync (SyncedFile), never the operator's session logs, which a session
// lost before it saved them lacks: a copy line there does not count. Its
// parent and where it was come with it, and the release's own address and
// its parent's, which --server-info nests a child by.
func TestStatusLastSync(t *testing.T) {
	t.Parallel()
	bin, root := t.TempDir(), t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then printf 'root=%s\\nimages=%s\\nkeep=5\\nmax_keep=5\\n' \"$FAKE_ROOT\" \"$FAKE_ROOT\"; fi\nexit 0\n")
	if err := os.Chmod(filepath.Join(bin, "devopsy"), 0o755); err != nil {
		t.Fatal(err)
	}
	tg := &Target{Name: "dev", Path: "app/dev"}
	base := filepath.Join(root, tg.Path)
	write(t, filepath.Join(base, "releases", "1", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	if err := os.Symlink("releases/1/code", filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(base, "releases", "1", LogFile), "2026-10-03 10:00:05 "+SyncCopied+"prod\n")
	status := func() string {
		cmd := exec.Command("sh", "-c", StatusScript(tg))
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("status (%v):\n%s", err, out)
		}
		return string(out)
	}
	if out := status(); !strings.Contains(out, "synced\t\n") {
		t.Errorf("no record, a log's copy line:\n%s", out)
	}
	write(t, filepath.Join(base, SyncedFile), "2026-10-02 10:00:03\tvm1:prod\tsame\n")
	if out := status(); !strings.Contains(out, "synced\t2026-10-02 10:00:03\n") || !strings.Contains(out, "synced-from\tvm1:prod\tsame\n") {
		t.Errorf("last sync:\n%s", out)
	}
	// The current release's address and its parent's, as its devopsy-target.env says them,
	// for --server-info's tree.
	write(t, filepath.Join(base, "releases", "1", TargetEnvFile), "# Written by devopsy\nDEVOPSY_TARGET='vm1:dev'\nDEVOPSY_PARENT='prod'\nDEVOPSY_PARENT_TARGET='vm1:prod'\nAPP_DEVOPSY_TARGET='x'\n")
	if out := status(); !strings.Contains(out, "\ntarget\tvm1:dev\nparent\tvm1:prod\n") {
		t.Errorf("the release's address and its parent's:\n%s", out)
	}
}

// A step's text is printed as it is: a $VAR, a quote or a $(...) in it
// is neither expanded nor run by the line that says it runs, and the step
// itself gets its arguments as written.
func TestStepTextQuoted(t *testing.T) {
	t.Parallel()
	bin, root := t.TempDir(), t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
case "$1" in deploy|prep) printf '%s|' "$@" >>"$FAKE_ROOT/args"; echo >>"$FAKE_ROOT/args" ;; esac
exit 0
`)
	fakeImageTools(t, bin)
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeImage}
	base := filepath.Join(root, tg.Path)
	write(t, filepath.Join(base, "releases", "1", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	pwned := filepath.Join(root, "pwned")
	odd := []string{"--tag=$TAG", `say "hi`, "$(touch " + pwned + ")"}
	script := ActivateScript(tg, "1", "app-prod", Phases{Prepare: [][]string{append([]string{"prep"}, odd...)}, Run: append([]string{"deploy"}, odd...)}, nil)
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}
	out, err := cmd.CombinedOutput()
	if err != nil || fileExists(pwned) || !strings.Contains(string(out), "devopsy: running 'devopsy deploy --tag=$TAG say \"hi $(touch ") {
		t.Fatalf("odd step text (%v), pwned %v:\n%s", err, fileExists(pwned), out)
	}
	want := "prep|--tag=$TAG|say \"hi|$(touch " + pwned + ")|\ndeploy|--tag=$TAG|say \"hi|$(touch " + pwned + ")|\n"
	if got := readFile(filepath.Join(root, "args")); got != want {
		t.Errorf("steps' arguments:\n%q\nwant\n%q", got, want)
	}
	if l, _ := os.Readlink(filepath.Join(base, "current")); l != "releases/1/code" {
		t.Errorf("current %q", l)
	}
}

// A sync's files with its lock held are a sync running, not leftovers:
// nothing refuses for them.
func TestIncompleteCheckBusy(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("needs flock")
	}
	base := t.TempDir()
	check := func() string {
		out, _ := exec.Command("sh", "-c", "base="+Quote(base)+"\n"+IncompleteCheck).CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	write(t, filepath.Join(base, ".lock"), "")
	write(t, filepath.Join(base, SyncStartedFile), "")
	if got := check(); got != "incomplete" {
		t.Errorf("leftovers: %q", got)
	}
	holder := exec.Command("flock", filepath.Join(base, ".lock"), "sleep", "5")
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Process.Kill(); _ = holder.Wait() }()
	time.Sleep(300 * time.Millisecond)
	if got := check(); got != "" {
		t.Errorf("a sync running: %q", got)
	}
	write(t, filepath.Join(base, SyncIncompleteFile), "x\n")
	if got := check(); got != "incomplete\tx" {
		t.Errorf("marked: %q", got)
	}
}

// --status's sync lines: "syncing" while a sync's holder holds the
// child's lock (its holding file there), never for a holder killed
// outright once the lock is free; "source" while a sync from it (or an
// export) holds its sync lock. --releases marks the current release.
func TestSyncStatusLines(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("needs flock")
	}
	base := t.TempDir()
	status := func() string {
		out, _ := exec.Command("sh", "-c", "base="+Quote(base)+"\n"+strings.ReplaceAll(partialStatus, "%%", "%")).CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	hold := func(lock string) func() {
		t.Helper()
		write(t, filepath.Join(base, lock), "")
		// One process holds it: killed, the lock goes.
		h := exec.Command("sh", "-c", `exec 9>"$1"; flock 9; exec sleep 5`, "sh", filepath.Join(base, lock))
		if err := h.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond)
		return func() { _ = h.Process.Kill(); _ = h.Wait() }
	}
	write(t, filepath.Join(base, SyncHoldingFile), "")
	if got := status(); got != "" {
		t.Errorf("a holder's file, the lock free: %q", got)
	}
	release := hold(".lock")
	if got := status(); got != "syncing" {
		t.Errorf("a holder holding the lock: %q", got)
	}
	release()
	release = hold(SyncLockFile)
	if got := status(); got != "source" {
		t.Errorf("a push holding the sync lock: %q", got)
	}
	release()
	rs := ParseReleases("20261020000000\tcurrent\tsyncing\t\t{}\n")
	if len(rs) != 1 || !rs[0].Syncing || rs[0].State() != "SYNCING" {
		t.Errorf("a syncing release: %+v %q", rs, rs[0].State())
	}
}

// A watcher killed outright (SIGKILL, the OOM killer) never takes the
// .next it was asked to: the script waits past every quiet time, then
// takes the session for gone itself, and goes the cancel way, rather
// than waiting for good with its locks held, the operation's end its own
// (ws_own: act_end writes it).
func TestWaitBeatWithoutWatcher(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	script := "set -eu\nws_armed=" + Quote(filepath.Join(dir, ".devopsy-watch.1")) + "\n: >\"$ws_armed\"\n" +
		waitBeat(`{ echo "gone own=${ws_own:-}"; exit 3; }`) + "echo went on\n"
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), HeartbeatEnv+"=1")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(40 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("still waiting for a watcher that is gone:\n%s", out.String())
	}
	if code := cmd.ProcessState.ExitCode(); code != 3 || !strings.Contains(out.String(), "gone own=1\n") || strings.Contains(out.String(), "went on") || !fileExists(filepath.Join(dir, ".devopsy-watch.1.fired")) {
		t.Errorf("without a watcher (%d), fired %v:\n%s", code, fileExists(filepath.Join(dir, ".devopsy-watch.1.fired")), out.String())
	}
}

// An import's mark refuses what runs on its data with its own words and
// ways out (the service, --import again, --resolved; --sync only on a
// child), never only --sync, which a target without a parent cannot do:
// a release before its upload (no tar asked for, no release left), an
// activation, a push from it; an import of another service, or any import
// over a sync's mark, before devopsy reads stdin. A release that syncs
// goes on: the sync is a way out.
func TestImportMarkRefusals(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\n"+sayCase()+"if [ \"$1\" = --release-settings ]; then printf 'root=%s\\nimages=%s\\nkeep=5\\nmax_keep=5\\n' \"$FAKE_ROOT\" \"$FAKE_ROOT\"; exit; fi\necho \"ran: $* (accepted: ${"+ImagesAcceptEnv+":-})\"\n")
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n")
	for _, f := range []string{"devopsy", "flock"} {
		if err := os.Chmod(filepath.Join(bin, f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	tg := &Target{Name: "prod", Address: "vm1:prod", Host: "vm1", Path: "app/prod"}
	base := filepath.Join(root, tg.Path)
	write(t, filepath.Join(base, "releases", "1", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	if err := os.Symlink("releases/1/"+CodeDir, filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(base, SyncIncompleteFile)
	run := func(script, stdin string) (string, error) {
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	importMark := IncompleteLine("2026-10-22 10:00:00", "db", IncompleteImport, "it failed or was cut after its first write: its data may be partial", "")
	write(t, mark, importMark)
	// Its ways out as a local error's: numbered, under "to fix it".
	wantImport := []string{"the import of db into @vm1:prod did not complete",
		"devopsy: | to fix it, do one of these:\ndevopsy: | 1. import it again, a complete file on its stdin:\ndevopsy: |    $ devopsy @vm1:prod --import db\ndevopsy: | 2. go on with the data as it is",
		"devopsy: |    $ devopsy @vm1:prod --import db --resolved"}
	for name, script := range map[string]string{
		"upload":   UploadScript(tg, activity.KindRelease, false),
		"activate": ActivateScript(tg, "1", "app-prod", Phases{Run: []string{"deploy"}}, nil),
		"push":     PushScript(tg, "app-prod", nil),
	} {
		out, err := run(script, "")
		if err == nil || strings.Contains(out, "--sync") || strings.Contains(out, LockedMarker) || strings.Contains(out, "ran: --sync-push") {
			t.Errorf("%s over an import's mark (%v):\n%s", name, err, out)
		}
		for _, w := range wantImport {
			if !strings.Contains(out, w) {
				t.Errorf("%s over an import's mark, missing %q:\n%s", name, w, out)
			}
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(base, "releases")); len(entries) != 1 {
		t.Errorf("a refused upload left a release: %v", entries)
	}
	// On a child, a sync is a way out too; a release that syncs goes on to
	// its upload.
	child := &Target{Name: "prod", Address: "vm1:prod", Host: "vm1", Path: "app/prod", Parent: "live"}
	if out, _ := run(UploadScript(child, activity.KindRelease, false), ""); !strings.Contains(out, "devopsy: | 2. sync it from its parent:\ndevopsy: |    $ devopsy @vm1:prod --sync") {
		t.Errorf("a child's upload:\n%s", out)
	}
	if out, _ := run(UploadScript(tg, activity.KindRelease, true), ""); !strings.Contains(out, LockedMarker) {
		t.Errorf("an upload that syncs:\n%s", out)
	}
	// Imports: only db's own, before stdin is read.
	if out, err := run(ImportScript(tg, "app-prod", "files", "END", ""), "data"); err == nil || strings.Contains(out, "ran: --import") || !strings.Contains(out, "the import of db into @vm1:prod did not complete, and only db can be imported until one does: nothing imported") || !strings.Contains(out, "--import db --resolved") {
		t.Errorf("another service's import (%v):\n%s", err, out)
	}
	if out, err := run(ImportScript(tg, "app-prod", "db", "END", ""), "data"); err != nil || !strings.Contains(out, "ran: --import db --yes (accepted: )") {
		t.Errorf("its own import (%v):\n%s", err, out)
	}
	// What --accept-image named reaches the server's import.
	if out, err := run(ImportScript(tg, "app-prod", "db", "END", "db"), "data"); err != nil || !strings.Contains(out, "ran: --import db --yes (accepted: db)") {
		t.Errorf("an import with --accept-image (%v):\n%s", err, out)
	}
	if fileExists(filepath.Join(base, SyncImportingFile)) {
		t.Errorf("the holding file stayed")
	}
	// A sync's mark: only a sync.
	write(t, mark, IncompleteLine("2026-10-22 10:00:00", "vm1:live", IncompleteCopy, "the copy was cut", ""))
	if out, err := run(ImportScript(tg, "app-prod", "db", "END", ""), "data"); err == nil || strings.Contains(out, "ran: --import") || !strings.Contains(out, "only a sync completes it: nothing imported") || !strings.Contains(out, "$ devopsy @vm1:prod --sync") {
		t.Errorf("an import over a sync's mark (%v):\n%s", err, out)
	}
	if out, err := run(UploadScript(tg, activity.KindRelease, false), ""); err == nil || !strings.Contains(out, "data is from a sync that did not complete") || !strings.Contains(out, "--sync") {
		t.Errorf("an upload over a sync's mark (%v):\n%s", err, out)
	}

	// What reads the mark without the lock: the mark parsed, an import
	// running only while its holding file is there with the lock held
	// (never for another holder of the lock), the server's features.
	write(t, mark, importMark)
	cur := ParseCurrent("current\nincomplete\t" + importMark + "importing\n" + DataCopyFeature + "\n")
	if !cur.Current || !cur.Importing || !cur.DataLabels || !cur.Mark.IsImport() || cur.Mark.From != "db" {
		t.Errorf("parsed: %+v %+v", cur, cur.Mark)
	}
	if cur := ParseCurrent("none\nincomplete\n"); cur.Current || cur.Mark == nil || cur.Mark.Code != "" || cur.Mark.IsImport() {
		t.Errorf("a sync's files without a mark: %+v", cur)
	}
	busy := func(locked bool) string {
		write(t, filepath.Join(bin, "flock"), map[bool]string{true: "#!/bin/sh\nexit 1\n", false: "#!/bin/sh\nexit 0\n"}[locked])
		out, _ := run("base="+Quote(base)+"\nif "+ImportRunning+"; then echo importing; fi\n", "")
		return out
	}
	write(t, filepath.Join(base, ".lock"), "")
	if busy(true) != "" {
		t.Errorf("another holder of the lock read as an import")
	}
	write(t, filepath.Join(base, SyncImportingFile), "")
	if busy(false) != "" || busy(true) != "importing\n" {
		t.Errorf("an import's holding file")
	}
	// Left by a shell killed outright: whatever takes the lock next
	// removes them, or they read as running whenever the lock is held.
	write(t, filepath.Join(base, SyncHoldingFile), "")
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n")
	if out, err := run("base="+Quote(base)+"\n"+releaseLock(true, false), ""); err != nil || fileExists(filepath.Join(base, SyncImportingFile)) || fileExists(filepath.Join(base, SyncHoldingFile)) {
		t.Errorf("stale holding files after the lock (%v):\n%s", err, out)
	}
	write(t, filepath.Join(base, SyncStateFile), "stop db import.1\nstop app import.1\nwriter 123\n")
	if out, err := run(ResolvedCheckScript(tg), ""); err != nil || out != "mark\t"+importMark+"stop db\nstop app\n" {
		t.Errorf("--resolved's check (%v): %q", err, out)
	}
}

// A sync's holder checks the parent's data images before anything
// stops (img sync-check before --sync-services prepare), takes them
// over once the copy is complete, before finish starts anything (img
// sync-done before sync_finish go), and records what ran after its run
// step; a release that syncs takes them over the same way.
func TestSyncImagesOrder(t *testing.T) {
	t.Parallel()
	tg := &Target{Name: "dev", Host: "h", Path: "app/dev", Mode: ModeImage}
	o := &SyncOptions{From: "vm1:prod", ID: "1.2", Images: "image\tdb\tmariadb:11.8\tP1\tmariadb@P1\n"}
	holder := HolderScript(tg, "app-dev", o, activity.KindSync)
	order := func(s string, words ...string) {
		t.Helper()
		at := 0
		for _, w := range words {
			i := strings.Index(s[at:], w)
			if i < 0 {
				t.Fatalf("%q missing after offset %d, or out of order", w, at)
			}
			at += i + len(w)
		}
	}
	order(holder, images.SyncImagesEnv+"=", "img sync-check", "--sync-services' 'prepare", "img sync-done", "sync_finish go", "release-steps", "img ran")
	activate := ActivateScript(tg, "20261005120000", "app-dev", Phases{Run: []string{"deploy"}}, o)
	order(activate, images.SyncImagesEnv+"=", "img record", "make_current", "img sync-done", "sync_finish go")
}

// Every script that defines img() passes --name and --address to
// devopsy --images, options a devopsy without data-images refuses (its
// --images took "--name" for its action: usage, exit 2), yet --destroy's
// and --releases remove's scripts call none of the words the feature's
// regexp finds: on an older server they would fail on a usage error
// after taking the locks, instead of the prelude naming the upgrade. And
// every script that runs the server's images (img, --export, --import,
// --snapshot-step) needs the server to find their settings itself
// (record-mode): one told them by the scripts, as before, would take
// build mode for every release, and pass nothing on. No script passes
// them any more.
func TestImgOptionsNeedDataImages(t *testing.T) {
	t.Parallel()
	for name, s := range allScripts() {
		if strings.Contains(s, "'--mode'") || strings.Contains(s, "'--left'") || strings.Contains(s, "DEVOPSY_INTERNAL_IMAGES_LEFT") || strings.Contains(s, "DEVOPSY_INTERNAL_IMAGES_LOCK") || strings.Contains(s, "DEVOPSY_INTERNAL_IMAGES_MODE") {
			t.Errorf("%s passes the images' settings to the server", name)
		}
		needs := Needs(s)
		if strings.Contains(s, "'--images' '--name'") && !slices.Contains(needs, DataImagesFeature) {
			t.Errorf("%s defines img but does not need %s: %v", name, DataImagesFeature, needs)
		}
		runs := slices.ContainsFunc([]string{"--images", "--export", "--import", "--snapshot-step"}, func(f string) bool { return strings.Contains(s, "'"+f+"'") })
		if runs != slices.Contains(needs, RecordModeFeature) {
			t.Errorf("%s runs the server's images %v, needs %s %v", name, runs, RecordModeFeature, !runs)
		}
	}
}

// oldHoldsFake is a devopsy for TestRollbackFetchIgnoresOldHolds and
// TestRestartFetchIgnoresOldHolds: a built app and a pulled data service
// (db, mariadb:11.8, its image $IMG, its version 11.8 in release 1 and
// 12.1 in the others), whose pull fails, as compose's would, when
// devopsy's own compose file of the release it runs in holds
// mariadb@$GONE, a digest its registry dropped.
const oldHoldsFake = `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
id=$(pwd -P); id=${id%/code}; id=${id##*/}
mkdir -p "$FAKE_ROOT/images"
case "$*" in
  "-- config --format json"|"-- --profile * config --format json")
    # Release 1's database at 11.8, the others' at 12.1.
    v=12.1; [ "$id" != 1 ] || v=11.8
    printf '{"name":"app-prod","services":{"app":{"build":{"context":"."}},"db":{"image":"mariadb:11.8","labels":{"devopsy.data":"true","devopsy.data.version":"%s"}}}}' "$v" ;;
  "-- --profile * pull --quiet --ignore-buildable")
    # devopsy merges the release's own compose file, unless told not to.
    if [ -z "${DEVOPSY_INTERNAL_NO_RELEASE_COMPOSE:-}" ] && [ -z "${DEVOPSY_INTERNAL_FETCH_COMPOSE:-}" ] && [ -n "${GONE:-}" ] && grep -q "image: \"mariadb@$GONE\"" ../devopsy-compose.yaml 2>/dev/null; then
      echo "pulling mariadb@$GONE: manifest unknown" >&2
      exit 1
    fi
    echo "$IMG" >"$FAKE_ROOT/images/mariadb:11.8" ;;
  "-- build --pull") ` + fakeFetchTag + `echo "$id" >"$FAKE_ROOT/images/${t:-app-prod-app}" ;;
  # LOCK_ON_FAIL: a failing run step leaves the image lock held by
  # another (the restart's get_images waits for it in vain).
  deploy) [ -z "${FAIL_RUN:-}" ] || [ -z "${LOCK_ON_FAIL:-}" ] || : >"$FAKE_ROOT/locked"; exit ${FAIL_RUN:-0} ;;
esac
exit 0
`

// Bug: when a rollback's restore finds an image the target builds gone
// (img restore exits 1), fetch_images runs compose in the target's code,
// where devopsy merges the target's own devopsy-compose.yaml from its
// last activation: a hold the restart after a failed run step left there.
// Compose's pull then pulls that old digest, which nothing runs any more:
// a registry that no longer serves it fails the rollback, and one that
// does leaves an image pulled by digest that no release lists. The fake's
// pull fails, as compose's would, when it sees a hold on mariadb@I1 and
// the registry dropped it.
func TestRollbackFetchIgnoresOldHolds(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), oldHoldsFake)
	fakeImageTools(t, bin)
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild, Address: "vm1:prod", Project: &Project{Name: "app"}}
	base := filepath.Join(root, tg.Path)
	run := func(id string, rollback bool, env ...string) (string, error) {
		t.Helper()
		if !rollback {
			write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		}
		script := RollbackScript(tg, "app-prod")
		if !rollback {
			script = ActivateScript(tg, id, "app-prod", Phases{Run: []string{"deploy"}}, nil)
		}
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	current := func() string { l, _ := os.Readlink(filepath.Join(base, "current")); return l }
	if out, err := run("1", false, "IMG=I1"); err != nil {
		t.Fatalf("release 1 (%v):\n%s", err, out)
	}
	// Release 1's compose file as a restart's hold left it.
	write(t, filepath.Join(base, "releases", "1", images.ComposeFile), "services:\n  \"db\":\n    image: \"mariadb@I1\"\n    labels:\n      \"devopsy.digest\": \"mariadb@I1\"\n      \"devopsy.held\": \"0\"\n")
	write(t, filepath.Join(base, images.HistoryFile), "1\tdb\tran\tmariadb:11.8\tI1\tmariadb@I1\t11.8\t11.8\n")
	if out, err := run("2", false, "IMG=I2"); err != nil || current() != "releases/2/code" {
		t.Fatalf("release 2 (%v):\n%s", err, out)
	}
	write(t, filepath.Join(base, images.HistoryFile), "1\tdb\tran\tmariadb:11.8\tI1\tmariadb@I1\t11.8\t11.8\n2\tdb\tran\tmariadb:11.8\tI2\tmariadb@I2\t11.8\t11.8\n")
	// Release 1's app image gone (its bookmark removed by hand): the
	// rollback builds it again.
	os.Remove(filepath.Join(root, "images", "app-prod-app:devopsy-app-prod-1"))
	out, err := run("", true, "IMG=I2", "GONE=I1")
	if err != nil || current() != "releases/1/code" {
		t.Fatalf("rollback (%v), current %q: its fetch pulled release 1's old hold of the database:\n%s", err, current(), out)
	}
	// No hold: the database by its pin to what the rollback pulled, the app it built
	// again by its bookmark.
	if got := readFile(filepath.Join(base, "releases", "1", images.ComposeFile)); strings.Contains(got, "@I1") || strings.Contains(got, "devopsy.held") || !strings.Contains(got, "\"app\":\n    image: \"app-prod-app:devopsy-app-prod-1\"\n") {
		t.Errorf("release 1's compose file after the rollback holds what nothing asked for:\n%s", got)
	}
}

// The restart after a failed run step whose database's version the
// failed release raised (11.8 to 12.1, its image I2 ran on the data) holds
// release 1's database on I2 by digest, through get_images' fetch too
// (release 1's app image gone: built again, --fetched), whatever
// --accept-image the release had; and that fetch never pulls an old hold
// of release 1's own compose file (GONE).
func TestRestartFetchIgnoresOldHolds(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), oldHoldsFake)
	fakeImageTools(t, bin)
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild, Address: "vm1:prod", Project: &Project{Name: "app"}}
	base := filepath.Join(root, tg.Path)
	release := func(id string, env ...string) (string, error) {
		t.Helper()
		write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		cmd := exec.Command("sh", "-c", ActivateScript(tg, id, "app-prod", Phases{Run: []string{"deploy"}}, nil))
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := release("1", "IMG=I1"); err != nil {
		t.Fatalf("release 1 (%v):\n%s", err, out)
	}
	write(t, filepath.Join(base, "releases", "1", images.ComposeFile), "services:\n  \"db\":\n    image: \"mariadb@I1\"\n    labels:\n      \"devopsy.digest\": \"mariadb@I1\"\n")
	// Release 2 pulls I2, its database starts on it, its run step fails
	// (what ran written as img ran would, no container in the fakes).
	write(t, filepath.Join(base, images.HistoryFile), "1\tdb\tran\tmariadb:11.8\tI1\tmariadb@I1\t11.8\t11.8\n2\tdb\tran\tmariadb:11.8\tI2\tmariadb@I2\t12.1\t11.8\n")
	// Release 1's app image gone: the restart builds it again.
	os.Remove(filepath.Join(root, "images", "app-prod-app:devopsy-app-prod-1"))
	out, err := release("2", "IMG=I2", "FAIL_RUN=4", "GONE=I1", ImagesAcceptEnv+"=db")
	if err == nil {
		t.Fatalf("release 2's run step did not fail:\n%s", out)
	}
	if got := readFile(filepath.Join(base, "releases", "1", images.ComposeFile)); !strings.Contains(got, `image: "mariadb@I2"`) || !strings.Contains(got, `"devopsy.held": "2"`) || !strings.Contains(out, "db stays on the image release 2 ran on its data") || strings.Contains(out, "as built") {
		t.Errorf("release 1 restarted without its database held on I2, the image its data ran at 12.1:\n%s\n%s", got, out)
	}
}

// The restart's last resort: get_images failing (here the image lock,
// which another holds for 10 minutes) left release 1 restarting on its
// own compose file, mariadb:11.8 on the data release 2's 12.1 image ran
// (review). Without the lock or Docker, img hold writes the hold by
// digest into release 1's compose file and listing, said.
func TestRestartLastResortHolds(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), oldHoldsFake)
	fakeImageTools(t, bin)
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild, Address: "vm1:prod", Project: &Project{Name: "app"}}
	base := filepath.Join(root, tg.Path)
	release := func(id string, env ...string) (string, error) {
		t.Helper()
		write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		cmd := exec.Command("sh", "-c", ActivateScript(tg, id, "app-prod", Phases{Run: []string{"deploy"}}, nil))
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := release("1", "IMG=I1"); err != nil {
		t.Fatalf("release 1 (%v):\n%s", err, out)
	}
	// Release 2 pulls I2, its database runs on it at 12.1, its run step
	// fails (what ran written as img ran would, no container in the fakes).
	write(t, filepath.Join(base, images.HistoryFile), "1\tdb\tran\tmariadb:11.8\tI1\tmariadb@I1\t11.8\t11.8\n2\tdb\tran\tmariadb:11.8\tI2\tmariadb@I2\t12.1\t11.8\n")
	out, err := release("2", "IMG=I2", "FAIL_RUN=4", "LOCK_ON_FAIL=1")
	if err == nil || !strings.Contains(out, "getting the images of 1 failed") {
		t.Fatalf("release 2's restart did not fail to get its images (%v):\n%s", err, out)
	}
	got := readFile(filepath.Join(base, "releases", "1", images.ComposeFile))
	if !strings.Contains(got, `image: "mariadb@I2"`) || !strings.Contains(got, `"devopsy.held": "2"`) || !strings.Contains(out, "db stays on the image release 2 ran on its data") {
		t.Errorf("release 1 restarted on its own compose file, 11.8 on the data 12.1 ran:\n%s\n%s", got, out)
	}
	if l := readFile(filepath.Join(base, "releases", "1", "devopsy-images")); !strings.Contains(l, "mariadb@I2") || !strings.Contains(l, "12.1") {
		t.Errorf("release 1's listing does not record the held image:\n%s", l)
	}
}

// The restart's get_images reads no check's code (it says its exit in a warning, "getting the
// images of <id> failed (<exit>)"), so its img restore calls never ask for one (CheckCodesEnv),
// while the fetch's img check, read by fr_checked, does (img_checked): a refused restore never
// shows the operator a code between devopsy's pieces.
func TestRestartImagesNeverAskForCheckCodes(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), oldHoldsFake)
	fakeImageTools(t, bin)
	// Every --images call logged with its ask (0 for none), then on to the dispatcher.
	if err := os.Rename(filepath.Join(bin, "devopsy"), filepath.Join(bin, "devopsy.images")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\ncase \"$1\" in --images) printf '%s %s\\n' \"${"+CheckCodesEnv+":-0}\" \"$*\" >>\"$FAKE_ROOT/images.calls\" ;; esac\nexec \"$(dirname \"$0\")/devopsy.images\" \"$@\"\n")
	if err := os.Chmod(filepath.Join(bin, "devopsy"), 0o755); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild, Address: "vm1:prod", Project: &Project{Name: "app"}}
	base := filepath.Join(root, tg.Path)
	release := func(id string, env ...string) (string, error) {
		t.Helper()
		write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		cmd := exec.Command("sh", "-c", ActivateScript(tg, id, "app-prod", Phases{Run: []string{"deploy"}}, nil))
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := release("1", "IMG=I1"); err != nil {
		t.Fatalf("release 1 (%v):\n%s", err, out)
	}
	if out, err := release("2", "IMG=I2", "FAIL_RUN=4"); err == nil || !strings.Contains(out, "restarting 1 with its own run step") {
		t.Fatalf("release 2's run step did not fail into the restart (%v):\n%s", err, out)
	}
	restores, checks := 0, 0
	for _, l := range strings.Split(readFile(filepath.Join(root, "images.calls")), "\n") {
		switch {
		case strings.Contains(l, " restore --restart "):
			restores++
			if !strings.HasPrefix(l, "0 ") {
				t.Errorf("the restart's get_images asks for a check's codes, which it never reads: %s", l)
			}
		case strings.Contains(l, " check "):
			checks++
			if !strings.HasPrefix(l, "1 ") {
				t.Errorf("the fetch's img check does not ask for its refusal's code, which fr_checked reads: %s", l)
			}
		}
	}
	if restores == 0 || checks == 0 {
		t.Errorf("no restart's img restore (%d) or fetch's img check (%d) logged:\n%s", restores, checks, readFile(filepath.Join(root, "images.calls")))
	}
}

// The restart's hold outlives a later failed release whose database
// never ran (review): release 1 held on I2 by release 2's restart, then
// release 3 (I3, 12.1) fails before its database ran, so the history
// still ends on I2. The rule alone decides: release 1 stays held on I2,
// its HeldLabel release 2's, never back on its own 11.8 image.
func TestRestartHoldSurvivesFailure(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), oldHoldsFake)
	fakeImageTools(t, bin)
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild, Address: "vm1:prod", Project: &Project{Name: "app"}}
	base := filepath.Join(root, tg.Path)
	release := func(id string, env ...string) (string, error) {
		t.Helper()
		write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		cmd := exec.Command("sh", "-c", ActivateScript(tg, id, "app-prod", Phases{Run: []string{"deploy"}}, nil))
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := release("1", "IMG=I1"); err != nil {
		t.Fatalf("release 1 (%v):\n%s", err, out)
	}
	write(t, filepath.Join(base, images.HistoryFile), "1\tdb\tran\tmariadb:11.8\tI1\tmariadb@I1\t11.8\t11.8\n2\tdb\tran\tmariadb:11.8\tI2\tmariadb@I2\t12.1\t11.8\n")
	if out, err := release("2", "IMG=I2", "FAIL_RUN=4"); err == nil || !strings.Contains(out, "db stays on the image release 2 ran on its data") {
		t.Fatalf("release 2's restart did not hold (%v):\n%s", err, out)
	}
	out, err := release("3", "IMG=I3", "FAIL_RUN=4")
	if err == nil {
		t.Fatalf("release 3's run step did not fail:\n%s", out)
	}
	if got := readFile(filepath.Join(base, "releases", "1", images.ComposeFile)); !strings.Contains(got, `image: "mariadb@I2"`) || !strings.Contains(got, `"devopsy.held": "2"`) || !strings.Contains(out, "db stays on the image release 2 ran on its data") {
		t.Errorf("release 1 restarted without its earlier hold, 11.8 on the data 12.1 ran:\n%s\n%s", got, out)
	}
}

// Bug: fetch_release checks fetch_sig only before img names, which
// ignores signals: a Ctrl-C, or the watcher's SIGTERM for a session gone,
// landing while img names lists the release goes unseen, and the whole
// pull and build run before the release is undone, where a signal is
// otherwise acted on at once ("not a build later").
func TestFetchInterruptedDuringNames(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
id=$(pwd -P); id=${id%/code}; id=${id##*/}
mkdir -p "$FAKE_ROOT/images"
case "$*" in
  "-- config --format json"|"-- --profile * config --format json")
    if [ -n "${FAKE_SLOW_LIST:-}" ] && [ "$id" = 2 ] && [ ! -e "$FAKE_ROOT/listing" ]; then : >"$FAKE_ROOT/listing"; sleep 2; fi
    printf '%s' '`+cfgJSON("app-prod-app", "mariadb:11")+`' ;;
  "-- --profile * pull --quiet --ignore-buildable") echo "$id" >>"$FAKE_ROOT/fetched"; echo "$id" >"$FAKE_ROOT/images/mariadb:11" ;;
  "-- build --pull") echo "$id" >>"$FAKE_ROOT/fetched"; `+fakeFetchTag+`echo "$id" >"$FAKE_ROOT/images/${t:-app-prod-app}" ;;
esac
exit 0
`)
	fakeImageTools(t, bin)
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild}
	base := filepath.Join(root, tg.Path)
	command := func(id string, env ...string) *exec.Cmd {
		write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		cmd := exec.Command("sh", "-c", ActivateScript(tg, id, "app-prod", Phases{Run: []string{"deploy"}}, nil))
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}, env...)
		return cmd
	}
	if out, err := command("1").CombinedOutput(); err != nil {
		t.Fatalf("release 1 (%v):\n%s", err, out)
	}
	cmd := command("2", "FAKE_SLOW_LIST=1")
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200 && !fileExists(filepath.Join(root, "listing")); i++ {
		time.Sleep(25 * time.Millisecond)
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 130 || strings.Contains(readFile(filepath.Join(root, "fetched")), "2") {
		t.Errorf("SIGTERM during img names (exit %d): release 2 still pulled and built (fetched: %q):\n%s", code, readFile(filepath.Join(root, "fetched")), buf.String())
	}
}

// Bug: the parent's data images ride inlined in the child's script,
// which ssh runs as one argument of sh -c, capped by Linux at 128KiB
// (MAX_ARG_STRLEN); ParentData bounds each service's history
// (images.ParentHistoryLines) but not their sum, so a parent with four
// pulled data services from its own registry (mariadb, redis, solr,
// elasticsearch on floating tags, a weekly patch each for two years)
// makes every sync's holder, and every release that syncs, fail to
// start on the child's server ("Argument list too long").
func TestSyncScriptsFitOneArgument(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	for i, svc := range []string{"database", "redis", "solr", "search"} {
		ref := "registry.example.com/mirror/" + []string{"mariadb:11.8", "redis:8", "solr:9", "elasticsearch:8.19"}[i]
		repo := ref[:strings.LastIndex(ref, ":")]
		fmt.Fprintf(&b, "image\t%s\t%s\tsha256:%064x\t%s@sha256:%064x\n", svc, ref, i, repo, i)
		// The most images.Set.ParentData sends for four services.
		for n := 0; n < max(10, images.ParentHistoryLines/4); n++ {
			fmt.Fprintf(&b, "ran\t%d\t%s\tran\t%s\tsha256:%064x\t%s@sha256:%064x\n", 1761200000+n, svc, ref, n, repo, n)
		}
	}
	tg := &Target{Name: "dev", Address: "vm1:dev", Path: "shop/dev", Mode: ModeBuild}
	o := &SyncOptions{From: "vm1:prod", ID: "1.2", Images: b.String()}
	const limit = 128 * 1024
	if n := len(WithNeeds(HolderScript(tg, "shop-dev", o, activity.KindSync))); n >= limit {
		t.Errorf("the holder's script is %d bytes, over the %d one argument takes", n, limit)
	}
	if n := len(WithNeeds(ActivateScript(tg, "20261023000000", "shop-dev", Phases{Run: []string{"deploy"}}, o))); n >= limit {
		t.Errorf("a release that syncs: its script is %d bytes, over the %d one argument takes", n, limit)
	}
}

// An activation's mark read back, and what --status says of each kind
// cut off with what finishes it.
func TestParseActivating(t *testing.T) {
	t.Parallel()
	for _, line := range []string{"", "\n", "20261027000000\n", "\trelease\t\t\n"} {
		if a := ParseActivating(line); a != nil {
			t.Errorf("%q parses as %+v", line, *a)
		}
	}
	for _, c := range []struct {
		line      string
		partial   bool
		what, fix string
	}{
		{"3\trelease\t2\t\n", false, "release 3 was cut off past its switch: its run step may not have run", "release it again:|devopsy @app-prod --release"},
		{"3\trelease\t2\t\n", true, "release 3 was cut off past its switch: its run step may not have run", "finish it with a sync:|devopsy @vm1:prod --sync"},
		{"2\trollback\t3\t\n", false, "the rollback to 2 was cut off past its switch: its run step may not have run", "finish it:|devopsy @vm1:prod --rollback"},
		{"2\trestart\t3\t\n", false, "the restart of 2 after 3 failed was cut off: its run step may not have run", "release it again:|devopsy @app-prod --release"},
		{"4\trestore\t3\t1\n", false, "the restore of snapshot 1 as 4 was cut off past its switch: its run step may not have run", "run it again:|devopsy @vm1:prod --snapshots restore 1"},
		// A kind this devopsy does not know, as a newer one may write: still said, with a release's fix.
		{"3\trehearsal\t2\t\n", false, "release 3 was cut off past its switch: its run step may not have run", "release it again:|devopsy @app-prod --release"},
		// A sync's holder cut in its run step, its parent the third field: the release again, on
		// the data as it is, but where a partial copy refuses it, or a sync again.
		{"3\tsync\tvm2:prod\t\n", false, "the sync from vm2:prod was cut off past its copy, before its run step finished", "to run the run step on the data as it is now, release it again:|devopsy @app-prod --release; to replace the data with the parent's, sync it again:|devopsy @vm1:prod --sync"},
		{"3\treset\tvm2:prod\t\n", true, "the reset from vm2:prod was cut off past its copy, before its run step finished", "to replace the data with the parent's, sync it again:|devopsy @vm1:prod --sync"},
	} {
		a := ParseActivating(c.line)
		if a == nil {
			t.Errorf("%q does not parse", c.line)
			continue
		}
		what, fixes := a.Cut("vm1:prod", "app-prod", c.partial)
		var fix []string
		for _, f := range fixes {
			fix = append(fix, f.Text+"|"+strings.Join(f.Cmds, " "))
		}
		if what != c.what || strings.Join(fix, "; ") != c.fix {
			t.Errorf("%q (partial %v): %q, %q; want %q, %q", c.line, c.partial, what, fix, c.what, c.fix)
		}
	}
}

// The holder's shell trims the sync log by lines as devopsy's Go side
// does (cmd/devopsy's TestTrimSyncLog): its last SyncLogLines once longer.
func TestTrimSyncLogScript(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	path := filepath.Join(base, ".devopsy-sync.log")
	trim := func() {
		t.Helper()
		cmd := exec.Command("sh", "-c", "base="+Quote(base)+"\n"+trimSyncLog)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v:\n%s", err, out)
		}
	}
	write(t, path, strings.Repeat("x\n", SyncLogLines+10)+"last\n")
	trim()
	data := readFile(path)
	if n := strings.Count(data, "\n"); n != SyncLogLines || !strings.HasSuffix(data, "last\n") {
		t.Errorf("%d lines, ends %q", n, data[len(data)-10:])
	}
	small := strings.Repeat("x\n", SyncLogLines-1) + "small\n"
	write(t, path, small)
	if trim(); readFile(path) != small {
		t.Errorf("a log of %d lines changed", SyncLogLines)
	}
}

// A rollback restores a release's images by the mode that release was
// made in (its record, images.ModeOf), never the mode the checkout is
// in now, which the scripts no longer pass: releases made in image mode
// rolled back to from a checkout now in build mode keep the pushed
// image as pulled (the name goes forward, nothing built), releases made
// in build mode rolled back to from a checkout now in image mode get
// their bookmark back on the name, and the fetch a rollback needs when
// that image is gone builds, as the release's mode did, instead of
// pulling. Fails before the server read the record: the operator's mode
// decided, so the first rollback put a stale bookmark on a pushed name,
// and the second left the newer build under the restored release.
func TestRollbackModeByRecord(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	// app is built and pushed (build: and image:) under one name: a
	// pull gets the registry's image, a build the release's own, each
	// stored as the id of the release that got it.
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
id=$(pwd -P); id=${id%/code}; id=${id##*/}
echo "$id: $*" >> "$FAKE_ROOT/calls"
mkdir -p "$FAKE_ROOT/images"
case "$*" in
  "-- config --format json"|"-- --profile * config --format json") printf '{"name":"app-prod","services":{"app":{"build":{"context":"."},"image":"registry/app:prod"}}}' ;;
  "-- pull --quiet") echo "pulled-$id" >"$FAKE_ROOT/images/registry_app:prod" ;;
  "-- build --pull") `+fakeFetchTag+`echo "built-$id" >"$FAKE_ROOT/images/${t:-registry_app:prod}" ;;
esac
exit 0
`)
	fakeImageTools(t, bin)
	phases := Phases{Run: []string{"deploy"}}
	build := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild}
	image := &Target{Name: "prod", Path: "app/prod", Mode: ModeImage}
	run := func(root string, tg *Target, id string, rollback bool) (string, error) {
		t.Helper()
		script := RollbackScript(tg, "app-prod")
		if !rollback {
			script = ActivateScript(tg, id, "app-prod", phases, nil)
		}
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	release := func(root string, tg *Target, id, mode string) {
		t.Helper()
		write(t, filepath.Join(root, tg.Path, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		writeRecord(t, filepath.Join(root, tg.Path), id, mode)
		if out, err := run(root, tg, id, false); err != nil {
			t.Fatalf("release %s (%v):\n%s", id, err, out)
		}
	}
	kind := func(root, id string) string {
		data, _ := os.ReadFile(filepath.Join(root, "app", "prod", "releases", id, images.ListFile))
		f := strings.Split(strings.TrimSpace(string(data)), "\t")
		if len(f) < 4 {
			return string(data)
		}
		return f[3]
	}
	calls := func(root string) string {
		data, _ := os.ReadFile(filepath.Join(root, "calls"))
		os.Remove(filepath.Join(root, "calls"))
		return string(data)
	}

	// Made in image mode, rolled back to from a build-mode checkout.
	root := t.TempDir()
	release(root, image, "1", ModeImage)
	release(root, image, "2", ModeImage)
	if fakeImage(root, "registry/app:prod") != "pulled-2" || kind(root, "1") != images.KindPulled {
		t.Fatalf("image-mode releases: registry/app:prod %q, release 1's app %q", fakeImage(root, "registry/app:prod"), kind(root, "1"))
	}
	calls(root)
	out, err := run(root, build, "", true)
	if err != nil || !strings.Contains(out, "app runs what registry/app:prod holds now") {
		t.Fatalf("rollback to an image-mode release from a build-mode checkout (%v):\n%s", err, out)
	}
	if got := fakeImage(root, "registry/app:prod"); got != "pulled-2" || kind(root, "1") != images.KindPulled {
		t.Errorf("after it registry/app:prod is %q, release 1's app %q: want the pulled name left forward", got, kind(root, "1"))
	}
	if got := calls(root); strings.Contains(got, "pull") || strings.Contains(got, "build") {
		t.Errorf("the rollback fetched:\n%s", got)
	}

	// Made in build mode, rolled back to from an image-mode checkout.
	root = t.TempDir()
	release(root, build, "1", ModeBuild)
	release(root, build, "2", ModeBuild)
	if got := releaseRuns(root, filepath.Join(root, "app", "prod", "releases", "2"), "app", "registry/app:prod"); got != "built-2" || kind(root, "1") != images.KindOwn {
		t.Fatalf("build-mode releases: release 2 runs app on %q, release 1's app %q", got, kind(root, "1"))
	}
	calls(root)
	if out, err := run(root, image, "", true); err != nil {
		t.Fatalf("rollback to a build-mode release from an image-mode checkout (%v):\n%s", err, out)
	}
	if got := releaseRuns(root, filepath.Join(root, "app", "prod", "releases", "1"), "app", "registry/app:prod"); got != "built-1" || kind(root, "1") != images.KindOwn {
		t.Errorf("after it release 1 runs app on %q, its app %q: want its bookmark's", got, kind(root, "1"))
	}
	if got := calls(root); strings.Contains(got, "pull") || strings.Contains(got, "build") {
		t.Errorf("the rollback fetched:\n%s", got)
	}

	// Its image gone (the bookmark too), the rollback builds it again
	// from the release's code, as its mode did: never image mode's pull.
	release(root, build, "3", ModeBuild)
	if err := os.Remove(filepath.Join(root, "images", "registry_app:devopsy-app-prod-1")); err != nil {
		t.Fatal(err)
	}
	calls(root)
	if out, err := run(root, image, "", true); err != nil || !strings.Contains(out, "building it again") {
		t.Fatalf("rollback to a build-mode release whose image is gone, from an image-mode checkout (%v):\n%s", err, out)
	}
	if got := calls(root); !strings.Contains(got, "1: -- build --pull\n") || strings.Contains(got, "1: -- pull --quiet\n") {
		t.Errorf("the gone image's fetch, want build mode's:\n%s", got)
	}
	if got := releaseRuns(root, filepath.Join(root, "app", "prod", "releases", "1"), "app", "registry/app:prod"); got != "built-1" {
		t.Errorf("after it release 1 runs app on %q, want built-1", got)
	}
}

// An import mark's ways out name their commands as commands, never in
// their texts, so each shows bold after "$ " to copy: fixing the data by
// hand is a way of its own, its commands in order. None holds a
// placeholder (< <file>), which a shell stops at when pasted: what goes on
// stdin is said in the text.
func TestImportFixesTextsNameNoCommand(t *testing.T) {
	t.Parallel()
	placeholder := regexp.MustCompile(`<[a-z][a-z-]*>`)
	for _, r := range ImportFixes("prod", "db", true) {
		if strings.Contains(r.Text, "devopsy @") {
			t.Errorf("a fix's text names a command: %q", r.Text)
		}
		for _, c := range r.Cmds {
			if placeholder.MatchString(c) {
				t.Errorf("a fix offers a command with a placeholder, which fails when copied: %q", c)
			}
		}
	}
}

// A push on one server goes only into the child's own directory under the release root,
// whatever its holder named: a child wrongly taken for the parent's machine would otherwise
// choose where the parent's server writes, or wipes on a --reset.
func TestSyncToOwn(t *testing.T) {
	t.Parallel()
	for base, ok := range map[string]bool{"/srv/shop/dev": true, "/srv/blog/prod": false, "/srv/shop/dev/..": false, "/etc": false} {
		script := "devopsy() { echo \"$*\" >&2; }\nroot=/srv\n" + SyncToBaseEnv + "=" + Quote(base) + "\n" + syncToOwn("shop/dev") + "echo pushed\n"
		out, err := exec.Command("sh", "-c", script).CombinedOutput()
		if (err == nil) != ok || strings.Contains(string(out), "pushed") != ok {
			t.Errorf("%s: %v %s", base, err, out)
		}
	}
	env := map[string]string{SyncIDEnv: "1.abcdef", SyncToPathEnv: "shop/dev"}
	if s := PushScript(&Target{Path: "shop/prod"}, "shop", env); !strings.Contains(s, syncToOwn("shop/dev")) || !strings.Contains(s, SameMachineClear("1.abcdef")) {
		t.Errorf("the push on one server:\n%s", s)
	}
}

// heldIn says whether a release's devopsy-compose.yaml, c, holds a service: a hold's label,
// or an image: other than a pin of ref, the service's own name (`<ref>@<digest>`, which
// every pulled service gets).
func heldIn(c, ref string) bool {
	for _, line := range strings.Split(c, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "image: "); ok && !strings.HasPrefix(strings.Trim(v, `"`), ref+"@") {
			return true
		}
	}
	return strings.Contains(c, images.HeldLabel)
}

// A release keeps its project's directory closed to other users, and fails with a word of its
// own when it cannot (another user owns it), never chmod's line alone.
func TestCloseProject(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "shop"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(project string) (string, error) {
		c := exec.Command("sh", "-c", "set -eu\ndevopsy() { printf '%s\\n' \"$*\"; }\n"+closeProject(project), "sh")
		c.Env = append(os.Environ(), "root="+root)
		c.Dir = root
		out, err := c.CombinedOutput()
		return string(out), err
	}
	if out, err := run("shop"); err != nil || out != "" {
		t.Fatalf("closing its own (%v): %s", err, out)
	}
	if fi, err := os.Stat(filepath.Join(root, "shop")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("its directory: %v (%v)", fi.Mode(), err)
	}
	if out, err := run("gone"); err == nil || !strings.Contains(out, "--say error "+root+"/gone cannot be closed to other users") {
		t.Errorf("one it cannot close (%v): %s", err, out)
	}
}

// A server's script (--server-info, --gc), an environment's address included, exports no
// environment's snapshot directory or base (images.SnapshotsEnv, images.BaseEnv): its devopsy
// reads every environment's from the server's own settings, and one exported for the target's
// path (for a server named alone, $root//snapshots) would be taken for every environment's. An
// environment's script still exports them.
func TestServerScriptsExportNoEnvironmentDirectories(t *testing.T) {
	t.Parallel()
	server := &Target{Host: "vm1"}
	env := &Target{Host: "vm1", Name: "prod", Path: "shop/prod", Project: &Project{Name: "shop"}}
	for what, s := range map[string]string{"@vm1: --server-info": ServerInfoScript(server), "@vm1:prod --server-info": ServerInfoScript(env),
		"@vm1: --gc": GCScript(server, "list"), "@vm1:prod --gc": GCScript(env, "list")} {
		if strings.Contains(s, images.SnapshotsEnv) || strings.Contains(s, images.BaseEnv) {
			t.Errorf("%s exports an environment's directories:\n%s", what, s)
		}
	}
	if s := SnapshotsScript(env, "shop"); !strings.Contains(s, "export "+images.SnapshotsEnv+`="$snaps" `+images.BaseEnv+`="$base"`) {
		t.Errorf("an environment's script exports no directories:\n%s", s)
	}
}

// --shell-host as a login checks it as every session does, by the prelude's --release-settings,
// whether on a server or an environment, an environment's asking as a login shell
// (ShellOpensEnv), which opens beside a door whose settings do not read, and no other script on
// it; --shell-host --root, root's own shell, runs none, the way in when the deploy user's record
// shuts every other login out (W0010).
func TestShellHostChecksTheDeployUserButRoots(t *testing.T) {
	t.Parallel()
	env := &Target{Host: "h", Name: "prod", Path: "app/prod", Project: &Project{Name: "app"}}
	for name, s := range map[string]string{
		"a server":       RootShellScript(&Target{Host: "h"}),
		"an environment": ShellScript(env),
	} {
		if !strings.Contains(s, "devopsy --release-settings") {
			t.Errorf("--shell-host on %s runs no --release-settings, the deploy user's check", name)
		}
	}
	if !strings.Contains(ShellScript(env), ShellOpensEnv+"=1 command devopsy --release-settings") {
		t.Error("--shell-host on an environment does not ask as a login shell")
	}
	if strings.Contains(RunScript(env, "app", []string{"ps"}), ShellOpensEnv) {
		t.Error("a command on an environment asks as a login shell")
	}
	if strings.Contains(RootUserShellScript(), "devopsy") {
		t.Error("--shell-host --root runs devopsy, which root's shell must never need")
	}
}

// prelude removes what a script cut off left in $base, its watcher's file,
// once that script is gone, and keeps a live one's.
func TestPreludeSweepsGoneScriptsFiles(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; fi
exit 0
`)
	fakeImageTools(t, bin)
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(filepath.Join(bin, "flock"), 0o755); err != nil {
		t.Fatal(err)
	}
	tg := &Target{Name: "dev", Address: "vm2:dev", Path: "app/dev"}
	root := t.TempDir()
	base := filepath.Join(root, tg.Path)
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	dead, live := strconv.Itoa(gone.Process.Pid), strconv.Itoa(os.Getpid())
	left := []string{".devopsy-watch." + dead + ".off"}
	kept := []string{".devopsy-watch." + live}
	for _, f := range append(slices.Clone(left), kept...) {
		write(t, filepath.Join(base, f), "")
	}
	cmd := exec.Command("sh", "-c", prelude(tg, activity.KindRelease, false)+"echo released\n")
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "released") {
		t.Fatalf("the prelude (%v):\n%s", err, out)
	}
	for _, f := range left {
		if fileExists(filepath.Join(base, f)) {
			t.Errorf("%s, its script gone, is left", f)
		}
	}
	for _, f := range kept {
		if !fileExists(filepath.Join(base, f)) {
			t.Errorf("%s, its script alive, is removed", f)
		}
	}
}

// --releases lines its releases up in columns, who at the widest name's
// width, and shows a name or a branch another user chose escaped
// (report.Copyable): it reaches the operator's terminal.
func TestReleasesGrid(t *testing.T) {
	t.Parallel()
	rs := []Release{
		{ID: "20261005120000", Current: true, Record: Record{By: "ci", Mode: "build", Branch: "main", Commit: "abc1234567890"}},
		{ID: "20261004120000", Failed: true, Record: Record{By: "somebody\x1b[2J", Mode: "build", Branch: "fe\x1b]8;;x\aat", Commit: "def"}},
	}
	want := "* 20261005120000  ci               build main@abc1234567\n" +
		"  20261004120000  somebody\\x1b[2J  build fe\\x1b]8;;x\\x07at@def  FAILED\n"
	if got := ReleasesGrid(rs, false, false).String(); got != want {
		t.Errorf("got:\n%q\nwant:\n%q", got, want)
	}
}

// The names a project's removals left or kept line up in columns under
// --releases, each quoted as it shows: the server's file holds them.
func TestReleasesLeftNamesInColumns(t *testing.T) {
	t.Parallel()
	out := "left\t1760000000\tapp-prod\t20261001000000\tjq:1.8\tsha256:j\t" + images.ToolKeeps + "\n" +
		"left\t1760000000\tapp-prod\t20261001000000\tbusybox:1.37\tsha256:b\t" + images.ToolKeeps + "\n"
	got := FormatReleases(out, false, 0)
	var at []int
	for _, l := range strings.Split(got, "\n") {
		if strings.HasPrefix(l, "  ") && strings.Contains(l, "app-prod, release") {
			at = append(at, strings.Index(l, "app-prod"))
		}
	}
	if len(at) != 2 {
		t.Fatalf("the control: two kept names in:\n%s", got)
	}
	if at[0] != at[1] {
		t.Errorf("the kept names' environments at columns %v, not one:\n%s", at, got)
	}
}

// --releases --borders draws each release's images on a row of their own
// across the box, as without borders: one release's long images widen no
// column, its state stays by its source, and at a terminal the long line
// runs past the box's side alone.
func TestReleasesBoxKeepsStatesNearTheirRows(t *testing.T) {
	t.Parallel()
	out := "20261005120000\tcurrent\tok\tapp=registry.example.com/team/app:2026-11-14-build-with-a-long-tag db=postgres:17.2-bookworm worker=registry.example.com/team/worker:2026-11-14\t{\"by\":\"ci\",\"mode\":\"build\",\"branch\":\"main\",\"commit\":\"abc1234567890\"}\n" +
		"20261004120000\t\tfailed\tapp=sha256:abcdef\t{\"by\":\"ana\",\"mode\":\"image\"}\n"
	boxed := FormatReleases(out, true, 0)
	for _, l := range strings.Split(boxed, "\n") {
		if i := strings.Index(l, "FAILED"); i >= 0 && layout.Width(l[:i]) > 60 {
			t.Errorf("a release's state at column %d, pushed by another release's images:\n%s", layout.Width(l[:i]), boxed)
		}
	}
	// At a terminal of 100, the box stays in it: the long images line runs
	// past its side alone.
	for _, l := range strings.Split(strings.TrimSuffix(FormatReleases(out, true, 100), "\n"), "\n") {
		if layout.Width(l) > 100 && !strings.Contains(l, "registry.example.com/team/app") {
			t.Errorf("a line of %d columns at a terminal of 100: %q", layout.Width(l), l)
		}
	}
}

// A release the server's judge refuses fails with 1, for now or not, the images' judge in the
// fetch's chain (checkStartImages) as the file's before it, its activity refused: CheckStartAgain
// is a code between devopsy's own pieces, read by the restart's gate alone, and passed on it
// would reach the operator as a code docs/local.md gives a report that found something. A judge
// whose wait ran out (LockGaveUpExit) makes it exit 75, busy, nothing live changed, at either
// judge; one that could not tell 1, failed. A rollback's restore of its images, the check in its
// fetch's chain, exits so too, any exit but its rebuild's (ImagesRebuildExit) the chain's.
func TestJudgeExitsReachTheRelease(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	fake := `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
id=$(pwd -P); id=${id%/code}; id=${id##*/}
mkdir -p "$FAKE_ROOT/images"
case "$*" in
  "-- config --format json"|"-- --profile * config --format json") printf '%s' '` + cfgJSON("app-prod-app", "mariadb:11", "x@sha256:abc") + `' ;;
  "-- --profile * pull --quiet --ignore-buildable" | "-- pull --quiet")
    echo "$id" > "$FAKE_ROOT/images/mariadb:11"; echo x > "$FAKE_ROOT/images/x@sha256:abc" ;;
  "-- build --pull")
    ` + fakeFetchTag + `echo "$id" >"$FAKE_ROOT/images/${t:-app-prod-app}" ;;
  --check-start*)
    [ "$*" != "--check-start images" ] || exit ${FAIL_START_IMAGES:-0}
    exit ${FAIL_START:-0} ;;
esac
exit 0
`
	write(t, filepath.Join(bin, "devopsy"), fake)
	fakeImageTools(t, bin)
	// With FAIL_RESTORE, a rollback's restore of its images (the real --images', fakeImageTools)
	// exits that.
	router := readFile(filepath.Join(bin, "devopsy"))
	if err := testfile.Write(filepath.Join(bin, "devopsy"), []byte("#!/bin/sh\nif [ \"$1\" = --images ] && [ -n \"${FAIL_RESTORE:-}\" ]; then case \" $* \" in *\" restore \"*) exit \"$FAIL_RESTORE\" ;; esac; fi\n"+strings.TrimPrefix(router, "#!/bin/sh\n")), 0o755); err != nil {
		t.Fatal(err)
	}
	build := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild}
	root := t.TempDir()
	base := filepath.Join(root, build.Path)
	release := func(id string, extra ...string) (string, int) {
		t.Helper()
		script := RollbackScript(build, "app-prod")
		if id != "" {
			write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
			script = ActivateScript(build, id, "app-prod", Phases{Run: []string{"deploy"}}, nil)
		}
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root, "FAKE_ACTIVITY=" + filepath.Join(root, "activity")}, extra...)
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return string(out), ee.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(out), 0
	}
	if out, code := release("1"); code != 0 {
		t.Fatalf("a first release exits %d:\n%s", code, out)
	}
	// The activity's record is taken under flock; without it the script writes none.
	_, noFlock := exec.LookPath("flock")
	end := func() string {
		end := ""
		for _, l := range strings.Split(readFile(filepath.Join(root, "activity")), "\n") {
			if strings.HasPrefix(l, "end ") {
				end = l
			}
		}
		return end
	}
	id := 2
	for _, c := range []struct {
		exit   int
		code   int
		result string
	}{
		{CheckRefusedExit, 1, activity.ResultRefused},
		{CheckStartAgain, 1, activity.ResultRefused},
		{LockGaveUpExit, LockGaveUpExit, activity.ResultBusy},
		{1, 1, activity.ResultFailed},
	} {
		for _, judge := range []string{"FAIL_START", "FAIL_START_IMAGES"} {
			os.Remove(filepath.Join(root, "activity"))
			out, code := release(strconv.Itoa(id), judge+"="+strconv.Itoa(c.exit))
			id++
			if code != c.code || !strings.Contains(out, "not made current") {
				t.Errorf("%s=%d: the release exits %d, want %d:\n%s", judge, c.exit, code, c.code, out)
			}
			if end := end(); noFlock == nil && !strings.Contains(end+" ", "--result "+c.result+" ") {
				t.Errorf("%s=%d: the activity ended %q, want %s:\n%s", judge, c.exit, end, c.result, out)
			}
		}
	}
	// A rollback ("" for its id) from a release that went live back to 1.
	if out, code := release(strconv.Itoa(id)); code != 0 {
		t.Fatalf("release %d exits %d:\n%s", id, code, out)
	}
	for _, c := range []struct {
		exit   int
		code   int
		result string
	}{
		{CheckRefusedExit, 1, activity.ResultRefused},
		{LockGaveUpExit, LockGaveUpExit, activity.ResultBusy},
		{1, 1, activity.ResultFailed},
	} {
		os.Remove(filepath.Join(root, "activity"))
		out, code := release("", "FAIL_RESTORE="+strconv.Itoa(c.exit))
		if code != c.code || !strings.Contains(out, "nothing changed: current is still") {
			t.Errorf("a rollback whose restore exits %d: exits %d, want %d:\n%s", c.exit, code, c.code, out)
		}
		if end := end(); noFlock == nil && !strings.Contains(end+" ", "--result "+c.result+" ") {
			t.Errorf("a rollback whose restore exits %d: the activity ended %q, want %s:\n%s", c.exit, end, c.result, out)
		}
	}
}

// WithNeeds is script with its needs (Needs) in front, for the prelude's
// check, and also's (the needs of scripts a later session will send).
func WithNeeds(script string, also ...string) string {
	return needsLine(script, also...) + script
}
