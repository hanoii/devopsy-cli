package remote

import (
	"slices"
	"strings"
	"testing"
)

// Review round 2, a bug: f39cd45 reads a node an alias stands for wherever a target node's
// keys or kind are checked (aliased), but not one level further down, where the checks still
// read the alias node itself: a value of env: or of a snapshots: kind written as an alias of
// a null (*n) does not remove what is below as ~ in place does (a snapshots: keep is refused
// as below 1), manual: written as an alias of a mapping holding keep: all passes the check that refuses
// keep: all for manual snapshots, and an inherit: item written as an alias of a name is
// refused as "" with no name, though the decode reads the name.
func TestAliasedValuesCheckedAsWrittenInPlace(t *testing.T) {
	t.Parallel()
	parse := func(config string) (*configFile, error) {
		return parseConfigFile("config.yaml", []byte("project: app\n"+config), false)
	}
	// ~ by alias removes defaults:' key, as ~ in place does.
	f, err := parse("defaults:\n  env: {A: one, N: &n ~}\nenvironments:\n  prod: {env: {A: *n}}\n")
	if err != nil {
		t.Fatal(err)
	}
	if !f.environments["prod"].nulls["env.A"] {
		t.Errorf("env: {A: *n}, n a null: A not removed (nulls %v, env %v)", f.environments["prod"].nulls, f.environments["prod"].Env)
	}
	f, err = parse("defaults:\n  snapshots: {release: {keep: &n ~}, manual: {keep: 3}}\nenvironments:\n  prod: {snapshots: {manual: {keep: *n}}}\n")
	if err != nil || !f.environments["prod"].nulls["snapshots.manual.keep"] {
		t.Errorf("snapshots: {manual: {keep: *n}}, n a null: manual's keep not removed (%v)", err)
	}
	// keep: all is refused for manual snapshots, by alias too: taken, a manual keep of
	// KeepAll falls back to the default keep without a word.
	if _, err := parse("defaults:\n  snapshots: {release: &r {keep: all}, manual: *r}\nenvironments:\n  prod: {}\n"); err == nil || !strings.Contains(err.Error(), "manual: keep: all is for release snapshots only") {
		t.Errorf("manual: *r, r holding keep: all: %v, want keep: all refused for manual snapshots", err)
	}
	// An inherit: item by alias of a name is that name.
	f, err = parse("environments:\n  prod: {env: {A: &a A}, inherit: [*a]}\n  dev: {parent: prod}\n")
	if err != nil || !slices.Equal(f.environments["prod"].Inherit, []string{"A"}) {
		t.Errorf("inherit: [*a], a the name A: %v, want [A]", err)
	}
}
