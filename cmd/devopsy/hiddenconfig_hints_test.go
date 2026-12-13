package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// The warning of a config value a server's file hides offers one hint a hiding file, nearest
// first, each that file's own way out: the unset of the environment's own file, the
// instance's unset, which says it reaches every environment of the instance, and for an
// inherited value, which no flag unsets, how to stop inheriting it. A sync and --inherit,
// which run no variables check, say no warning, and the child's next reload says it again.
func TestHiddenConfigValueHintsByFile(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	config := filepath.Join(s.dot, "config.yaml")
	write(t, config, strings.Replace(strings.Replace(readString(config), "project: shop\ndefaults:\n", "project: shop\ninstances:\n  a:\n    env: {SITE_ID: \"1\"}\ndefaults:\n  env: {REGION: eu}\n", 1), "  prod: {}\n", "  prod: {inherit: [REGION]}\n", 1), 0o644)
	if out, code := s.run(nil, "@a/prod", "--release", "--yes"); code != 0 || strings.Contains(out, "warning") {
		t.Fatalf("a/prod's release (%d):\n%s", code, out)
	}
	set := func(value string, args ...string) {
		t.Helper()
		if _, out, code := s.runIO(nil, []byte(value), args...); code != 0 {
			t.Fatalf("%v (%d):\n%s", args, code, out)
		}
	}
	// The instance's .env over its entry's value, and the parent's own file over defaults:',
	// which its child inherits.
	set("9\n", "@a/prod", "--vars-instance", "set", "SITE_ID")
	set("us\n", "@a/prod", "--vars", "set", "REGION")
	inherited := "devopsy: | to stop inheriting it: drop REGION from prod's inherit: in config.yaml and release prod, then:\n" +
		"devopsy: | $ devopsy @a/dev --inherit\n"
	instance := "devopsy: warning: SITE_ID in the release's config (instances: a in config.yaml) has no effect on @a/dev: the value from the instance's .env overrides it\n" +
		"devopsy: | if the value from the instance's .env is not wanted, unset it, for every environment of the instance on this server:\n" +
		"devopsy: | $ devopsy @a/dev --vars-instance unset SITE_ID\n"
	out, code := s.run(nil, "@a/dev", "--release", "--yes")
	if want := "devopsy: warning: REGION in the release's config (defaults in config.yaml) has no effect on @a/dev: the value inherited from prod (shared/inherit.env) overrides it\n" + inherited + instance; code != 0 || !strings.Contains(out, want) {
		t.Errorf("the child's release (%d), want an inherited value's hint and the instance's unset:\n%s\ngot:\n%s", code, want, out)
	}
	// What runs no variables check says no warning at all.
	for _, args := range [][]string{{"@a/dev", "--sync", "--yes"}, {"@a/dev", "--inherit"}} {
		if out, code := s.run(nil, args...); code != 0 || strings.Contains(out, "devopsy: warning: ") {
			t.Errorf("%v (%d), want no warning:\n%s", args, code, out)
		}
	}
	// Two files hide it: both named nearest first, a hint for each in that order.
	set("asia\n", "@a/dev", "--vars", "set", "REGION")
	out, code = s.run(nil, "@a/dev", "--reload")
	if want := "devopsy: warning: REGION in the release's config (defaults in config.yaml) has no effect on @a/dev: the value from shared/.env and the value inherited from prod (shared/inherit.env) override it\n" +
		"devopsy: | if the value from shared/.env is not wanted, unset it:\n" +
		"devopsy: | $ devopsy @a/dev --vars unset REGION\n" + inherited + instance; code != 0 || !strings.Contains(out, want) {
		t.Errorf("the child's reload (%d), want both files named and a hint for each:\n%s\ngot:\n%s", code, want, out)
	}
}
