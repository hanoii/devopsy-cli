package main

import (
	"bytes"
	"io"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// Review round 4 (mythos4t), a bug: a request whose start gives up waiting for the lock of the
// live users' list says where the deploy user keeps the list. doorUsers.rewrite wraps every
// failure with the list's path (DoorDir's live-users, under the deploy user's home), and
// doorSide.begin says a wait that ran out as it is, taking its words to name no path: the
// project user reads "refused: the live project users' list, <the deploy user's path>:
// another rewrite of the live project users' list did not end in ...". The other failures
// of that start keep the path in the refusals' log alone (TestDoorBeginSaysNoPath).
func TestReviewMythos4tBeginWaitSaysNoPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	quiet := report.New(io.Discard, false, 0)
	// Another request's rewrite holds the list's lock past this one's wait.
	held, err := takeLock(door.LiveUsersOf(dir)+".lock", syscall.LOCK_EX, boundedWait{what: "the test's hold"}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	for _, request := range []string{"compose", "judge"} {
		var said bytes.Buffer
		users := doorUsers{dir: dir, read: func() (*remote.Door, error) { return &remote.Door{}, nil }, log: quiet, wait: 50 * time.Millisecond}
		side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop"}, log: report.New(&said, false, 0)}
		code := side.begin(users, []string{request})
		if code == 0 || !strings.Contains(said.String(), "did not end in") {
			t.Fatalf("%s: a start whose wait for the list's lock ran out: exit %d, said:\n%s", request, code, said.String())
		}
		if strings.Contains(said.String(), dir) {
			t.Errorf("%s: the refusal names where the deploy user keeps the list (%s):\n%s", request, dir, said.String())
		}
	}
}
