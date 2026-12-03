package complete

import (
	"slices"
	"testing"
)

// Review round 2 (Mythos), bug: --activity's completion offers --since, --json and the borders'
// flags, never --follow, which the branch added to the flag, its help and its docs: the words
// after --activity are listed by hand here (activityWords), apart from cli.Flags' Args, and the
// new one was left out. Offered on a server's and an environment's address alike, until given.
func TestReview2ActivityOffersFollow(t *testing.T) {
	t.Parallel()
	for _, help := range []bool{false, true} {
		if got := values(activityWords([]string{"--activity", ""}, "", help)); !slices.Contains(got, "--follow") {
			t.Errorf("after --activity (help %v), offered %q: no --follow", help, got)
		}
		if got := values(activityWords([]string{"--activity", "--since", "7d", "--fo"}, "--fo", help)); !slices.Equal(got, []string{"--follow"}) {
			t.Errorf("after --activity --since 7d --fo (help %v), offered %q, want --follow", help, got)
		}
		if got := values(activityWords([]string{"--activity", "--follow", ""}, "", help)); slices.Contains(got, "--follow") {
			t.Errorf("after --activity --follow (help %v), offered %q: --follow again", help, got)
		}
	}
}
