package main

import (
	"context"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// Review round 4 (opus4t), a bug: a sync's clone whose directory the door refused
// (cloneDirReady, which returns the quiet ask's report.Said since 720b507) is warned by
// syncClone as err.Error(), and a Said of a quiet ask's is sudo's "exit status 2" there: the
// door's lines, a code for the admin among them, are never said. The snapshot take's fallback
// (snapshotCloneData's caller) words its warning the same way.
//
// Not parallel: it sets PATH and report's default logger.
func TestReviewOpus4tSyncCloneSaysTheDoorsLines(t *testing.T) {
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this machine's Docker socket is writable: every user here reaches Docker")
	}
	bin, base := t.TempDir(), t.TempDir()
	lines := "devopsy: error: W0014: the server's settings for project users do not read\ndevopsy: | report W0014 to the server's admin\n"
	write(t, filepath.Join(bin, "said"), lines, 0o644)
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\ncat "+filepath.Join(bin, "said")+" >&2\nexit 2\n", 0o755)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("DOCKER_HOST", "")
	old := report.Default()
	defer report.SetDefault(old)
	var said strings.Builder
	report.SetDefault(report.New(&said, false, 0))
	if _, ok := syncClone(context.Background(), "shop-dev", base, "1", dataSet{mnt: filepath.Join(base, "mnt"), entries: []string{"db"}}); ok {
		t.Fatal("a clone the door refused cloned")
	}
	if !strings.HasPrefix(said.String(), lines) {
		t.Errorf("the door's refusal of the clone, said:\n%s", said.String())
	}
}
