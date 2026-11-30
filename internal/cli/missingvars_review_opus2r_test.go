package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// Review opus2r, bug: 175b6d7 folded the loader's error into the warning's message, where it
// was the warning's detail line: what the loader could not follow now ends a long first line
// instead of standing on a "devopsy: | " line of its own, a refactor changing the layout a
// user sees.
//
// Not parallel: it sets report's default Logger to read what is said.
func TestComposeVariablesSaysTheLoaderAsADetail(t *testing.T) {
	var out bytes.Buffer
	was := report.Default()
	report.SetDefault(report.New(&out, false, 0))
	defer report.SetDefault(was)
	root := project(t, "shop", map[string]string{
		"compose.yaml": "include:\n  - ${INC:-sub}/inc.yaml\nservices:\n  web:\n    image: x\n",
		"sub/inc.yaml": "services:\n  c:\n    image: x\n",
	})
	if _, err := ComposeVariables(filepath.Join(root, ProjectDirName)); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) < 2 || !strings.HasSuffix(lines[0], "checks their own variables only") || !strings.HasPrefix(lines[1], "devopsy: | ") {
		t.Errorf("the loader's error is no detail line:\n%s", out.String())
	}
}
