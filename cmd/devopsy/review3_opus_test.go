package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// What the door proved of an ask for a line (its wait for the project's turn) is said as the
// asking devopsy's own line, as every line another devopsy proved is passed on
// (report.Logger.PassOn): masked, teed, painted and proven as the caller's Say, so at a terminal
// with color it reads as the caller's other info lines do.
//
// Found in review 3 (kept failing until fixed): doorAsked passes the door's lines past the
// caller's Logger (report.PassingOn on its writer, proverOf), so a caller writing with color
// (a project user's devopsy at a terminal on the server, a -t session's) says the wait unpainted,
// and none of the Logger's mask, tee or ending of a server's unended row (speak) reach it.
//
// Not parallel: it sets PATH and the default logger.
func TestReview3OpusAnAsksWaitIsSaidAsTheCallersOwnLine(t *testing.T) {
	bin := t.TempDir()
	proved := filepath.Join(bin, "proved")
	const notice = "devopsy: waiting for another request's write to the server's activity log, up to 1 second"
	write(t, proved, notice+"\n", 0o644)
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\ncat >/dev/null\n"+doorSays(proved)+"exit 0\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := report.Default()
	defer report.SetDefault(old)
	var said strings.Builder
	report.SetDefault(report.New(&said, true, 0))
	if err := askActivity([]byte(`{"kind":"switch","phase":"note","env":"shop/prod"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if want := report.PaintOwn(notice) + "\n"; said.String() != want {
		t.Errorf("the door's wait said as %q, want the caller's own line, %q", said.String(), want)
	}
}
