package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The admin's warning for a rotated file it could not read names the adm group only where adm
// can be why (unreadBy): a file of adm's that adm reads, read by a process not in adm. A file
// whose mode was changed by hand, or one read by a process already in adm (a damaged .gz), gets
// no adm hint. The test's own group stands in for adm.
func TestTheAdmHintOnlyWhereAdmCanBeWhy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "activity.log.2.gz"), "", 0o640)
	write(t, filepath.Join(dir, "activity.log.3.gz"), "", 0o600)
	adm := os.Getegid()
	for _, c := range []struct {
		what   string
		groups []int
		file   string
		want   bool
	}{
		{"not in adm, a file adm reads", nil, "activity.log.2.gz", true},
		{"in adm already", []int{adm}, "activity.log.2.gz", false},
		{"its mode changed by hand", nil, "activity.log.3.gz", false},
		{"gone", nil, "activity.log.4.gz", false},
	} {
		if got := unreadBy(adm, c.groups, dir, []string{c.file}); got != c.want {
			t.Errorf("%s: the adm hint %v, want %v", c.what, got, c.want)
		}
	}
}
