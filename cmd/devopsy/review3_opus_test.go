package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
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

// An ask for a line announces its waits (Decided 134, docs/activity.md: the command says that
// it is waiting): the door's side of one waits, past its turn's, for the live users' list, which
// its start rewrites under that list's lock (doorSide.begin, doorUsers.rewrite) and every
// tenant's every request takes, bounded by the ask's 3 seconds.
//
// Found in review 3 (kept failing until fixed): askSaying silences the door's default logger for
// the whole ask and gives a logger back to the turn's wait alone (doorTurns.say), so a wait on the
// live users' list, said at once in any other request, goes unsaid in an ask: the caller waits up
// to the ask's bound in silence, its line then lost.
//
// Not parallel: it sets the default logger.
func TestReview3OpusAnAsksWaitForTheLiveUsersListIsSaid(t *testing.T) {
	old := report.Default()
	defer report.SetDefault(old)
	var said bytes.Buffer
	report.SetDefault(report.New(&said, false, 0))
	askSaying()
	u := testDoorUsers(t, map[string]remote.DoorUser{"devopsy-shop": {Project: "shop"}})
	// As runDoor's begin takes them in an ask (serverDoorUsers): the default logger, askSaying's.
	u.log, u.wait = report.Default(), 300*time.Millisecond
	write(t, door.ProjectIDFileOf(u.dir, "shop"), testProjectID+"\n", 0o600)
	held, err := pathlock.Take(door.LiveUsersOf(u.dir)+".lock", "", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := u.rewrite(); err == nil {
		t.Fatal("the rewrite went on beside another")
	}
	if !strings.Contains(said.String(), "waiting for another rewrite of the live project users' list") {
		t.Errorf("an ask's wait for the live users' list said nothing to its caller: %q", said.String())
	}
}
