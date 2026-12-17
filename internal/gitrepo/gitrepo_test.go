package gitrepo

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// environ is the test's environment with git's config off: the git a Repo finds is the
// test's PATH's.
func environ(more ...string) []string {
	return append(testfile.GitEnv(os.Environ()), more...)
}

// A Repo runs git only in a repository, the git of its environment's PATH: outside one, and in
// one with no git in that PATH, it fails in devopsy's words without running any; a lookup's exit
// 1 is a no whatever git warns of on stderr; git failing is an *Error carrying its code, its
// stderr the details under one message.
func TestRepoMechanics(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	if At(outside, environ()).In() {
		t.Fatalf("%s is in a repository", outside)
	}
	if _, err := At(outside, environ()).Output("rev-parse", "HEAD"); err == nil || !strings.Contains(err.Error(), "is in no git repository") {
		t.Errorf("outside a repository: %v", err)
	}

	repo := t.TempDir()
	testfile.Git(t, repo, "init", "-q")
	write(t, filepath.Join(repo, "a"), "a\n")
	testfile.Git(t, repo, "add", "a")
	testfile.Git(t, repo, "commit", "-qm", "c")
	sub := filepath.Join(repo, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	r := At(sub, environ())
	if !r.In() {
		t.Fatalf("%s is in no repository", sub)
	}
	if out, err := r.Output("rev-parse", "--show-prefix"); err != nil || strings.TrimSpace(string(out)) != "sub/" {
		t.Errorf("git runs in its directory: %q, %v", out, err)
	}
	blob := strings.TrimSpace(testfile.Git(t, repo, "rev-parse", "HEAD:a"))
	if out, ok, err := r.Lookup("rev-parse", "--verify", "--quiet", "HEAD:a"); !ok || err != nil || strings.TrimSpace(string(out)) != blob {
		t.Errorf("Lookup a committed file: %q, %v, %v, want %s", out, ok, err, blob)
	}
	if ok, err := r.Has("rev-parse", "--verify", "--quiet", "HEAD:missing"); ok || err != nil {
		t.Errorf("Has a missing file: %v, %v", ok, err)
	}
	// git warning on stderr of the operator's config (a setting deprecated since git 2.36),
	// as it does on every command, or under GIT_TRACE: a no is still a no.
	warned := At(sub, environ("GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_1=core.fsyncObjectFiles", "GIT_CONFIG_VALUE_1=true"))
	if ok, err := warned.Has("rev-parse", "--verify", "--quiet", "HEAD:a"); !ok || err != nil {
		t.Errorf("Has a committed file, git warning: %v, %v", ok, err)
	}
	if ok, err := warned.Has("rev-parse", "--verify", "--quiet", "HEAD:missing"); ok || err != nil {
		t.Errorf("Has a missing file, git warning: %v, %v", ok, err)
	}
	// Not a quiet no: an error.
	var e *Error
	if ok, err := r.Has("cat-file", "-e", "HEAD:missing"); ok || !errors.As(err, &e) || e.Code != 128 || len(report.Details(err)) == 0 {
		t.Errorf("Has whose git fails: %v, %v", ok, err)
	}

	// GIT_DIR makes any directory a repository's.
	if !At(outside, environ("GIT_DIR="+filepath.Join(repo, ".git"))).In() {
		t.Error("GIT_DIR set: no repository")
	}

	// A .git file naming a directory that is gone, as a copied worktree leaves: a repository,
	// where git fails at any uid.
	broken := t.TempDir()
	testfile.GitBroken(t, broken)
	b := At(broken, environ())
	if !b.In() {
		t.Fatal("a .git file: no repository")
	}
	_, err := b.Output("status")
	if !errors.As(err, &e) || e.Code != 128 || !strings.Contains(err.Error(), "git status failed in "+broken) || len(report.Details(err)) == 0 {
		t.Errorf("a .git file naming a missing directory: %v, details %q", err, report.Details(err))
	}

	// No git in the environment's PATH: devopsy's words, never the process's git.
	empty := t.TempDir()
	if _, err := At(sub, environ("PATH="+empty)).Output("status"); !errors.As(err, &e) || e.Code != -1 || !strings.Contains(err.Error(), "git is not in PATH") {
		t.Errorf("git not in PATH: %v", err)
	}
}

// In walks the directory's physical path, its links resolved, as git run there does (getcwd),
// never the path as written, which os.Getwd keeps from $PWD: a link to a repository's
// subdirectory is in that repository, and a link from inside a repository (a home directory kept
// in git) to a directory in none is in none.
func TestInFollowsThePhysicalPath(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	sub := filepath.Join(repo, "projects", "app")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	testfile.Git(t, repo, "init", "-q")
	toSub := filepath.Join(t.TempDir(), "app")
	if err := os.Symlink(sub, toSub); err != nil {
		t.Fatal(err)
	}
	r := At(toSub, environ())
	if !r.In() {
		t.Errorf("%s, a link to %s, is in no repository", toSub, sub)
	}
	if out, err := r.Output("rev-parse", "--show-prefix"); err != nil || strings.TrimSpace(string(out)) != "projects/app/" {
		t.Errorf("git through the link: %q, %v", out, err)
	}

	// A home directory kept in git, a link in it to a directory in no repository.
	home := t.TempDir()
	testfile.Git(t, home, "init", "-q")
	elsewhere := filepath.Join(t.TempDir(), "site")
	if err := os.Mkdir(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	fromRepo := filepath.Join(home, "site")
	if err := os.Symlink(elsewhere, fromRepo); err != nil {
		t.Fatal(err)
	}
	if r := At(fromRepo, environ()); r.In() {
		_, err := r.Output("status")
		t.Errorf("%s, a link to %s in no repository, is in one, where git says: %v", fromRepo, elsewhere, err)
	}
}

// LookPath finds an executable file in the environment's PATH only, and says so.
func TestLookPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "plain"), "x")
	if err := testfile.Write(filepath.Join(dir, "tool"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, ok := LookPath("tool", []string{"PATH=/nonexistent:" + dir}); !ok || got != filepath.Join(dir, "tool") {
		t.Errorf("tool: %q, %v", got, ok)
	}
	for _, name := range []string{"plain", "missing"} {
		if got, ok := LookPath(name, []string{"PATH=" + dir}); ok {
			t.Errorf("%s found: %q", name, got)
		}
	}
	if _, ok := LookPath("tool", nil); ok {
		t.Error("found with no PATH")
	}
}

func TestShort(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"": "", "0123abc": "0123abc", "0123456789abcdef": "0123456789"} {
		if got := Short(in); got != want {
			t.Errorf("Short(%q) = %q, want %q", in, got, want)
		}
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
