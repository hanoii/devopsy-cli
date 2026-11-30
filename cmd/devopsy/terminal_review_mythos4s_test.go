package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// Bug (review round 4, mythos4s): --log at a terminal breaks a line in two rows every 32 KiB.
// printServers hands the stream the log in parts of 32 KiB cut wherever the byte falls, and a
// stream starts a new marked row at each write's first cell (it never goes on with a row on
// trust), so the line each cut falls in shows as two rows, its second half without the log's
// indentation. The log is in hand whole: a part cut at its last newline breaks none.
func TestLogAtATerminalKeepsEachLineOnARow(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	id := strings.TrimPrefix(s.current("prod"), "releases/")
	log := filepath.Join(s.root, "shop", "prod", "releases", id, remote.LogFile)
	var lines strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&lines, "2026-10-17 10:00:00 line %d of the build, with words enough to fill a row END\n", i)
	}
	f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(lines.String()); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, code := atTerminalRun(t, s, "", "@prod", "--log")
	out = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]|\r`).ReplaceAllString(out, "")
	whole, broken := 0, []string{}
	for _, row := range strings.Split(out, "\n") {
		switch {
		case !strings.Contains(row, "of the build") && !strings.Contains(row, "END"):
		case regexp.MustCompile(`^@one: .*line [0-9]+ of the build, with words enough to fill a row END$`).MatchString(row):
			whole++
		default:
			broken = append(broken, row)
		}
	}
	if code != 0 || whole != 2000 || len(broken) > 0 {
		t.Errorf("--log at a terminal (%d): %d of 2000 lines whole, %d rows of a line broken, the first: %q", code, whole, len(broken), broken[:min(len(broken), 4)])
	}
}

// Bug (review round 4, mythos4s): the tests' docker has no case for the container of a restore's
// look (devopsy-snapshot-...-look, unzstd's), so the look falls into the copies' case, which
// runs mkdir -p "$dst/$d" with no dst: "mkdir: cannot create directory '/sh': Permission
// denied" on the session's stderr (as root it would make /sh on the machine that runs the
// tests), the look ends 1 before it read a tar, and no test can tell a look that completed: the
// restore says the difference a second time, where a real server's says it once, before the
// question.
func TestRestoreLookReadsTheTarsAtATerminal(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, "shared", ".env"), "DB_PASSWORD=old\n", 0o600)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	write(t, filepath.Join(base, "shared", ".env"), "DB_PASSWORD=new\n", 0o600)
	out, code = atTerminalRun(t, s, "shop/prod\n", "@prod", "--snapshots", "restore", m[1])
	if code != 0 || strings.Contains(out, "mkdir:") || strings.Contains(out, "cannot create directory") {
		t.Errorf("the look's container runs the copies' case of the tests' docker (%d):\n%s", code, out)
	}
	if n := strings.Count(out, "the snapshot's shared/.env differs from the environment's in DB_PASSWORD"); n != 1 {
		t.Errorf("a look that completed spares the restore saying the difference again: said %d times:\n%s", n, out)
	}
}

// Bug (review round 4, mythos4s): the rebase onto main left this branch's own messages out of
// main's rule that a message naming the environment typed names it as typed (targetRef): the
// warning of the names a copy left out says "@devopsy@vm2:dev" for an environment typed @dev,
// beside saidCopied, which says "@dev" of the same copy (the refusal of a holder naming another
// sync, in runSyncSession, names job.child.Address the same way).
func TestToolVarsLeftNamesTheChildAsTyped(t *testing.T) {
	t.Parallel()
	c := &remote.Target{Name: "dev", Typed: "dev", Address: "devopsy@vm2:dev", Host: "devopsy@vm2"}
	src := &remote.Target{Name: "prod", Address: "devopsy@vm1:prod", Host: "devopsy@vm1"}
	var out strings.Builder
	toolVarsLeft(c, src, []string{"DOCKER_HOST"}, report.New(&out, false, 0))
	if !strings.Contains(out.String(), "not copied into @dev\n") || strings.Contains(out.String(), "@devopsy@vm2:dev") {
		t.Errorf("the child typed @dev, named otherwise:\n%s", out.String())
	}
}
