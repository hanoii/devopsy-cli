package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Every script builder that names an id (a sync's, a release's, a snapshot's) holds it only
// through Quote, or refuses it: an id the operator takes back from a server (a sync's marker)
// is that server's word, and spliced bare, or in double quotes, into a script it runs on
// another (the parent's push) is code. Told by an id with a single quote, which only Quote
// writes otherwise ('\”). The same-machine marker's builders run here too, a hostile id
// running nothing.
func TestScriptsHoldIDsQuoted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	proof := filepath.Join(dir, "ran")
	hostile := "1.abc'def$(touch " + proof + ")"
	tg := &Target{Path: "shop/prod", Address: "vm1:prod"}
	for name, script := range map[string]string{
		"SameMachineMark":      SameMachineMark(hostile),
		"SameMachineProbe":     SameMachineProbe(hostile),
		"SameMachineClear":     SameMachineClear(hostile),
		"PushScript":           PushScript(tg, "shop", map[string]string{SyncIDEnv: hostile, SyncToPathEnv: "shop/dev"}),
		"ClaimWriteScript":     ClaimWriteScript("/srv/shop/dev", hostile),
		"SnapshotExportScript": SnapshotExportScript(tg, hostile),
		"LogSaveScript":        LogSaveScript(tg, hostile, false),
		"InheritWriteScript":   InheritWriteScript(tg, nil, hostile, hostile, activity.KindSync),
		"ActivateScript":       ActivateScript(tg, "20261005120000", "shop", Phases{Run: []string{"deploy"}}, &SyncOptions{From: "vm2:prod", ID: hostile}),
		"RestoreScript":        RestoreScript(tg, "shop", &RestoreOptions{Snapshot: hostile}),
		"RestoreDataScript":    RestoreDataScript(tg, "shop", &RestoreOptions{Snapshot: hostile}),
	} {
		if i := strings.Index(script, "abc'def"); i >= 0 {
			t.Errorf("%s holds the id other than through Quote: %s", name, script[max(0, i-80):i+20])
		}
	}
	for _, script := range []string{SameMachineMark(hostile), SameMachineProbe(hostile), SameMachineClear(hostile)} {
		c := exec.Command("sh", "-c", "devopsy() { :; }\n"+script)
		c.Env = append(os.Environ(), SameMachineDirEnv+"="+dir)
		_ = c.Run()
		if _, err := os.Stat(proof); err == nil {
			t.Fatalf("a hostile id ran:\n%s", script)
		}
	}
	// A sync's own id goes through, by its place.
	if s := SameMachineClear("1.abcdef"); !strings.Contains(s, "devopsy-same.1.abcdef") {
		t.Errorf("a sync's id: %s", s)
	}
}
