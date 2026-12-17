package remote

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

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
