package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/shutdown"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Review round 7 (Mythos), a bug: a project user's hold is a file named after a container's
// devopsy.door label as it reads (userGate), written through setup.WriteFile, which makes the
// file's directory when it is missing. The door keeps that label to its own users on what it
// makes, but nothing checks it on a deploy user's project, where an image's own LABEL lands on
// its containers: a value that holds a path makes a directory, as the deploy user, wherever the
// path leads, outside the gate's directory (the rename after it fails, so no file lands). A
// directory made where devopsy writes a file (an environment's .lock, the shutdown's record)
// fails every release there, or every ordered stop, until someone removes it.
//
// Here app-prod's container carries a label that leads out of the gate's directory; the start
// after the shutdown must make nothing outside it.
func TestShutdownStartMakesNoHoldOutsideTheGatesDirectory(t *testing.T) {
	t.Parallel()
	f := &fakeShutdownDocker{cs: []*shutdown.Container{
		sc("a1", "app-prod", "app", "unless-stopped", "devopsy.door=x/../../made/hold"),
	}}
	f.cs[0].Running = false
	s, out, _ := shutdownSetup(t, f)
	// The gate in a directory of its own, as on a server, so what leads out of it stays in the
	// test's.
	dir := t.TempDir()
	s.gate = filepath.Join(dir, "shutdown", "closed")
	if err := os.MkdirAll(filepath.Dir(s.gate), 0o755); err != nil {
		t.Fatal(err)
	}
	s.cutAs = func(context.Context, string, string) (string, error) { return "", nil }
	if err := testfile.Write(s.record, shutdown.RecordText([]string{"a1"}), 0o600); err != nil {
		t.Fatal(err)
	}
	s.start(context.Background())
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"shutdown"}) {
		t.Errorf("beside the gate's directory after the start: %v, want it alone: a container's label made a directory outside it\n%s", names, out.String())
	}
}
