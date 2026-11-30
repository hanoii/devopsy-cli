package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// Review round 4 (opus4s), a test that passes whatever the look does: the sync fakes' docker
// has no case for the restore look's container (-look, only -check reads a tar into its FIFO),
// so it falls into the copy's case, whose mkdir -p "$dst/$d" prints "mkdir: cannot create
// directory '/sh'", and every look at a terminal fails. TestRestoreSaysItsRisksBeforeItsQuestion
// answers "nope", so it never sees what a completed look promises: the restore past the
// question says the .env difference no more (RestoreLookedEnv). Answered, a restore at a
// terminal says it once, in the look before its question.
func TestRestoreLookedSaysItsRisksOnce(t *testing.T) {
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
	const differs = "devopsy: warning: the snapshot's shared/.env differs from the environment's in DB_PASSWORD: kept as it is\n"
	for _, words := range [][]string{nil, {"--no-code"}} {
		out, code = atTerminalRun(t, s, "shop/prod\n", append([]string{"@prod", "--snapshots", "restore", m[1]}, words...)...)
		if i := strings.Index(out, differs); code != 0 || i < 0 || i > strings.Index(out, "to go on, type") || strings.Count(out, differs) != 1 {
			t.Errorf("%v: a look at a terminal, the difference not said once before the question (%d):\n%s", words, code, out)
		}
	}
}
