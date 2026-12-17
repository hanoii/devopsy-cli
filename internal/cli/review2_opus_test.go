package cli

import (
	"slices"
	"testing"
)

// Bug (review 2, Opus): build's --progress takes a value in compose 5.5.0 (build.go,
// flags.StringVar(&p.Progress, "progress", ...)), hidden from its --help, so
// ComposeValueFlags["build"], built from each verb's --help, lacks it: ReadCompose reads the
// value as an operand, and `build --progress plain web` names a service called plain where the
// release has one. Every verb's value flags are compose's, hidden ones included (Decided 49).
func TestReview2OpusBuildProgressTakesAValue(t *testing.T) {
	t.Parallel()
	c := ReadCompose([]string{"build", "--progress", "plain", "web"})
	if !slices.Equal(c.Operands, []int{3}) {
		t.Errorf("build --progress plain web: operands at %v, want web alone (3)", c.Operands)
	}
}
