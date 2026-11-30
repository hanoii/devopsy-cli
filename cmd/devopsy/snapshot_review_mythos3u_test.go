package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 3 (mythos3u). BUG: --snapshot-step imported waits for the server's image lock
// only after it renamed the snapshot into place (snapshotImported), and since the round's
// "a lock wait before a change exits 75 there too" that wait's give-up goes through failErr:
// the import then exits remote.LockGaveUpExit, which docs/local.md gives as "nothing changed,
// run it again", with the snapshot imported under its new id (unlisted by its bookmarks, never
// said), and the run again imports it a second time. The wait is 10 minutes, so this test
// checks what makes that exit a lie: while the import waits for the image lock, nothing of
// the snapshot is in place yet.
func TestSnapshotImportWaitsForImagesBeforeItChanges(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", m[1])
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	snaps := filepath.Join(s.root, "shop", "prod", "snapshots")
	inPlace := func() []string {
		var ids []string
		es, _ := os.ReadDir(snaps)
		for _, e := range es {
			if regexp.MustCompile(`^[0-9]{14}$`).MatchString(e.Name()) && e.Name() != m[1] {
				ids = append(ids, e.Name())
			}
		}
		return ids
	}
	if ids := inPlace(); len(ids) > 0 {
		t.Fatalf("snapshots before the import: %v", ids)
	}
	// A removal elsewhere holds the server's images.
	lock, err := os.OpenFile(filepath.Join(s.root, remote.ImagesLock), os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	errFile := filepath.Join(t.TempDir(), "stderr")
	cmd := exec.Command(binary, "@prod", "--snapshots", "import")
	cmd.Dir = s.project
	cmd.Env = append([]string{}, s.env...)
	cmd.Stdin = bytes.NewReader(exported)
	ef, err := os.Create(errFile)
	if err != nil {
		t.Fatal(err)
	}
	defer ef.Close()
	cmd.Stdout, cmd.Stderr = ef, ef
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for start := time.Now(); !strings.Contains(readString(errFile), "waiting for the server's images"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			_ = cmd.Process.Kill()
			t.Fatalf("the import never waited for the image lock:\n%s", readString(errFile))
		}
	}
	if ids := inPlace(); len(ids) > 0 {
		t.Errorf("the import waits for the server's images with the snapshot in place already (%v): that wait giving up exits %d, nothing changed, with it imported", ids, remote.LockGaveUpExit)
	}
	_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	select {
	case err := <-done:
		if err != nil || len(inPlace()) != 1 {
			t.Errorf("the import, once the lock was free (%v, %v):\n%s", err, inPlace(), readString(errFile))
		}
	case <-time.After(startWait):
		_ = cmd.Process.Kill()
		t.Fatalf("the import never went on once the lock was free:\n%s", readString(errFile))
	}
}
