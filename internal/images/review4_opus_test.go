package images

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// The door's client (a project user's docker) refused, its stderr holding a line it proved (the
// door's refusal, a code for the admin first) and other words (sudo's warning): said, the proven
// line stays a line of its own, its code first, as a quiet ask's refusal keeps it (heldRefusal)
// and a failed compose config's (composeFailed), and the other words show too.
//
// Review round 4, a bug: dockerAnswer makes a report.Said only when every line was proven, and
// otherwise folds all of the held text into one error, the proven lines among the words: the
// door's code line is said as a detail of an error that starts with sudo's warning
// ("devopsy: | devopsy: error: ..."), its code no longer the first line. Three handlers of a held
// devopsy's failure (dockerAnswer, heldRefusal, composeFailed) each split own and other lines
// their own way.
func TestDockerAnswerKeepsTheDoorsLineAmongOtherWords(t *testing.T) {
	t.Parallel()
	const warning = "sudo: unable to resolve host vm1: Name or service not known"
	code := report.Line(report.ErrorLevel, "E0001 the door refused it")
	docker := filepath.Join(t.TempDir(), "docker")
	if err := testfile.Write(docker, []byte(`#!/bin/sh
echo '`+warning+`' >&2
printf '\036%s:%s\037%s\n' "$`+report.ProofEnv+`" '`+code+`' "$`+report.ProofEnv+`" >&2
exit 1
`), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := dockerAnswer(exec.Command(docker), true)
	if err == nil {
		t.Fatal("the refusal came back as an answer")
	}
	var out bytes.Buffer
	report.New(&out, false, 0).Fail(err)
	lines := strings.Split(out.String(), "\n")
	own := false
	for _, l := range lines {
		own = own || l == code
	}
	if !own || !strings.Contains(out.String(), warning) {
		t.Errorf("the door's proven line is not a line of its own, or sudo's warning is gone:\n%s", out.String())
	}
}
