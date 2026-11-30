package remote

import (
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// Review round 3 (mythos3x), a bug: a line's fixes are alternatives (report.Fix, "to fix it,
// do one of these:"), and InheritLoss gives the source's two cases a fix each. A sync that
// would lose one key the source's inherit: does not name and another it names with no value
// offers naming the first and setting the second as two ways out, and either alone ends on
// the same refusal for the other key: the source's way out is one fix, both steps in it,
// beside the parent's sync.
func TestInheritLossOffersTheSourceAsOneWayOut(t *testing.T) {
	t.Parallel()
	f := InheritLoss(&Target{Name: "qa", Address: "qa"}, "dev", "dev", "dev", []string{"DB_PASSWORD"}, []string{"API_KEY"}, "devopsy @qa --sync --from @dev", "devopsy @qa --sync")
	var fixes []report.Remedy
	for _, r := range f.Remedies {
		if !r.Hint {
			fixes = append(fixes, r)
		}
	}
	if len(fixes) != 2 {
		t.Fatalf("%d alternatives, want the source's way and the parent's:\n%s", len(fixes), strings.Join(report.RemedyLines(f.Remedies), "\n"))
	}
	src := strings.Join(fixes[0].Cmds, "\n")
	if !strings.Contains(src, "devopsy @dev --release") || !strings.Contains(src, "devopsy @dev --vars set API_KEY") {
		t.Errorf("the source's way out leaves a step out:\n%s", strings.Join(report.RemedyLines(f.Remedies), "\n"))
	}
}
