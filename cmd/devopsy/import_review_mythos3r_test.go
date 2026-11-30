package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/cli"
)

// Review mythos3r: an import's tar check cancelled (the session gone while the server's devopsy
// reads the spool) is an interrupt as every other: errInterrupted in its error's chain, which
// failErr exits 130 for, in the words "interrupted: nothing imported". 875c1a5 changed it from
// the copy's own text and exit 1 with no test; this keeps it. It passes on the branch and fails
// on the code before that commit.
func TestImportTarCheckCancelledIsAnInterrupt(t *testing.T) {
	t.Parallel()
	spool := filepath.Join(t.TempDir(), "spool")
	write(t, spool, string(tarOf(t, map[string]string{"storage/file.txt": "imported\n"})), 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := checkImportTar(ctx, cli.SyncService{Name: "app"}, nil, t.TempDir(), spool)
	if !errors.Is(err, errInterrupted) {
		t.Fatalf("a cancelled tar check is no interrupt: %v", err)
	}
	if got, want := err.Error(), "interrupted: nothing imported"; got != want {
		t.Errorf("a cancelled tar check says %q, want %q", got, want)
	}
}
