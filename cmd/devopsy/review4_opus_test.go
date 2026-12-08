package main

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Review round 4 (Opus), a bug kept failing until its fix: an import's record learns its first
// write in its start line (op.set, At=data), and --activity --json prints an open record's start
// as it is, so a running import shows "at":"data", which docs/activity.md gives only to a cut
// end (and which a hook's import inside its sync, swept with no place, never ends with).
func TestReview4OpusARunningImportsOpenLineHasNoAt(t *testing.T) {
	t.Parallel()
	s, _ := activitySetup(t)
	s.releaseProd(nil)
	data := tarOf(t, map[string]string{"db/ibdata": "rows\n"})
	prod := filepath.Join(s.root, "shop", "prod", "current")
	wait := filepath.Join(t.TempDir(), "extract")
	cmd := exec.Command(binary, "--import", "db", "--yes")
	cmd.Dir, cmd.Stdin = prod, bytes.NewReader(data)
	cmd.Env = append(append([]string{}, s.env...), "PWD="+prod, "COMPOSE_PROJECT_NAME=shop-prod", "FAKE_RUN_WAIT="+wait, "FAKE_RUN_WAIT_ON=devopsy-import-")
	var said lockedBuffer
	cmd.Stdout, cmd.Stderr = &said, &said
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { write(t, wait+".go", "", 0o644); _ = cmd.Wait() }()
	waitFile(t, wait, "the import's extraction", startWait, func() string { return said.String() })
	out, code := s.run(nil, "@prod", "--activity", "--json")
	var open map[string]any
	for _, l := range strings.Split(out, "\n") {
		var o struct {
			Open  map[string]any `json:"open"`
			State string         `json:"state"`
		}
		if json.Unmarshal([]byte(l), &o) == nil && o.Open != nil && o.Open["kind"] == activity.KindImport {
			if o.State != activity.OpenRunning {
				t.Fatalf("the import held in its write is %q, not running:\n%s", o.State, out)
			}
			open = o.Open
		}
	}
	if code != 0 || open == nil {
		t.Fatalf("--activity --json (%d) shows no open import:\n%s", code, out)
	}
	if at, ok := open["at"]; ok {
		t.Errorf("a running import's open line carries at %q, a cut end's field only:\n%s", at, out)
	}
}
