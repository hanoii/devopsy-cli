package images

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// refusedInspect is a Docker whose inspect of the image id fails with err: a project user's docker
// the door's client, refusing in devopsy's own lines (report.Said).
type refusedInspect struct {
	*fakeDocker
	id  string
	err error
}

func (d refusedInspect) ID(ref string) (string, error) {
	if ref == d.id {
		return "", d.err
	}
	return d.fakeDocker.ID(ref)
}

// A held devopsy's error line in an error a caller drops and goes on past is said as a warning,
// never dropped: a record whose check of an image the door refused goes on to bookmark it says
// the door's line once, as a warning (report.Logger.GoesOn).
//
// Review round 6, a bug (round 5's fix 46ef6ce applied at five sites, its rule written for every
// one): keepIn checks each image by id (images.go, `s.Docker.ID(e.ID)`) and acts on ErrNoImage
// alone, so a report.Said from the door's client is dropped unsaid and the record goes on. The
// same drop is at every presence check that reads only err == nil or ErrNoImage (keepIn's old
// bookmarks and digests, its tags, fetch.go, restore.go, hold.go, landing.go, sync.go): what the
// door proved there, a code for the admin among it, is never said. internals/sessions.md says a
// caller that drops such an error says it through Logger.GoesOn.
func TestReview6ADroppedHeldErrorIsSaid(t *testing.T) {
	t.Parallel()
	const token = "f0123456789abcde0123456789abcde1"
	const line = "W0014: the server's settings for project users do not read"
	h := &report.Held{}
	r := report.NewProofReader(h).Token(token)
	for _, f := range report.Frames(token, "devopsy: error: "+line, false) {
		_, _ = r.Write(f)
	}
	r.Flush()
	d := newFake()
	var out bytes.Buffer
	e := newRecEnv(t, d, "app-prod", ModeImage, &out)
	local := Service{Name: "local", Ref: "local-app", NeverPull: true}
	d.pull(local.Ref, "sha256:l1")
	id := e.release(local)
	e.set.Docker = refusedInspect{d, "sha256:l1", &report.Said{Held: h, Err: errors.New("exit status 2")}}
	err := e.set.Record(e.rel(id), "")
	if n := strings.Count(out.String(), "devopsy: warning: "+line+"\n") + strings.Count(out.String(), "devopsy: error: "+line+"\n"); n != 1 {
		t.Errorf("the door's line said %d times (the record: %v):\n%s", n, err, out.String())
	}
}
