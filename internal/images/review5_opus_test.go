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
// client's proven warning, never dropped with Docker's own words.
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
}
