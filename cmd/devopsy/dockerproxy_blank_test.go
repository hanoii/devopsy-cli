package main

import (
	"path/filepath"
	"testing"
)

// A config.json holding white space alone (the newline an echo or an editor leaves in a file
// emptied by hand) names no proxy, as Docker's client reads it with no complaint: Docker decodes
// the file and takes its end before any value for no config, a file of no bytes and one of a
// newline alike. A server that has one serves its project users as with none.
//
// Fails today: dockerProxies takes only a file of no bytes for an empty one, so this one is
// refused as not JSON, and every project user with it (W0014).
func TestServerProxyOfABlankConfig(t *testing.T) {
	t.Parallel()
	for name, config := range map[string]string{"a newline": "\n", "spaces and a newline": " \t\n"} {
		home := t.TempDir()
		write(t, filepath.Join(home, ".docker", "config.json"), config, 0o600)
		if p, err := serverProxy(home); err != nil || p != nil {
			t.Errorf("%s: %v (%v), want no proxy", name, p, err)
		}
	}
}
