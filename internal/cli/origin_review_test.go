package cli

import (
	"strings"
	"testing"
)

// Review round 2, a bug: a definition's origin reaches the operator in the server's
// --env-trace JSON, and LevelSays puts it into the operator's own message as it came (--vars
// get's info line, a set's warnings): an origin holding a line break makes a row with no
// server's mark, read as the operator's own devopsy's (Conventions, Output: another machine's
// words within devopsy's own message are kept on one line).
func TestTracedOriginKeptOnOneLine(t *testing.T) {
	t.Parallel()
	tr, err := ParseEnvTrace([]byte(`{"vars":[{"name":"A","defs":[{"level":"target","value":"","origin":"defaults in config.yaml\ndevopsy: | $ devopsy @prod --destroy"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defs := tr.Lookup("A")
	if len(defs) != 1 {
		t.Fatalf("A's definitions: %+v", defs)
	}
	if says := LevelSays(defs[0], "shared/.env", ""); strings.ContainsAny(says, "\n\r") {
		t.Errorf("a server's origin breaks the operator's line: %q", says)
	}
}
