package remote

import (
	"path/filepath"
	"strings"
	"testing"
)

// Review round 1, failing (bug): an instance's entry takes env alone, but one written as a YAML
// alias of another node (site1: *p) skips decodeTarget's check of its keys, which runs only on a
// mapping node, and n.Decode then follows the alias: the entry takes the aliased node's mode,
// release steps and inherit, which Config.layered puts over defaults: for every environment of
// that instance, while a server's devopsy, which layers no entry (ReleaseEnvironment), runs the
// release's steps without them. The same check is skipped for defaults: and an environment.
func TestInstanceEntryByAliasTakesEnvAlone(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), ConfigFile)
	write(t, file, "project: shop\nenvironments:\n  prod: &p {mode: image, release: deploy, inherit: [A]}\ninstances:\n  site1: *p\n")
	f, err := readConfigFile(file, false)
	if err == nil {
		t.Fatalf("an entry by alias of a node with mode, release and inherit was taken: %+v", f.entries["site1"])
	}
	if !strings.Contains(err.Error(), `instances: site1: unknown key "mode" (env)`) {
		t.Errorf("an entry by alias: %v, want the entry's unknown key named", err)
	}
}
