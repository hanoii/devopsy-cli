package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review opus4r, round 4: --gc's listing says a release snapshot it could not judge with the
// Failure's message alone (gc.go, find: "...: "+f.Msg), so the reason goneSnapshots carries as
// its cause (Failure.Err: the Lstat's permission denied) is lost, as the pruning warning's was
// before 7a5f68d. Fails until find says the cause too (Failure.Cause()).
func TestGCUnreadSnapshotsSayWhy(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root reads a directory with no permissions")
	}
	root := t.TempDir()
	base := filepath.Join(root, "shop", "prod")
	write(t, filepath.Join(base, "snapshots", "20261025000001", remote.SnapshotManifest), "format\t1\nkind\trelease\nrelease\t20261024000001\n", 0o600)
	rels := filepath.Join(base, "releases")
	if err := os.MkdirAll(filepath.Join(rels, "20261024000001"), 0o755); err != nil {
		t.Fatal(err)
	}
	// releases cannot be searched: whether a release is there does not read.
	if err := os.Chmod(rels, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(rels, 0o755) })
	g := &gcScope{docker: "true", root: root, counts: true}
	p := g.find()
	var line string
	for _, u := range p.Unread {
		if strings.HasPrefix(u, "the release snapshots of shop/prod") {
			line = u
		}
	}
	if line == "" {
		t.Fatalf("no unread line for shop/prod's release snapshots: %q", p.Unread)
	}
	if !strings.Contains(line, "permission denied") {
		t.Errorf("the unread line says no reason: %q", line)
	}
}
