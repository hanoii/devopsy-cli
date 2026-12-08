package images

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// RolledBackFile marks the release a rollback left: like a failed one,
// it never counts toward keep and is never rolled back to, and goes with
// pruning once older than the oldest release kept; its log stays until
// then.
const RolledBackFile = "devopsy-rolled-back"

// release is one of an environment's releases and its state.
type release struct {
	id                                             string
	current, failed, fetching, pending, rolledBack bool
}

// live says whether it went live and stayed: what keep counts and a
// rollback goes to. One still marked fetching waits for its recovery,
// one pending never went live.
func (r release) live() bool { return !r.failed && !r.fetching && !r.pending && !r.rolledBack }

// releases are base's releases, newest first (ids are UTC seconds), an
// upload under way (.tmp) aside.
func releases(base string) []release {
	entries, _ := os.ReadDir(filepath.Join(base, "releases"))
	cur, _ := os.Readlink(filepath.Join(base, "current"))
	var rs []release
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || strings.HasSuffix(id, ".tmp") {
			continue
		}
		dir := filepath.Join(base, "releases", id)
		rs = append(rs, release{
			id:         id,
			current:    cur == filepath.Join("releases", id, codeDir),
			failed:     exists(filepath.Join(dir, failedFile)),
			fetching:   exists(filepath.Join(dir, FetchingFile)),
			pending:    exists(filepath.Join(dir, PendingFile)),
			rolledBack: exists(filepath.Join(dir, RolledBackFile)),
		})
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].id > rs[j].id })
	return rs
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ToPrune are the releases pruning removes, keeping keep: every one older
// than the keep-th live release, newest first, but the current one and
// one still marked fetching (its images have no listing until its
// recovery). Failed and rolled-back releases newer than it stay, with
// their logs. Nothing while fewer than keep went live.
func ToPrune(base string, keep int) []string {
	rs := releases(base)
	oldest, n := -1, 0
	for i, r := range rs {
		if r.live() {
			if n++; n == keep {
				oldest = i
				break
			}
		}
	}
	if oldest < 0 {
		return nil
	}
	var ids []string
	for _, r := range rs[oldest+1:] {
		if !r.current && !r.fetching {
			ids = append(ids, r.id)
		}
	}
	return ids
}

// RollbackTarget is the release a rollback goes to: the newest live one
// older than the current release; "" without one.
func RollbackTarget(base string) string {
	found := false
	for _, r := range releases(base) {
		switch {
		case r.current:
			found = true
		case found && r.live():
			return r.id
		}
	}
	return ""
}

// RolledBackAbove is the newest release newer than base's current one that a rollback left,
// "" for none: what a rollback with no release to go to names, the newer one being there.
func RolledBackAbove(base string) string {
	for _, r := range releases(base) {
		if r.current {
			return ""
		}
		if r.rolledBack {
			return r.id
		}
	}
	return ""
}

// RemoveReleases removes releases by id, each with its images (Remove),
// then its directory. Every id is checked first: one gone, or the
// current one, refuses them all; with goneOK, one gone meanwhile (taken
// by a pruning: --releases remove failed) is passed over. A release whose images Docker could not
// finish removing stays, for the next removal; quiet (pruning) says each release as pruned,
// and the images it kept at debug alone. A refusal is ErrRefused, nothing removed; went is
// told each id once its release is gone.
func (s *Set) RemoveReleases(base string, ids []string, quiet, goneOK bool, went func(id string)) error {
	rs := map[string]release{}
	for _, r := range releases(base) {
		rs[r.id] = r
	}
	// A refusal is the removal's one error, its outcome after it; a pruning's goes on, a warning.
	refuse := func(why string) error {
		if quiet {
			s.say(report.WarnLevel, "%s: nothing pruned", why)
		} else {
			s.say(report.ErrorLevel, "%s", why)
			s.say(report.InfoLevel, "nothing removed")
		}
		return fmt.Errorf("%s: %w", why, ErrRefused)
	}
	for _, id := range ids {
		r, ok := rs[id]
		if !ok && goneOK {
			continue
		}
		if !ok {
			return refuse("release " + id + " is gone")
		}
		if r.current {
			return refuse("release " + id + " is current")
		}
	}
	var failed []string
	rm := s.Removal()
	rm.quiet = quiet
	defer rm.Done()
	for _, id := range ids {
		if _, ok := rs[id]; !ok {
			s.say(report.InfoLevel, "release %s is gone already", id)
			continue
		}
		dir := filepath.Join(base, "releases", id)
		if err := rm.Remove(dir); err != nil {
			s.SayRemoveFailed(id, err)
			failed = append(failed, id)
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			s.say(report.ErrorLevel, "could not remove release %s: %v", id, err)
			failed = append(failed, id)
			continue
		}
		went(id)
		if quiet {
			s.say(report.InfoLevel, "pruned release %s", id)
		} else {
			s.say(report.InfoLevel, "removed release %s", id)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("releases %s stay", strings.Join(failed, " "))
	}
	return nil
}

// SayRemoveFailed says that release id's images could not all be removed (err), the one message
// of every removal, the release kept for the next.
func (s *Set) SayRemoveFailed(id string, err error) {
	s.say(report.ErrorLevel, "the images of %s could not all be removed (%v): the release stays for the next removal", id, err)
}
