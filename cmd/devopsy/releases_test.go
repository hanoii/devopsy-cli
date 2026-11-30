package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// failed takes failed, rolled-back and incomplete releases, but an
// incomplete one newer than current only by its id: its activation may
// not have started yet.
func TestChooseFailed(t *testing.T) {
	t.Parallel()
	rs := []remote.Release{
		{ID: "6", Incomplete: true},
		{ID: "5", Current: true},
		{ID: "4", Incomplete: true},
		{ID: "3", Failed: true},
		{ID: "2", RolledBack: true},
		{ID: "1"},
	}
	got, _, err := chooseReleases(&remote.Target{Name: "prod"}, rs, []string{"failed"}, true)
	var ids []string
	for _, r := range got {
		ids = append(ids, r.ID)
	}
	slices.Sort(ids)
	if err != nil || !slices.Equal(ids, []string{"2", "3", "4"}) {
		t.Errorf("failed: %v (%v)", ids, err)
	}
	if got, _, err := chooseReleases(&remote.Target{Name: "prod"}, rs, []string{"6"}, true); err != nil || len(got) != 1 || got[0].ID != "6" {
		t.Errorf("by id: %v (%v)", got, err)
	}
	// What failed leaves is said: the incomplete ones newer than current.
	if kept := keptNewer(rs); !slices.Equal(kept, []string{"6"}) {
		t.Errorf("kept: %v", kept)
	}
	// With none current, every incomplete one: none older than a current one to go.
	none := []remote.Release{{ID: "3", Incomplete: true}, {ID: "2", Failed: true}, {ID: "1", Incomplete: true}}
	if kept := keptNewer(none); !slices.Equal(kept, []string{"3", "1"}) {
		t.Errorf("kept with none current: %v", kept)
	}
	if got, _, err := chooseReleases(&remote.Target{Name: "prod"}, none, []string{"failed"}, true); err != nil || len(got) != 1 || got[0].ID != "2" {
		t.Errorf("failed with none current: %v (%v)", got, err)
	}
}

// A rollback with no release before the current one, right after a rollback, says the newer
// release is the one rolled back, which no rollback goes to again, and offers the release that
// goes forward.
func TestRollbackAfterARollback(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(readString(filepath.Join(s.dot, "config.yaml")), "  release: deploy\n", "  release: deploy\n  rollback: deploy\n", 1), 0o644)
	s.releaseProd(nil)
	s.releaseProd(nil)
	newer := strings.TrimPrefix(s.current("prod"), "releases/")
	if out, code := s.run(nil, "@prod", "--rollback"); code != 0 {
		t.Fatalf("rollback (%d):\n%s", code, out)
	}
	out, code := s.run(nil, "@prod", "--rollback")
	if code == 0 || !strings.Contains(out, "devopsy: error: no release before the current one\ndevopsy: | "+newer+", the newer one, was rolled back, and a rollback never goes to it again\n") ||
		!strings.Contains(out, "devopsy: | to go forward, release again:\ndevopsy: | $ devopsy @prod --release\n") {
		t.Errorf("a second rollback (%d):\n%s", code, out)
	}
}

// A rollback whose local before step fails changes nothing, said of the environment by its
// address as typed.
func TestRollbackBeforeStepFailsByItsAddress(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\n  rollback: {before: [local: halt], run: deploy}\nenvironments:\n  prod: {}\n", 0o644)
	write(t, filepath.Join(s.dot, "commands", "halt"), "#!/bin/sh\nexit 4\n", 0o755)
	s.releaseProd(nil)
	s.releaseProd(nil)
	out, code := s.run(nil, "@devopsy@one:prod", "--rollback")
	if code == 0 || !strings.Contains(out, "devopsy: error: a before step failed (4): nothing changed on @devopsy@one:prod\n") {
		t.Errorf("a rollback's local before step failing (%d):\n%s", code, out)
	}
}

// --releases remove failed without a terminal lists in its refusal what failed picks (the
// question's ReleasesGrid), beside its fix with --yes: the fix removes nothing unseen.
func TestReleasesRemoveRefusalListsThem(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	rels := filepath.Join(s.root, "shop", "prod", "releases")
	cur := strings.TrimPrefix(s.current("prod"), "releases/")
	ids := []string{"19990101000000", "19990102000000"}
	for _, id := range ids {
		if err := os.CopyFS(filepath.Join(rels, id), os.DirFS(filepath.Join(rels, cur))); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(rels, id, remote.FailedFile), "", 0o644)
	}
	out, code := s.run(nil, "@prod", "--releases", "remove", "failed")
	if code == 0 || !strings.Contains(out, "$ devopsy @prod --releases remove failed --yes\n") {
		t.Fatalf("no-terminal refusal (%d):\n%s", code, out)
	}
	for _, id := range ids {
		if !strings.Contains(out, id) {
			t.Errorf("the refusal offers --yes without naming release %s, which it removes:\n%s", id, out)
		}
	}
}
