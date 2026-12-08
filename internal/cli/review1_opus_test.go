package cli

import (
	"regexp"
	"testing"
)

// Bug (review 1, Opus): the branch writes help's placeholders in <> (`[<service>]`,
// `<KEY>...`), but devopsy's bare help still writes `<command> [args...]` on the line above
// `-- <args>`: one reader meets two notations for the same thing. A placeholder repeated
// (`...`) is never a literal word, so none is written bare.
func TestHelpRepeatedPlaceholdersInAngles(t *testing.T) {
	t.Parallel()
	bare := regexp.MustCompile(`\[[a-z][a-z ]*\.\.\.\]`)
	helps := map[string]string{"devopsy --help": Usage(""), "--debug --help": DebugHelp}
	for flag, h := range RemoteCommandHelp {
		helps[flag] = h
	}
	for name, h := range helps {
		for _, m := range bare.FindAllString(h, -1) {
			t.Errorf("%s writes the placeholder %s bare", name, m)
		}
	}
}
