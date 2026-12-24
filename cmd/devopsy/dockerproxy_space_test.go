package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/door"
)

// The Docker config a compose gets on a server with a proxy leaves the space's own mode as
// --project-users setup set it: every project user goes through the space to its entries, its
// clones and its work directories, and closed to them, none of its reads there works.
//
// Fails today: writeDockerConfig closes its directory's parent, which for docker-proxy is the
// space itself.
func TestDoorProxyConfigLeavesTheSpaceOpen(t *testing.T) {
	t.Parallel()
	space := filepath.Join(t.TempDir(), "space")
	if err := os.Mkdir(space, 0o755); err != nil {
		t.Fatal(err)
	}
	side := &doorSide{policy: door.Policy{Project: "shop", Space: space}, proxy: testProxy}
	if _, err := side.composeEnv("", false); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(space); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("the space after a compose with the server's proxy is %v (%v), want 0755", fi.Mode().Perm(), err)
	}
}

// An empty config.json names no proxy, as Docker's client reads it with no complaint: a server
// that has one serves its project users as before.
//
// Fails today: it is refused as not JSON, and every project user with it (W0014).
func TestServerProxyOfAnEmptyConfig(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	write(t, filepath.Join(home, ".docker", "config.json"), "", 0o600)
	if p, err := serverProxy(home); err != nil || p != nil {
		t.Errorf("an empty config: %v (%v), want no proxy", p, err)
	}
}
