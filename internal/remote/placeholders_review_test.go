package remote

import (
	"path/filepath"
	"strings"
	"testing"
)

// A placeholder copied unchanged into a server's variable (the fix of a parent with no
// server offers DEVOPSY_SERVER_PROD={server} to copy) is refused naming it, as one in an
// address is (braceError).
//
// Bug (review round 1, feat/hint-placeholders): only the typed address is checked; the
// variable's {server} is refused as any server that does not parse, with the unrelated IPv6
// detail and the [user@]host[:port] fix.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv).
func TestServerVariableHoldingAPlaceholder(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	dir := t.TempDir()
	write(t, filepath.Join(dir, ConfigFile), "project: shop\nenvironments:\n  prod: {}\n")
	env := map[string]string{"DEVOPSY_SERVER_PROD": "{server}"}
	projectEnv := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	if _, err := LoadTarget(dir, "prod", projectEnv); err == nil || !strings.Contains(err.Error(), "{server} is a placeholder") {
		t.Errorf("a placeholder in DEVOPSY_SERVER_PROD: %v", err)
	}
}
