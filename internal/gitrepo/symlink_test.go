package gitrepo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Bug (review round 1): In walks the directory's path as given, while git, run in that
// directory, finds its repository from the physical path (getcwd). devopsy's cwd is
// os.Getwd, which keeps $PWD's symlinks, so a project reached through a symlink is judged
// by the wrong parents: a link to a repository's subdirectory reads as in no repository
// (build mode refuses with "in no git repository" and a git init fix, image mode releases
// with no commit), and a link from inside a repository (a home directory kept in git) to a
// directory in none reads as a repository where git then fails, refusing the release.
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
