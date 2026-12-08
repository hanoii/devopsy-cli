package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/sources"
)

// BUG (review 2): TestBuildxSaysARegistrysWords is what keeps refusalFrame true to the real
// buildx (internals/door.history.md names it as the frames' pin), and it runs only with
// DEVOPSY_TEST_BUILDX set, which no workflow sets and AGENTS.md's Checks never name, where the
// other gates (DEVOPSY_TEST_CUTS, DEVOPSY_TEST_FORKS) run nightly in e2e.yml. A buildx that
// rewords a refusal turns every registry's refusal into "could not be reached, or failed",
// without its login fix, and no run says so: a gate no workflow sets is a test that never runs.
func TestReview2EveryGatedTestRunsInAWorkflow(t *testing.T) {
	t.Parallel()
	flows, err := filepath.Glob(filepath.Join(sources.Root(t), ".github", "workflows", "*.yml"))
	if err != nil || len(flows) == 0 {
		t.Fatalf("no workflow found: %v", err)
	}
	var set strings.Builder
	for _, f := range flows {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		set.Write(b)
	}
	// A gate: a test that skips itself unless its variable is set.
	gate := regexp.MustCompile(`if os\.Getenv\("(DEVOPSY_TEST_[A-Z0-9_]+)"\) == "" \{\n\s*t\.Skip`)
	seen := map[string]bool{}
	for _, f := range sources.Go(t, true) {
		for _, m := range gate.FindAllSubmatch(f.Data, -1) {
			name := string(m[1])
			if seen[name] {
				continue
			}
			seen[name] = true
			if !strings.Contains(set.String(), name+":") {
				t.Errorf("%s gates a test (%s) and no workflow sets it: that test never runs", name, f.Path)
			}
		}
	}
	if len(seen) == 0 {
		t.Fatal("no gated test found: the gates are written another way")
	}
}
