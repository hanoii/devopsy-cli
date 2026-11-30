package images

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// refusingPulls is a Docker whose pulls fail with err: a project user's docker the door,
// refusing in devopsy's own lines.
type refusingPulls struct {
	*fakeDocker
	err error
}

func (d refusingPulls) Pull(string) error { return d.err }

// Review round 4 (mythos4t), a bug: three places in the images still fold an error docker gave
// in devopsy's own lines (report.Said: a project user's docker the door, its code for the
// admin) into a line of their own, the code no longer first and a line holding devopsy's
// prefix twice, where Set.say passes such lines on as said: they take the error's text
// (err.Error()) and never reach Set.say with the error itself. A name docker refused to remove
// (leftAdd), a held image gone whose pull by digest is refused (holdOn, its detail), and
// --status' listing of the containers (StatusLines); landing.go's "could not be pulled by its
// digest" joins the text the same way.
func TestReviewMythos4tImagesFoldTheDoorsLines(t *testing.T) {
	t.Parallel()
	lines := "devopsy: error: W0014: the server's settings for project users do not read\ndevopsy: | report W0014 to the server's admin"
	said := &report.Said{Lines: lines}
	// folded says whether a line of text holds devopsy's prefix past its start: one of
	// devopsy's lines inside another.
	folded := func(text string) bool {
		for _, l := range strings.Split(text, "\n") {
			if strings.Contains(strings.TrimPrefix(l, report.Prefix), report.Prefix) {
				return true
			}
		}
		return false
	}

	var out bytes.Buffer
	s := &Set{Docker: newFake(), Name: "shop-prod", Out: &out, Left: filepath.Join(t.TempDir(), "left")}
	s.leftAdd("mariadb:11", "sha256:1", "1", said)
	if !strings.HasPrefix(out.String(), lines+"\n") || folded(out.String()) {
		t.Errorf("a name docker refused to remove, said:\n%s", out.String())
	}

	out.Reset()
	s = &Set{Docker: refusingPulls{newFake(), said}, Name: "shop-prod", Out: &out}
	if _, _, err := s.holdOn(entry{Service: "db", Ref: "mariadb:11"}, hold{}, entry{Service: "db", Kind: KindPulled, Digest: "mariadb@sha256:abc"}, "", nil); err == nil {
		t.Fatalf("a held image gone whose pull is refused was held, said:\n%s", out.String())
	}
	if !strings.HasPrefix(out.String(), lines+"\n") || folded(out.String()) {
		t.Errorf("a held image gone whose pull is refused, said:\n%s", out.String())
	}

	for _, l := range StatusLines(&fakeDocker{containersErr: said}, "shop-prod", t.TempDir()) {
		if strings.Contains(l.Text, report.Prefix) {
			t.Errorf("--status' line of a listing the door refused holds the door's lines: %q", l.Text)
		}
	}
}
