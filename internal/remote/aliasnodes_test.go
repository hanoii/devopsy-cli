package remote

import (
	"strings"
	"testing"
)

// A node written as a YAML alias is checked as the node it stands for below a target's own
// keys too, and a null a merge brings is the null it would be in place.
//
// Bug (review, round 2): the check of an alias reaches a target's keys and their values
// (decodeTarget, nullKeys) and stops there. A node one level down that is an alias is still
// read by its own kind and tag, an alias's, so its check is skipped while the decode follows
// it: snapshots.manual by alias of {keep: all} passes checkSnapshots, which refuses the same
// words written in place, and an env key whose value is an alias of a null, or a null a
// merged map (<<) brings, is no null for nullKeys, so the key is set empty where KEY: ~
// removes it from the level below.
func TestAliasedNodesBelowATargetsKeys(t *testing.T) {
	t.Parallel()
	parse := func(config string) (*configFile, error) {
		return parseConfigFile("config.yaml", []byte("project: app\n"+config), false)
	}
	// In place, refused: the same node by alias must be.
	const want = "manual: keep: all is for release snapshots only"
	if _, err := parse("environments:\n  prod:\n    snapshots:\n      manual: {keep: all}\n"); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("manual: {keep: all} in place: %v, want an error holding %q", err, want)
	}
	if _, err := parse("environments:\n  prod:\n    snapshots:\n      release: &r {keep: all}\n      manual: *r\n"); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("manual: by alias of {keep: all}: %v, want an error holding %q", err, want)
	}
	// A keep written as an alias is the value its anchor is on, never the anchor's name: an
	// alias node's own value is that name, so one named all reads as keep: all whatever it
	// stands for (SnapshotKind.UnmarshalYAML, the same reading one level further down).
	if f, err := parse("environments:\n  dev: {snapshots: {release: {keep: &all 5}}}\n  prod: {snapshots: {release: {keep: *all}}}\n"); err != nil {
		t.Errorf("release: {keep: *all}, its anchor on 5: %v", err)
	} else if keep := f.environments["prod"].Snapshots.Release.Keep; keep != 5 {
		t.Errorf("release: {keep: *all}, its anchor on 5: a keep of %d, want 5", keep)
	}
	// KEY: ~ removes the key from the level below (a null, never an empty value), written in
	// place, by alias of a null, or brought by a map the env merges.
	for name, config := range map[string]string{
		"in place":              "environments:\n  prod: {env: {A: ~, B: two}}\n",
		"by alias of a null":    "environments:\n  dev: {env: {A: &n ~}}\n  prod: {env: {A: *n, B: two}}\n",
		"in a map env merges":   "environments:\n  dev: {env: &off {A: ~}}\n  prod: {env: {<<: *off, B: two}}\n",
		"in an entry, by alias": "environments:\n  dev: {env: {A: &n ~}}\n  prod: {}\ninstances:\n  site1: {env: {A: *n, B: two}}\n",
	} {
		f, err := parse(config)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		tg := f.environments["prod"]
		if e := f.entries["site1"]; e != nil {
			tg = e
		}
		if _, set := tg.Env["A"]; set || !tg.nulls["env.A"] || tg.Env["B"] != "two" {
			t.Errorf("A: ~ %s: env %q, nulls %v, want A removed (a null) and B alone set", name, tg.Env, tg.nulls)
		}
	}
}

// A null key under instances: or environments: is refused however it is written, a key that
// is an alias of a null included.
//
// Bug (review, round 2): nullKey tells a null key by the key node's own tag, and a key
// written as an alias (*n) has an alias's, so the key passes the check and the decode into
// names, which follows the alias to its null, drops the key and its entry without a word.
func TestNullKeyByAliasRefused(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ config, want string }{
		"instances":    {"defaults:\n  env: {A: &n ~}\ninstances:\n  *n : {env: {B: c}}\nenvironments:\n  prod: {}\n", "instances: a null key"},
		"environments": {"defaults:\n  env: {A: &n ~}\nenvironments:\n  prod: {}\n  *n : {mode: image}\n", "environments: a null key"},
	} {
		if _, err := parseConfigFile("config.yaml", []byte("project: app\n"+c.config), false); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: a key that is an alias of a null: %v, want an error holding %q", name, err, c.want)
		}
	}
}
