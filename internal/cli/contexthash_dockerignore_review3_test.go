package cli

import (
	"strings"
	"testing"
)

// BUG (review round 3): committedFile takes whatever HEAD holds at a path for a file. rev-parse
// --verify --quiet HEAD:<path> answers for a tree (a directory named .dockerignore, or
// <Dockerfile>.dockerignore) and for a submodule's commit as it does for a blob, and cat-file
// blob then fails on that id, so --context-hash fails with "git cat-file failed", git's "bad
// file" under it. Before the branch such a path was no dockerignore (cat-file blob HEAD:<path>
// failed and the file was skipped) and the hash covered the directory's files, which is the
// context Docker builds: buildx reads no patterns from a directory and sends its files. A
// project that got a hash at every commit gets an error instead, with words that name no cause.
// A file HEAD holds is a blob; anything else at the path is no file.
func TestContextHashADockerignoreThatIsADirectory(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		".devopsy/compose.yaml": hashCompose,
		".devopsy/Dockerfile":   "FROM busybox\nCOPY . /app\n",
		"index.php":             "<?php\n",
	}
	plain := newGitRepo(t, files).hash()
	files[".dockerignore/notes.txt"] = "no patterns: a directory\n"
	r := newGitRepo(t, files)
	got, err := r.hashErr("")
	if err != nil {
		t.Fatalf("a directory named .dockerignore: %v", err)
	}
	// Its files are in the context, as any directory's.
	if got == plain {
		t.Errorf("the directory's files are not in the hash: %s", got)
	}

	// A submodule's commit at the path is no file either.
	delete(files, ".dockerignore/notes.txt")
	g := newGitRepo(t, files)
	g.git("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",.dockerignore")
	g.git("commit", "-qm", "a submodule")
	if _, err := g.hashErr(""); err != nil {
		t.Errorf("a submodule at .dockerignore: %v", err)
	}
}
