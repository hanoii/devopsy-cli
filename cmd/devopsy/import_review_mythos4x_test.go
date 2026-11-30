package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Bug (review round 4, mythos4x): an import refused by the check of what it would start
// again (--check-start, the server's door's judge) ends on two errors, the door's own and
// "nothing imported" after it (runImport in data.go, right after runCheckStart). The same
// check's other callers (a sync's holder, a reload, a --no-code restore, a release) end on
// the check's one error, their outcome after it as info (saidOutcome, not_live's "said").
// TestImportJudgedBeforeStdin sets the same scene up and expects both errors.
func TestImportRefusedByTheJudgeSaysOneError(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this machine's Docker socket is writable: every user here reaches Docker")
	}
	s := newImportSetup(t)
	write(t, s.log+".shop-prod", "FAKE_DB=mnt+own\n", 0o644)
	// Behind the door: its docker is devopsy, and sudo the door, whose judge refuses.
	door := filepath.Join(s.tmp, "door")
	if err := os.MkdirAll(door, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(binary, filepath.Join(door, "docker")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(door, "sudo"), "#!/bin/sh\nfor a; do\n  [ \"$a\" != judge ] || { echo 'devopsy: error: refused by the judge' >&2; exit 2; }\n  [ \"$a\" != uids ] || { echo '2000000001 1900000001'; exit 0; }\ndone\nexit 0\n", 0o755)
	prod := filepath.Join(s.base, "current")
	server := exec.Command(binary, "--import", "db", "--yes")
	server.Dir = prod
	server.Env = append(append(append([]string{}, s.syncSetup.env...), s.env...), "PWD="+prod, "COMPOSE_PROJECT_NAME=shop-prod")
	for i, kv := range server.Env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			server.Env[i] = "PATH=" + door + ":" + p
		}
	}
	server.Stdin = strings.NewReader("not a tar")
	out, err := server.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "devopsy: error: refused by the judge\n") || !strings.Contains(string(out), "nothing imported") {
		t.Fatalf("the import was not refused by the judge (%v):\n%s", err, out)
	}
	if n := strings.Count(string(out), "devopsy: error: "); n != 1 {
		t.Errorf("an import refused by a check that said its own error ends on %d errors:\n%s", n, out)
	}
}
