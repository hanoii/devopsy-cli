package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A sync cancelled on one server during a stream's import ends what the import's hook left
// in its group, killed past hookGrace when it ignores SIGTERM, and the import removes its
// spool: nothing of a hook writes into a child past its sync.
//
// BUG (review of 403bc70): importStream ends the import's devopsy with cmd.WaitDelay =
// hookGrace from its cancel, and that devopsy's runDataHook now waits hookGrace more for the
// hook's leftovers (ending) after the hook itself ended: the outer bound runs out first, the
// import's devopsy is killed outright before its SIGKILL to the leftovers, which write on, and
// before its deferred spool removal and down(). Before 403bc70 runDataHook sent the
// leftovers SIGTERM and returned at once.
func TestSyncCutImportEndsHookLeftovers(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc: a sync's import is signalled only where /proc shows it")
	}
	s := newSyncSetup(t)
	tmp := t.TempDir()
	started, left := filepath.Join(tmp, "started"), filepath.Join(tmp, "left")
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho dump\n", 0o755)
	// The hook ends on SIGTERM; what it put in the background ignores it.
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\n"+
		"sh -c 'trap \"\" TERM; echo $$ >\""+left+".tmp\"; mv \""+left+".tmp\" \""+left+"\"; exec sleep 60' </dev/null >/dev/null 2>&1 &\n"+
		"cat >/dev/null\ntrap 'exit 1' TERM\ntouch \""+started+"\"\nsleep 60 &\nwait\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	s.labels("FAKE_DB=stream")
	defer s.labels("")

	outFile, err := os.CreateTemp(tmp, "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "@dev", "--sync", "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_SSH_DETACH=1")
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = outFile, outFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	out := func() string { return readString(outFile.Name()) + readString(s.log) }
	waitFile(t, started, "the import", startWait, out)
	waitFile(t, left, "the hook's leftover", startWait, out)
	pid, err := strconv.Atoi(strings.TrimSpace(readString(left)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	cut := time.Now()
	// Gone, or a zombie nothing reaps (a container's init may not).
	alive := func() bool {
		if stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
			_, rest, _ := strings.Cut(string(stat), ") ")
			return !strings.HasPrefix(rest, "Z")
		}
		return syscall.Kill(pid, 0) == nil
	}
	spools := func() []string {
		m, _ := filepath.Glob(filepath.Join(s.root, "shop", "dev", ".devopsy-sync.stream.db.*"))
		return m
	}
	for alive() || len(spools()) > 0 {
		if time.Since(cut) > hookGrace+10*time.Second {
			t.Fatalf("%s after the cut: the hook's leftover %d running: %v; spools left: %v\n%s", time.Since(cut).Round(time.Second), pid, alive(), spools(), out())
		}
		time.Sleep(100 * time.Millisecond)
	}
}
