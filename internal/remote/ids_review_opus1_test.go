package remote

import (
	"strings"
	"testing"
)

// Review round 1 (opus1), a bug of the same pattern: TestScriptsHoldIDsQuoted says every script
// builder that names an id holds it only through Quote, but the restores' builders are not in
// its list, and both splice the snapshot's id bare into double-quoted text (the "$base has no
// snapshot <id>" line SnapshotExportScript's fix quoted, "restoring snapshot <id>'s data",
// sayTook's, the --no-code hint): safe today only because resolveSnapshot read the id first,
// far from the script.
func TestRestoreScriptsHoldIDsQuoted(t *testing.T) {
	t.Parallel()
	hostile := "1.abc'def$(touch /tmp/x)"
	tg := &Target{Path: "shop/prod", Address: "vm1:prod"}
	for name, script := range map[string]string{
		"RestoreScript":     RestoreScript(tg, "shop", &RestoreOptions{Snapshot: hostile}),
		"RestoreDataScript": RestoreDataScript(tg, "shop", &RestoreOptions{Snapshot: hostile}),
	} {
		if i := strings.Index(script, "abc'def"); i >= 0 {
			t.Errorf("%s holds the snapshot's id other than through Quote: %s", name, script[max(0, i-80):i+20])
		}
	}
}
