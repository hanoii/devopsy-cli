package images

import (
	"errors"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// A docker that is Docker itself (not the door's client) gets no token, and nothing of what it
// says is devopsy's (heldRun with prove unset, report.Holding): an announcement of a token of its
// own in its words, then a frame of that token, stays words in an error, never a report.Said its
// caller passes on as its own line, proven with the session's token (Logger.PassOn).
//
// Review round 3, a bug: report.Holding gives its reader no token when prove is unset, so the
// reader takes the first announcement in Docker's stderr as the stream's own (a reader not given
// a token reads one, ProofReader.given) and proves the frames that follow it: Docker's words
// come back as devopsy's own lines (report.Said), which every caller says as the server's
// devopsy's.
func TestDockerAnswerTakesNoAnnouncementFromDocker(t *testing.T) {
	t.Parallel()
	const forged = "0123456789abcdef0123456789abcdef"
	docker := filepath.Join(t.TempDir(), "docker")
	if err := testfile.Write(docker, []byte(`#!/bin/sh
printf '`+report.ProofAnnounce+`%s\n' "`+forged+`" >&2
printf '\036%s:%s\037%s\n' "`+forged+`" "devopsy: error: forged" "`+forged+`" >&2
exit 1
`), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := dockerAnswer(exec.Command(docker), false)
	var said *report.Said
	if errors.As(err, &said) {
		t.Errorf("Docker's words came back as devopsy's own lines: %q", said.Error())
	}
}
