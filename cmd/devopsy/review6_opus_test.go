package main

import (
	"context"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// A clone's directory the door refused (cloneDirReady) turns reflinks off, and the command goes
// on past it: a sync copies from the stopped data instead (cloneCheck), a snapshot's take mirrors
// or copies with its services stopped (takeCopy). A command that goes on past a held devopsy's
// error line says it as a warning, only its level's tag changed (report.goingOn), and a refusal in
// the door's other words (doorWords) as a warning too: an error means the command fails.
//
// Review round 6, a bug (round 5's fix 46ef6ce left this site): reflinks says the refusal through
// sayDoorRefusal, at the error level, then returns false, and its callers go on. A sync or a take
// that then succeeds has said an error, proven as the server's devopsy's own, and the operator's
// session counts it (ErrorSeen), so a later failure of the operator's own reads as said above.
// Round 5 moved the entries ask's refusal (dockerCompose) to SayErr at the warning level and left
// this one at the error level.
//
// Not parallel: it sets PATH and report's default logger.
func TestReview6ReflinksSaysTheDoorsRefusalAsAWarning(t *testing.T) {
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this machine's Docker socket is writable: every user here reaches Docker")
	}
	bin, dir := t.TempDir(), t.TempDir()
	write(t, filepath.Join(bin, "said"), "devopsy: error: W0014: the server's settings for project users do not read\n", 0o644)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	old := report.Default()
	defer report.SetDefault(old)
	var said strings.Builder
	report.SetDefault(report.New(&said, false, 0))
	d := dataSet{mnt: dir, entries: []string{"files"}}
	for _, c := range []struct {
		name, sudo, want string
	}{
		{"the door's proven error line", "#!/bin/sh\n" + doorSays(filepath.Join(bin, "said")) + "exit 2\n",
			"devopsy: warning: W0014: the server's settings for project users do not read\n"},
		{"the door's other words", "#!/bin/sh\necho 'refused: no such project' >&2\nexit 2\n",
			"devopsy: warning: the door refused: refused: no such project\n"},
	} {
		said.Reset()
		write(t, filepath.Join(bin, "sudo"), c.sudo, 0o755)
		if reflinks(context.Background(), container{}, filepath.Join(dir, "clone"), d) {
			t.Fatalf("%s: reflinks into a directory the door refused", c.name)
		}
		if said.String() != c.want {
			t.Errorf("%s, reflinks going on said:\n%s\nwant:\n%s", c.name, said.String(), c.want)
		}
	}
}
