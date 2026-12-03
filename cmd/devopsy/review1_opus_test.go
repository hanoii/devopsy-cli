package main

import (
	"strings"
	"testing"
)

// A step's line that moves the cursor up redraws only another program's lines: devopsy's own
// lines before it stay in the session's log, a warning among them, and the line naming the
// release still picks the release the log is saved beside.
//
// Review round 1, a bug: redraw drops the lines before a cursor-up whoever wrote them, so a
// step printing "\x1b[99A" erases every line of devopsy's above it from the session's log (an
// error or a warning included), and a rollback's log is saved nowhere, its "rolling back to"
// line gone (ownMatch finds none, and save returns).
func TestReleaseLogRedrawKeepsDevopsysLines(t *testing.T) {
	t.Parallel()
	l := &releaseLog{}
	l.Proven("devopsy: rolling back to 22222222222222")
	l.Proven("devopsy: warning: the release's image is held")
	_, _ = l.Write([]byte("\x1b[99Astep output\n"))
	text := string(l.Text())
	for _, want := range []string{"=devopsy: rolling back to 22222222222222\n", "=devopsy: warning: the release's image is held\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("a step's redraw dropped %q from the log:\n%s", want, text)
		}
	}
	if id := l.ownMatch(rollingBackTo); id != "22222222222222" {
		t.Errorf("the release the log goes beside: %q, want 22222222222222", id)
	}
}
