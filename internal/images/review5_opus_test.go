package images

import (
	"bytes"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// A docker that answers "No such image" (ErrNoImage, an answer its caller acts on) passes on what
// else it said as a docker that answers does (report.Logger.Settle): sudo's warning and the door's
// client's proven warning, never dropped with Docker's own words, which are the answer and go no
// further. Only Docker's words answer so: a line the door's client proved is devopsy's failure.
//
// Review round 5, a bug: dockerAnswer tells ErrNoImage by h.Text(), every byte held, proven lines
// included, and returns before Settle, so whatever was said beside Docker's "No such image" is
// dropped, while the same words beside an answer pass on (TestDockerAnswerPassesItsWordsOn).
// Every check of an image that may be gone (images.go, hold.go, restore.go) takes this path: a
// project user's server whose sudo warns, or a door that warns, loses that line on each.
//
// Not parallel: it sets report's default logger.
func TestReview5NoSuchImagePassesItsOtherWordsOn(t *testing.T) {
	old := report.Default()
	defer report.SetDefault(old)
	var said bytes.Buffer
	report.SetDefault(report.New(&said, false, 0))
	docker := filepath.Join(t.TempDir(), "docker")
	if err := testfile.Write(docker, []byte(`#!/bin/sh
echo "sudo: unable to resolve host vm1" >&2
[ -z "${`+report.ProofEnv+`:-}" ] || printf '\036%s:%s\037%s\n' "$`+report.ProofEnv+`" "devopsy: warning: W0001: deprecated" "$`+report.ProofEnv+`" >&2
echo "Error: No such image: app:1" >&2
exit 1
`), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := dockerAnswer(exec.Command(docker), true)
	if !errors.Is(err, ErrNoImage) {
		t.Fatalf("an image Docker has not: %v", err)
	}
	for _, line := range []string{"sudo: unable to resolve host vm1\n", "devopsy: warning: W0001: deprecated\n"} {
		if !strings.Contains(said.String(), line) {
			t.Errorf("dropped %q beside No such image, said:\n%s", line, said.String())
		}
	}
	if strings.Contains(said.String(), "No such image") {
		t.Errorf("Docker's answer said on:\n%s", said.String())
	}
	if err := testfile.Write(docker, []byte(`#!/bin/sh
printf '\036%s:%s\037%s\n' "$`+report.ProofEnv+`" "devopsy: error: No such image: app:1" "$`+report.ProofEnv+`" >&2
exit 1
`), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := dockerAnswer(exec.Command(docker), true); errors.Is(err, ErrNoImage) || !strings.Contains(report.OneLine(err), "No such image") {
		t.Errorf("a line the door's client proved answered as Docker's: %v", err)
	}
}

// refusedTag is a Docker whose every tag fails with err.
type refusedTag struct {
	*fakeDocker
	err error
}

func (d refusedTag) Tag(src, dst string) error { return d.err }

// A held devopsy's error line (report.Said: the door's refusal of a project user's docker tag) is
// the one error, said once however many of the set's messages wrap it: a record whose own
// bookmark the door refused says the door's line once.
//
// Review round 5, a bug: Logger.Words replays the Held each time an error holding it is said, and
// keepIn says the refused bookmark (an error, the Said replayed) then returns the same error,
// which writeHeld says again ("could not record the images of ...", replayed again), and Record
// returns it once more for its caller to say, a third time on a server. The door's one error
// reads as two or three, each proven as devopsy's own.
func TestReview5ARefusedBookmarkSaysTheDoorsLineOnce(t *testing.T) {
	t.Parallel()
	const token = "f0123456789abcde0123456789abcde0"
	const line = "devopsy: error: refused: a tag of another project's image"
	h := &report.Held{}
	r := report.NewProofReader(h).Token(token)
	for _, f := range report.Frames(token, line, false) {
		_, _ = r.Write(f)
	}
	r.Flush()
	d := newFake()
	var out bytes.Buffer
	e := newRecEnv(t, d, "app-prod", ModeImage, &out)
	local := Service{Name: "local", Ref: "local-app", NeverPull: true}
	d.pull(local.Ref, "sha256:l1")
	id := e.release(local)
	e.set.Docker = refusedTag{d, &report.Said{Held: h, Err: errors.New("exit status 1")}}
	if err := e.set.Record(e.rel(id), ""); err == nil {
		t.Fatal("the record went through a refused own bookmark")
	}
	if n := strings.Count(out.String(), line+"\n"); n != 1 {
		t.Errorf("the door's line said %d times:\n%s", n, out.String())
	}
}
