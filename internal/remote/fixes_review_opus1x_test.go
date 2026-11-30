package remote

import (
	"regexp"
	"testing"
)

// Review opus1x, convention (report ux-data R3, kept by the placeholders' commit): an import's
// way out offers "devopsy @prod --import db < <file>", which a shell stops at when pasted; the
// Output conventions say a hint with something unknown says it in words. The same holds for
// the export's accept fix ("< <export>", images/landing.go) and stdinFailure's (cmd/devopsy).
func TestReviewOpus1xImportFixesHoldNoPlaceholder(t *testing.T) {
	t.Parallel()
	placeholder := regexp.MustCompile(`<[a-z][a-z-]*>`)
	for _, f := range ImportFixes("prod", "db", true) {
		for _, c := range f.Cmds {
			if placeholder.MatchString(c) {
				t.Errorf("a fix offers a command with a placeholder, which fails when copied: %q", c)
			}
		}
	}
}
