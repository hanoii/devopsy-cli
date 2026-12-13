package remote

import (
	"strings"
	"testing"
)

// A key under instances: that is no instance's name is a parse error, a null one included
// (~, null or an empty key): never an entry dropped without a word.
//
// Bug (review round 1): decodeInstances decodes the map into map[string]yaml.Node, which
// leaves a null key out, so `~: {env: ...}` reads as no entry at all and no error, where
// any other key that is no name ("Site_1", "site-*") is refused. environments: reads its
// keys the same way.
func TestInstancesNullKeyRefused(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"~", "null", `""`} {
		f, err := parseConfigFile("config.yaml", []byte("project: shop\ninstances:\n  "+key+":\n    env: {SITE_ID: \"1\"}\n"), false)
		if key == `""` {
			// An empty string is a key like any, refused by its name: what a null one should be.
			if err == nil || !strings.Contains(err.Error(), "instances:") {
				t.Errorf("an empty key: %v, want an error naming instances:", err)
			}
			continue
		}
		if err == nil {
			t.Errorf("a %s key: no error, and the entries read are %v: its entry was dropped without a word", key, f.entries)
		}
	}
}
