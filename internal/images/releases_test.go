package images

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// layout writes releases under base: each id, with markers by suffix
// (f failed, b rolled back, x fetching, p pending), current pointing at
// cur.
func layout(t *testing.T, cur string, ids ...string) string {
	t.Helper()
	base := filepath.Join(t.TempDir(), "app", "prod")
	for _, spec := range ids {
		id := strings.TrimRight(spec, "fbxp")
		dir := filepath.Join(base, "releases", id)
		if err := os.MkdirAll(filepath.Join(dir, codeDir), 0o755); err != nil {
			t.Fatal(err)
		}
		for mark, file := range map[string]string{"f": failedFile, "b": RolledBackFile, "x": FetchingFile, "p": PendingFile} {
			if strings.Contains(spec[len(id):], mark) {
				if err := os.WriteFile(filepath.Join(dir, file), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if err := os.MkdirAll(filepath.Join(base, "releases", "9.tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("releases", cur, codeDir), filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	return base
}

// Pruning keeps the keep newest live releases: failed and rolled-back
// ones never count, and stay while newer than the oldest kept; current
// and a release still fetching always stay.
func TestToPrune(t *testing.T) {
	t.Parallel()
	base := layout(t, "5", "1", "2f", "3", "4b", "5", "6x", "7")
	if got := ToPrune(base, 2); !slices.Equal(got, []string{"4", "3", "2", "1"}) {
		t.Errorf("keep 2: %v", got)
	}
	if got := ToPrune(base, 3); !slices.Equal(got, []string{"2", "1"}) {
		t.Errorf("keep 3: %v", got)
	}
	if got := ToPrune(base, 5); got != nil {
		t.Errorf("fewer live than keep: %v", got)
	}
	// A pending one (never made current) counts as a failed one does:
	// never toward keep, kept while newer than the oldest kept.
	base = layout(t, "5", "1", "3", "4p", "5")
	if got := ToPrune(base, 2); !slices.Equal(got, []string{"1"}) {
		t.Errorf("pending: %v", got)
	}
	// After a rollback from 3 to 2, 3 is rolled back: kept, but never
	// counted, so 1 stays as the next rollback's target.
	base = layout(t, "2", "1", "2", "3b")
	if got := ToPrune(base, 2); got != nil {
		t.Errorf("after a rollback: %v", got)
	}
}

func TestRollbackTarget(t *testing.T) {
	t.Parallel()
	if got := RollbackTarget(layout(t, "5", "1", "2", "3f", "4b", "4p", "5", "6")); got != "2" {
		t.Errorf("target %q, want 2", got)
	}
	if got := RollbackTarget(layout(t, "1", "1", "2b")); got != "" {
		t.Errorf("target %q, want none", got)
	}
	// What a rollback with nowhere to go names: the newest rolled-back release above current.
	if got := RolledBackAbove(layout(t, "1", "1", "2b", "3b")); got != "3" {
		t.Errorf("rolled back above %q, want 3", got)
	}
	if got := RolledBackAbove(layout(t, "2", "1", "2")); got != "" {
		t.Errorf("rolled back above %q, want none", got)
	}
}

// Every id is checked before anything goes, one gone or current refused (ErrRefused), said as
// one error and its outcome; then each with its images, each told once it went.
func TestRemoveReleases(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	s := &Set{Docker: d, Name: "app-prod", Left: filepath.Join(t.TempDir(), LeftFile), Out: &out}
	base := layout(t, "3", "1", "2", "3")
	for _, ids := range [][]string{{"1", "3"}, {"1", "8"}} {
		out.Reset()
		if err := s.RemoveReleases(base, ids, false, false, func(id string) { t.Errorf("%s went", id) }); !errors.Is(err, ErrRefused) || !exists(filepath.Join(base, "releases", "1")) {
			t.Errorf("%v: not refused (%v)\n%s", ids, err, out.String())
		}
		// One error, the refusal's, its outcome after it.
		if strings.Count(out.String(), "devopsy: error: ") != 1 || !strings.HasSuffix(out.String(), "devopsy: nothing removed\n") {
			t.Errorf("%v: said\n%s", ids, out.String())
		}
	}
	var went []string
	if err := s.RemoveReleases(base, []string{"1", "2"}, false, false, func(id string) { went = append(went, id) }); err != nil || exists(filepath.Join(base, "releases", "1")) || !strings.Contains(out.String(), "removed release 2") || strings.Join(went, " ") != "1 2" {
		t.Errorf("remove (%v), went %v\n%s", err, went, out.String())
	}
	// failed's ids, one taken by a pruning meanwhile: passed over.
	base = layout(t, "3", "1", "2", "3")
	if err := s.RemoveReleases(base, []string{"8", "2"}, false, true, func(string) {}); err != nil || exists(filepath.Join(base, "releases", "2")) {
		t.Errorf("gone ok (%v)\n%s", err, out.String())
	}
}
