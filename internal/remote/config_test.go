package remote

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// Not parallel: it sets DEVOPSY_HOME (t.Setenv).
func TestLoadTarget(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	dir := t.TempDir()
	write(t, filepath.Join(dir, ConfigFile), `
project: app
environments:
  prod: {}
  bad-mode:
    mode: rsync
`)
	tg, err := LoadTarget(dir, "vm1:prod", nil)
	if err != nil {
		t.Fatal(err)
	}
	if tg.Mode != ModeBuild || tg.Path != "app/prod" || tg.Name != "prod" || tg.Host != "vm1" || tg.Address != "vm1:prod" || tg.ComposeName() != "app-prod" {
		t.Fatalf("prod: %+v", tg)
	}
	if len(tg.Levels) != 1 || tg.Levels[0].Dir != "app" || tg.Levels[0].Link != "project.env" {
		t.Fatalf("levels: %+v", tg.Levels)
	}
	for _, addr := range []string{"vm1:bad-mode", "vm1:missing", "prod", ":prod", "vm1:a:b/prod", "vm1:Bad/prod", "vm1:"} {
		if _, err := LoadTarget(dir, addr, nil); err == nil {
			t.Errorf("%s: want an error", addr)
		}
	}
	// No server: the address with one, a fix, never in the message.
	if _, err := LoadTarget(dir, "prod", nil); err == nil || err.Error() != "no server for @prod" || len(report.Remedies(err)) == 0 || len(report.Remedies(err)[0].Cmds) != 0 || report.Remedies(err)[0].Text != "name its server in the address, before a colon (@vm1:prod, say)" {
		t.Errorf("no server: %v %+v", err, report.Remedies(err))
	}
	if _, err := LoadTarget(t.TempDir(), "vm1:prod", nil); err == nil {
		t.Errorf("no config: want an error")
	}
	// An unknown environment names the ones there are, and a config with none says so in
	// words, never an empty list.
	if _, err := LoadTarget(dir, "vm1:missing", nil); err == nil || !strings.HasSuffix(err.Error(), "(environments: bad-mode, prod)") {
		t.Errorf("an unknown environment: %v", err)
	}
	none := t.TempDir()
	write(t, filepath.Join(none, ConfigFile), "project: app\n")
	if _, err := LoadTarget(none, "vm1:prod", nil); err == nil || !strings.HasSuffix(err.Error(), ", which has no environments yet (add one under environments)") {
		t.Errorf("a config with no environments: %v", err)
	}
	// A leftover targets.yaml does nothing.
	old := t.TempDir()
	write(t, filepath.Join(old, "targets.yaml"), "prod:\n  host: h\n  path: /srv/x\n")
	if _, err := LoadTarget(old, "h:prod", nil); err == nil {
		t.Error("targets.yaml was read")
	}
}

// Not parallel: it sets DEVOPSY_HOME and DEVOPSY_SERVER (t.Setenv).
func TestServerAndInstanceVariables(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	dir := t.TempDir()
	write(t, filepath.Join(dir, ConfigFile), "project: shop\ninstances: true\nenvironments:\n  prod: {}\n  staging-eu: {}\n")
	env := map[string]string{}
	projectEnv := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	load := func(addr string) *Target {
		t.Helper()
		tg, err := LoadTarget(dir, addr, projectEnv)
		if err != nil {
			t.Fatalf("%s: %v", addr, err)
		}
		return tg
	}
	if got := EnvironmentVar("staging-eu"); got != "DEVOPSY_SERVER_STAGING_EU" {
		t.Errorf("EnvironmentVar: %s", got)
	}
	env["DEVOPSY_SERVER"] = "vm1"
	env["DEVOPSY_INSTANCE"] = "a"
	if tg := load("prod"); tg.Host != "vm1" || tg.Instance != "a" || tg.Address != "vm1:a/prod" || tg.Path != "shop/a/prod" {
		t.Errorf("from .env: %+v", tg)
	}
	env["DEVOPSY_SERVER_STAGING_EU"] = "eu"
	if tg := load("staging-eu"); tg.Host != "eu" {
		t.Errorf("per environment: %s", tg.Host)
	}
	if tg := load("vm2:prod"); tg.Host != "vm2" || tg.Instance != "a" {
		t.Errorf("address server, variable instance: %+v", tg)
	}
	if _, err := LoadTarget(dir, "vm2:/prod", projectEnv); err == nil || !strings.Contains(err.Error(), "shop needs an instance") {
		t.Errorf("explicitly none: %v", err)
	}
	if tg := load("b/prod"); tg.Instance != "b" || tg.Host != "vm1" {
		t.Errorf("address instance: %+v", tg)
	}
	// A server may hold a port or an IPv6 address, from a variable or
	// the address, which splits at its last ':'; an IPv6 address with a
	// port takes brackets. The address written back splits the same way.
	for addr, want := range map[string][2]string{
		"devopsy@vm1:5369:prod":          {"devopsy@vm1:5369", "devopsy@vm1:5369:a/prod"},
		"vm1:5369:b/prod":                {"vm1:5369", "vm1:5369:b/prod"},
		"devopsy@2001:db8::1:prod":       {"devopsy@2001:db8::1", "devopsy@2001:db8::1:a/prod"},
		"[2001:db8::1]:5369:prod":        {"[2001:db8::1]:5369", "[2001:db8::1]:5369:a/prod"},
		"devopsy@[fe80::1%eth0]:22:prod": {"devopsy@[fe80::1%eth0]:22", "devopsy@[fe80::1%eth0]:22:a/prod"},
	} {
		if tg := load(addr); tg.Host != want[0] || tg.Address != want[1] {
			t.Errorf("%s: %s %s", addr, tg.Host, tg.Address)
		} else if again := load(tg.Address); again.Host != tg.Host || again.Address != tg.Address {
			t.Errorf("%s written back: %s %s", tg.Address, again.Host, again.Address)
		}
	}
	env["DEVOPSY_SERVER"] = "devopsy@vm1:5369"
	if tg := load("b/prod"); tg.Host != "devopsy@vm1:5369" || tg.Address != "devopsy@vm1:5369:b/prod" {
		t.Errorf("a port from a variable: %+v", tg)
	}
	// Anything else with a ':' is refused, its fix the forms a server
	// takes, and so is a server ssh would take for an option (a project's
	// .env setting -oProxyCommand=...) or a shell would read in a hint.
	for _, server := range []string{"ssh://devopsy@vm1:5369", "vm1:prod", "vm1:", "vm1:99999", "2001:db8:", "[vm1]:22", "[::1]5369", "@vm1", "ssh://u@[::1]:22", "vm1 x",
		"-oProxyCommand=x", "-oProxyCommand=x@vm1", "-F@vm1:22", "vm1$(x)", "a`b`@vm1", "u$@vm1"} {
		env["DEVOPSY_SERVER"] = server
		_, err := LoadTarget(dir, "b/prod", projectEnv)
		var f *report.Failure
		if !errors.As(err, &f) || f.Msg != fmt.Sprintf("server %q: not [user@]host[:port]", server) || !strings.Contains(fmt.Sprint(f.Remedies), "~/.ssh/config") {
			t.Errorf("%s: %v", server, err)
		}
	}
	env["DEVOPSY_SERVER"] = "vm1"
	t.Setenv("DEVOPSY_SERVER", "caller")
	if tg := load("prod"); tg.Host != "caller" {
		t.Errorf("caller over .env: %s", tg.Host)
	}
}

// Not parallel: it sets DEVOPSY_HOME and DEVOPSY_INSTANCE (t.Setenv).
func TestInstancesSetting(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	t.Setenv("DEVOPSY_INSTANCE", "")
	dir := t.TempDir()
	write(t, filepath.Join(dir, ConfigFile), "project: shop\ninstances: true\nenvironments:\n  prod: {}\n")
	if _, err := LoadTarget(dir, "vm1:prod", nil); err == nil || !strings.Contains(err.Error(), "shop needs an instance") {
		t.Fatalf("required: %v", err)
	}
	if _, err := LoadTarget(dir, "vm1:/prod", nil); err == nil {
		t.Fatal("required, explicitly none")
	}
	if tg, err := LoadTarget(dir, "vm1:site1/prod", nil); err != nil || tg.Path != "shop/site1/prod" || tg.ComposeName() != "shop-site1-prod" || len(tg.Levels) != 2 {
		t.Fatalf("required, given: %+v %v", tg, err)
	}
	// Leniently, the instance unknown in its path, which InstanceMissing refuses as the strict
	// resolution does; a target with its instance passes.
	tg, err := DescribeTarget(dir, "prod", nil)
	if err != nil || tg.Path != "shop/<instance>/prod" || InstanceMissing(tg) == nil || !strings.Contains(InstanceMissing(tg).Error(), "shop needs an instance") {
		t.Fatalf("describe: %+v %v", tg, err)
	}
	if tg, err := LoadTarget(dir, "vm1:site1/prod", nil); err != nil || InstanceMissing(tg) != nil {
		t.Fatalf("an instance given, missing: %v", InstanceMissing(tg))
	}
	if tg, err := LoadTarget(dir, "vm1:prod", func(k string) (string, bool) { return "site2", k == "DEVOPSY_INSTANCE" }); err != nil || tg.Instance != "site2" {
		t.Fatalf("required, from .env: %+v %v", tg, err)
	}
	// A map turns instances on as true does, an empty one too, and never restricts names: an
	// instance it does not list resolves like any, taking nothing.
	for name, instances := range map[string]string{"a map": "instances:\n  site1:\n    env: {SIZE: big}\n", "an empty map": "instances: {}\n"} {
		mapped := t.TempDir()
		write(t, filepath.Join(mapped, ConfigFile), "project: shop\n"+instances+"environments:\n  prod: {}\n")
		if _, err := LoadTarget(mapped, "vm1:prod", nil); err == nil || !strings.Contains(err.Error(), "shop needs an instance") {
			t.Errorf("%s, no instance named: %v", name, err)
		}
		if tg, err := LoadTarget(mapped, "vm1:site2/prod", nil); err != nil || tg.Path != "shop/site2/prod" || len(tg.Env) != 0 {
			t.Errorf("%s, an instance it does not list: %+v %v", name, tg, err)
		}
		// true in the local file is an empty map: instances stay on, the project's entries kept.
		write(t, filepath.Join(mapped, LocalConfigFile), "instances: true\n")
		if tg, err := LoadTarget(mapped, "vm1:site1/prod", nil); err != nil || (tg.Env["SIZE"] == "big") != (name == "a map") {
			t.Errorf("%s under true in the local file: %+v %v", name, tg, err)
		}
		// false there turns them off on that machine, over a map too.
		write(t, filepath.Join(mapped, LocalConfigFile), "instances: false\n")
		if _, err := LoadTarget(mapped, "vm1:site1/prod", nil); err == nil || !strings.Contains(err.Error(), "shop has no instances") {
			t.Errorf("%s under false in the local file: %v", name, err)
		}
		if tg, err := LoadTarget(mapped, "vm1:prod", nil); err != nil || tg.Path != "shop/prod" {
			t.Errorf("%s under false in the local file, no instance named: %+v %v", name, tg, err)
		}
	}
	write(t, filepath.Join(dir, LocalConfigFile), "instances: false\n")
	if _, err := LoadTarget(dir, "vm1:a/prod", nil); err == nil || !strings.Contains(err.Error(), "shop has no instances (instances: true in config.yaml turns them on), but the address names a") {
		t.Fatalf("false: %v", err)
	}
	t.Setenv("DEVOPSY_INSTANCE", "a")
	if _, err := LoadTarget(dir, "vm1:prod", nil); err == nil || !strings.Contains(err.Error(), "but DEVOPSY_INSTANCE names a") {
		t.Fatalf("false, from the variable: %v", err)
	}
	if tg, err := LoadTarget(dir, "vm1:/prod", nil); err != nil || tg.Instance != "" {
		t.Fatalf("false, explicitly none: %+v %v", tg, err)
	}
	// Aliases take their instance from to: only.
	home := t.TempDir()
	t.Setenv("DEVOPSY_HOME", home)
	write(t, UserConfigFile(), "aliases:\n  site: {to: \"vm1:b/prod\", project: shop}\n  plain: {to: \"vm1:main\", project: traefik}\n")
	if tg, err := LoadTarget(dir, "site", nil); err != nil || tg.Instance != "b" || tg.Path != "shop/b/prod" {
		t.Fatalf("alias with an instance: %+v %v", tg, err)
	}
	if tg, err := LoadTarget(dir, "plain", nil); err != nil || tg.Instance != "" || tg.Path != "traefik/main" {
		t.Fatalf("alias, DEVOPSY_INSTANCE set: %+v %v", tg, err)
	}
}

// Not parallel: it sets DEVOPSY_HOME (t.Setenv).
func TestConfigErrors(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	for name, config := range map[string]string{
		"no project":         "environments:\n  prod: {}\n",
		"bad project":        "project: My App\nenvironments:\n  prod: {}\n",
		"unknown key":        "project: app\nprod: {}\n",
		"targets":            "project: app\ntargets:\n  prod: {}\n",
		"host":               "project: app\nenvironments:\n  prod: {host: h}\n",
		"root in a project":  "project: app\nreleases: {root: /srv}\nenvironments:\n  prod: {}\n",
		"max_keep":           "project: app\nreleases: {max_keep: 9}\nenvironments:\n  prod: {}\n",
		"instances":          "project: app\ninstances: required\nenvironments:\n  prod: {}\n",
		"path":               "project: app\nenvironments:\n  prod: {path: /srv/app}\n",
		"server in defaults": "project: app\ndefaults: {server: vm1}\nenvironments:\n  prod: {}\n",
		"unknown step":       "project: app\nenvironments:\n  prod: {release: {remote: deploy}}\n",
		"bare before step":   "project: app\nenvironments:\n  prod: {release: {before: [image], run: deploy}}\n",
		"local after remote": "project: app\nenvironments:\n  prod: {release: {before: [remote: a, local: b], run: deploy}}\n",
		"remote after local": "project: app\nenvironments:\n  prod: {release: {after: [local: a, remote: b], run: deploy}}\n",
		"step with two keys": "project: app\nenvironments:\n  prod: {release: {after: [{local: a, remote: b}], run: deploy}}\n",
		"bad pattern":        "project: app\nenvironments:\n  \"pr/*\": {}\n",
		"aliases":            "project: app\naliases: {}\nenvironments:\n  prod: {}\n",
		"missing parent":     "project: app\nenvironments:\n  prod: {}\n  dev: {parent: stage}\n",
		"pattern parent":     "project: app\nenvironments:\n  \"pr-*\": {}\n  prod: {parent: \"pr-*\"}\n",
		"mutual parents":     "project: app\nenvironments:\n  a: {parent: b}\n  b: {parent: a}\n",
		"parent cycle":       "project: app\nenvironments:\n  a: {parent: b}\n  b: {parent: c}\n  c: {parent: a}\n  \"pr-*\": {parent: a}\n",
		"inherit a string":   "project: app\nenvironments:\n  prod: {inherit: DB}\n",
		"inherit a bad name": "project: app\nenvironments:\n  prod: {inherit: [DB-X]}\n",
		"inherit DEVOPSY_":   "project: app\nenvironments:\n  prod: {inherit: [DEVOPSY_DOMAINS]}\n",
		"inherit compose":    "project: app\ndefaults: {inherit: [COMPOSE_PROJECT_NAME]}\nenvironments:\n  prod: {}\n",
		"inherit twice":      "project: app\nenvironments:\n  prod: {inherit: [DB, DB]}\n",
		// What Docker and compose read themselves: a child's server would run what its parent names.
		"inherit DOCKER_CONFIG":    "project: app\nenvironments:\n  prod: {inherit: [DOCKER_CONFIG]}\n",
		"inherit COMPOSE_PROFILES": "project: app\nenvironments:\n  prod: {inherit: [COMPOSE_PROFILES]}\n",
		"inherit LD_PRELOAD":       "project: app\nenvironments:\n  prod: {inherit: [LD_PRELOAD]}\n",
		// Environment names are lowercase: the compose name lowercases them, so Prod and prod
		// would be two directories and two uids for one set of containers.
		"uppercase environment": "project: app\nenvironments:\n  prod: {}\n  Stage: {}\n",
		"a uid in env":          "project: app\nenvironments:\n  prod: {env: {DEVOPSY_PROJECT_UID: '1'}}\n",
		"uppercase pattern":     "project: app\nenvironments:\n  prod: {}\n  \"PR-*\": {}\n",
		// Names are lowercase letters and digits with single - between them: - is _ in the
		// server variables and __ parts an instance from its environment, so stage_demo,
		// stage.demo and stage-demo would read one variable, and a doubled, leading or
		// trailing - could read as that __.
		"_ in an environment":       "project: app\nenvironments:\n  prod: {}\n  stage_demo: {}\n",
		". in an environment":       "project: app\nenvironments:\n  prod: {}\n  stage.demo: {}\n",
		"doubled - in an env":       "project: app\nenvironments:\n  prod: {}\n  stage--demo: {}\n",
		"leading - in an env":       "project: app\nenvironments:\n  prod: {}\n  -stage: {}\n",
		"trailing - in an env":      "project: app\nenvironments:\n  prod: {}\n  stage-: {}\n",
		"doubled - in a pattern":    "project: app\nenvironments:\n  prod: {}\n  \"pr--*\": {}\n",
		"_ in a pattern":            "project: app\nenvironments:\n  prod: {}\n  \"pr_*\": {}\n",
		"doubled - in the project":  "project: a--b\nenvironments:\n  prod: {}\n",
		"trailing - in the project": "project: app-\nenvironments:\n  prod: {}\n",
	} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, ConfigFile), config)
		if _, err := LoadTarget(dir, "vm1:prod", nil); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	// instances: is true, false or a map whose keys are instances' names, never a pattern,
	// each entry taking env alone: the error names what it takes. Resolved at an instance,
	// which the config alone would refuse otherwise.
	for name, c := range map[string]struct{ instances, want string }{
		"neither a bool nor a map": {"[site1]", "instances: true, false, or a map of instances"},
		"a key that is no name":    {"{Site_1: {}}", `instances: "Site_1": lowercase letters, digits and - between them, never a pattern`},
		"a pattern":                {`{"site-*": {}}`, `instances: "site-*": lowercase letters, digits and - between them, never a pattern`},
		"an entry's unknown key":   {"{site1: {mode: image}}", `instances: site1: unknown key "mode" (env)`},
		"an entry that is no map":  {"{site1: big}", "instances: site1: "},
		"an entry's env no map":    {"{site1: {env: [A]}}", "instances: site1: "},
	} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, ConfigFile), "project: app\ninstances: "+c.instances+"\nenvironments:\n  prod: {}\n")
		if _, err := LoadTarget(dir, "vm1:site1/prod", nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("instances, %s: %v, want an error holding %q", name, err, c.want)
		}
	}
	// A node written as a YAML alias (*name) is checked as the node it stands for, an
	// instance's entry, defaults: and an environment alike: an entry takes env alone whatever
	// its anchor's node holds, or the operator's devopsy would layer a mode and steps the
	// server's never does. A null key (~, null) is refused where a name is, in the map and in
	// one it merges, never dropped with its entry.
	for name, c := range map[string]struct{ config, want string }{
		"an entry by alias of an environment":   {"environments:\n  prod: &p {mode: image, release: deploy, inherit: [A]}\ninstances:\n  site1: *p\n", `instances: site1: unknown key "mode" (env)`},
		"defaults by alias of an environment":   {"environments:\n  prod: {}\n  dev: &d {parent: prod}\ndefaults: *d\n", `defaults: unknown key "parent"`},
		"an environment by alias, a bad parent": {"instances:\n  site1: {}\ndefaults:\n  env: &e {A: b}\nenvironments:\n  prod: {parent: *e}\n", "prod: parent: the name of another environment"},
		"instances by alias of a map":           {"defaults:\n  env: &e {A: b}\ninstances: *e\nenvironments:\n  prod: {}\n", `instances: "A": lowercase letters`},
		"a ~ key under instances":               {"instances:\n  ~: {env: {A: b}}\nenvironments:\n  prod: {}\n", "instances: a null key (~): each key is an instance's name"},
		"a null key under instances":            {"instances:\n  null: {env: {A: b}}\nenvironments:\n  prod: {}\n", `instances: a null key (null): each key is an instance's name; for an instance named null, write "null" in quotes`},
		"a null key in a map instances merges":  {"instances:\n  <<: {~: {}}\n  site1: {}\nenvironments:\n  prod: {}\n", "instances: a null key (~): each key is an instance's name"},
		"a null key under environments":         {"instances: true\nenvironments:\n  prod: {}\n  ~: {}\n", "environments: a null key (~): each key is an environment's name or a pattern"},
		"a key written null, environments":      {"instances: true\nenvironments:\n  prod: {}\n  null: {}\n", `environments: a null key (null): each key is an environment's name or a pattern; for an environment named null, write "null" in quotes`},
		"a key left out under instances":        {"instances:\n  ?\n  : {}\nenvironments:\n  prod: {}\n", "instances: a value with no key: each key is an instance's name"},
	} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, ConfigFile), "project: app\n"+c.config)
		if _, err := LoadTarget(dir, "vm1:site1/prod", nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error holding %q", name, err, c.want)
		}
	}
	// An env written by alias removes what its ~ names, as one written in place does.
	byAlias := t.TempDir()
	write(t, filepath.Join(byAlias, ConfigFile), "project: app\ndefaults:\n  env: {A: one, B: two}\nenvironments:\n  dev: {env: &e {A: ~}}\n  prod: {env: *e}\n")
	if tg, err := LoadTarget(byAlias, "vm1:prod", nil); err != nil || !maps.Equal(tg.Env, map[string]string{"B": "two"}) {
		t.Errorf("an env by alias with a ~: %v %v, want B alone", tg, err)
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, ConfigFile), "project: app\nenvironments:\n  prod: {}\n")
	if _, err := LoadTarget(dir, "vm1:Prod", nil); err == nil || !strings.Contains(err.Error(), "lowercase") {
		t.Errorf("an uppercase address: %v, want an error naming lowercase", err)
	}
}

// A config is read written out (ReadYAML), so what an alias (*name) stands for and what a
// merge (<<) brings are checked and read as the same words written in place, at any depth:
// a snapshots: kind and its keep, an env's values and keys, an inherit: item, a step, and a
// server's own settings. A null (~) removes what is below however it is written, a keep is
// the value its anchor is on, never the anchor's name, and a null key under env:, which a
// decode into names would drop with its value, is refused as one under instances: is. What
// the text written out would decode to otherwise than the text is refused: a key written as
// an alias of a <<, which is a key named <<, a scalar tagged !!binary, a merge the YAML
// library refuses.
func TestConfigReadWrittenOut(t *testing.T) {
	t.Parallel()
	parse := func(config string) (*configFile, error) {
		return parseConfigFile("config.yaml", []byte("project: app\n"+config), false)
	}
	const manual = "manual: keep: all is for release snapshots only"
	// One key more than maxYAMLKeys, with the A beside them.
	var many strings.Builder
	for i := range maxYAMLKeys {
		fmt.Fprintf(&many, "K%d: v, ", i)
	}
	manyKeys := many.String()
	for name, c := range map[string]struct{ config, want string }{
		"manual: {keep: all} in place":             {"environments:\n  prod:\n    snapshots:\n      manual: {keep: all}\n", manual},
		"manual by alias of {keep: all}":           {"environments:\n  prod:\n    snapshots:\n      release: &r {keep: all}\n      manual: *r\n", manual},
		"manual by alias, in defaults":             {"defaults:\n  snapshots: {release: &r {keep: all}, manual: *r}\nenvironments:\n  prod: {}\n", manual},
		"manual merging {keep: all}":               {"environments:\n  prod:\n    snapshots:\n      release: &r {keep: all}\n      manual: {<<: *r, enabled: true}\n", manual},
		"a key by alias of a null, instances":      {"defaults:\n  env: {A: &n ~}\ninstances:\n  *n : {env: {B: c}}\nenvironments:\n  prod: {}\n", "instances: a null key (~): each key is an instance's name"},
		"a key by alias of a null, environments":   {"defaults:\n  env: {A: &n ~}\nenvironments:\n  prod: {}\n  *n : {mode: image}\n", "environments: a null key (~): each key is an environment's name or a pattern"},
		"a NULL key under defaults' env":           {"defaults:\n  env: {NULL: x}\nenvironments:\n  prod: {}\n", `defaults: env: a null key (NULL): each key is a variable's name; for a variable named NULL, write "NULL" in quotes`},
		"a NULL key under an entry's env":          {"instances:\n  site1: {env: {NULL: x}}\nenvironments:\n  prod: {}\n", `instances: site1: env: a null key (NULL): each key is a variable's name; for a variable named NULL, write "NULL" in quotes`},
		"a NULL key under an environment's env":    {"environments:\n  prod: {env: {NULL: x}}\n", `prod: env: a null key (NULL): each key is a variable's name; for a variable named NULL, write "NULL" in quotes`},
		"a ~ key under an env":                     {"environments:\n  prod: {env: {~: x}}\n", "prod: env: a null key (~): each key is a variable's name"},
		"a key left out under an env":              {"environments:\n  prod:\n    env:\n      ?\n      : x\n", "prod: env: a value with no key: each key is a variable's name"},
		"an env key by alias of a null":            {"environments:\n  dev: {env: {A: &n ~}}\n  prod: {env: {*n : x}}\n", "prod: env: a null key (~): each key is a variable's name"},
		"a null key a map an env merges brings":    {"environments:\n  prod: {env: {<<: {~: x}, B: two}}\n", "prod: env: a null key (~): each key is a variable's name"},
		"an env key by alias and written in place": {"environments:\n  dev: {env: {K: &k A}}\n  prod: {env: {*k : one, A: two}}\n", `mapping key "A" already defined`},
		"an entry merging an environment":          {"environments:\n  prod: &p {mode: image}\ninstances:\n  site1: {<<: *p}\n", `instances: site1: unknown key "mode" (env)`},
		"an inherit: item by alias of no name":     {"environments:\n  prod: {env: {A: &a a-b}, inherit: [*a]}\n", `inherit: "a-b" is not a variable name`},
		// A key written as an alias of a << is a key named <<, never a merge of what is under it.
		"an env key by alias of a <<":     {"defaults:\n  &m <<: {mode: image}\nenvironments:\n  prod: {env: {*m : {A: ~, B: two}}}\n", "cannot unmarshal !!map into string"},
		"an environment by alias of a <<": {"defaults:\n  &m <<: {mode: image}\nenvironments:\n  prod: {}\n  *m : {~: {mode: image}}\n", `environments: "<<": lowercase letters`},
		"an instance by alias of a <<":    {"defaults:\n  &m <<: {mode: image}\ninstances:\n  *m : {~: {env: {A: b}}}\nenvironments:\n  prod: {}\n", `instances: "<<": lowercase letters`},
		// A !!binary scalar decodes to what its text encodes (COMPOSE_FILE here, KEY below).
		"an inherit: item tagged !!binary":        {"environments:\n  prod: {inherit: [!!binary Q09NUE9TRV9GSUxF]}\n", "config.yaml: yaml: line 3: !!binary is not accepted: write the decoded value, without the tag"},
		"an env key tagged !!binary":              {"environments:\n  prod: {env: {!!binary S0VZ: ~}}\n", "config.yaml: yaml: line 3: !!binary is not accepted: write the decoded value, without the tag"},
		"an env of more keys than the pass takes": {"environments:\n  prod:\n    env: {A: b, " + manyKeys + "}\n", "config.yaml: yaml: line 4: mapping exceeds 10000 keys, merged keys (<<) included"},
		"a merged env holding a key twice":        {"environments:\n  prod: {env: {A: own, <<: {A: one, A: two}}}\n", `mapping key "A" already defined`},
		"an env merging a list by its alias":      {"x: &l [{A: one}]\nenvironments:\n  prod: {env: {<<: *l}}\n", "map merge requires map or sequence of maps"},
	} {
		if _, err := parse(c.config); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error holding %q", name, err, c.want)
		}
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
			t.Errorf("A: ~ %s: %v", name, err)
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
	// An own value stays over a null a merge brings, and a null over a merged value removes.
	f, err := parse("environments:\n  dev: {env: &e {A: ~, B: merged}}\n  prod: {env: {<<: *e, A: own, B: ~}}\n")
	if err != nil {
		t.Fatal(err)
	}
	if tg := f.environments["prod"]; tg.Env["A"] != "own" || tg.nulls["env.A"] || !tg.nulls["env.B"] || len(tg.Env) != 1 {
		t.Errorf("own over a merged null, a null over a merged value: env %q, nulls %v", tg.Env, tg.nulls)
	}
	// A target's node that merges another takes its keys, its own over them, each whole.
	f, err = parse("environments:\n  dev: &d {mode: image, releases: {keep: 3}, env: {A: one}}\n  prod: {<<: *d, env: {B: two}}\n")
	if err != nil {
		t.Fatalf("an environment merging another: %v", err)
	}
	if tg := f.environments["prod"]; tg.Mode != "image" || tg.Releases == nil || tg.Releases.Keep != 3 || !maps.Equal(tg.Env, map[string]string{"B": "two"}) {
		t.Errorf("an environment merging another: %+v, env %v", tg, tg.Env)
	}
	// A snapshots: keep by alias of a null goes back to what is below, as keep: ~ does.
	f, err = parse("defaults:\n  snapshots: {release: {keep: &n ~}, manual: {keep: 3}}\nenvironments:\n  prod: {snapshots: {manual: {keep: *n}}}\n")
	if err != nil || !f.environments["prod"].nulls["snapshots.manual.keep"] {
		t.Errorf("snapshots: {manual: {keep: *n}}, n a null: manual's keep not removed (%v)", err)
	}
	// A keep by alias is the value its anchor is on, whatever the anchor is named.
	f, err = parse("environments:\n  dev: {snapshots: {release: {keep: &all 5}}}\n  prod: {snapshots: {release: {keep: *all}}}\n")
	if err != nil {
		t.Fatalf("release: {keep: *all}, its anchor on 5: %v", err)
	}
	if keep := f.environments["prod"].Snapshots.Release.Keep; keep != 5 {
		t.Errorf("release: {keep: *all}, its anchor on 5: a keep of %d, want 5", keep)
	}
	// An inherit: item by alias of a name is that name, and a step by alias that step.
	f, err = parse("environments:\n  prod: {env: {A: &a A}, inherit: [*a], release: {before: [&s {local: build}], after: [*s]}}\n  dev: {parent: prod}\n")
	if err != nil {
		t.Fatalf("an inherit: item and a step by alias: %v", err)
	}
	if tg := f.environments["prod"]; !slices.Equal(tg.Inherit, []string{"A"}) || !slices.Equal(tg.Release.After, []Step{{Cmd: "build"}}) {
		t.Errorf("an inherit: item and a step by alias: inherit %v, after %+v", tg.Inherit, tg.Release.After)
	}
	// A server's own settings alike: a value by alias is the value, an alias's entry by
	// alias the entry, and an unknown key a merge brings is refused as one written there.
	u, err := parseConfigFile("config.yaml", []byte("gc: {containers: &d 6h, build_cache: *d}\naliases:\n  a: &x {to: \"vm1:main\"}\n  b: *x\n"), true)
	if err != nil {
		t.Fatalf("a server's settings by alias: %v", err)
	}
	if u.gc.Containers != 6*time.Hour || u.gc.BuildCache != 6*time.Hour || u.aliases["b"].To != "vm1:main" {
		t.Errorf("a server's settings by alias: gc %+v, aliases %+v", u.gc, u.aliases)
	}
	if _, err := parseConfigFile("config.yaml", []byte("aliases:\n  a: &x {to: \"vm1:main\"}\ngc: {<<: *x}\n"), true); err == nil || !strings.Contains(err.Error(), `gc: unknown key "to"`) {
		t.Errorf("gc: merging an alias's entry: %v, want its key refused", err)
	}
	// ConfigSecrets reads the same tree: a list written once, named twice.
	if secrets, ok := ConfigSecrets([]byte("project: app\npublic: &s [A_*, B]\nsecrets: *s\n")); !ok || !slices.Equal(secrets, []string{"A_*", "B"}) {
		t.Errorf("secrets: by alias of a list: %v %v", secrets, ok)
	}
}

// Not parallel: it sets DEVOPSY_HOME (t.Setenv).
func TestDefaultsAndLocal(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	dir := t.TempDir()
	write(t, filepath.Join(dir, ConfigFile), `
project: app
releases: {keep: 3}
defaults:
  mode: image
  env:
    CERTRESOLVER: acmedns
    SITE: shared
    DEVOPSY_WILDCARD_DOMAIN: vm1.example.com
  release: {before: [local: image], prepare: secrets, run: deploy}
  rollback: deploy
  reload: deploy
environments:
  prod:
    env:
      SITE: prod
  demo:
    releases: {keep: 1}
    release: deploy --fast
    reload: reload --quick
    env:
      DEVOPSY_WILDCARD_DOMAIN: ""
      CERTRESOLVER: ~
  staging: {}
  child:
    parent: prod
    inherit: [DB]
    snapshots: {manual: {keep: 2}}
    env:
      A: one
      B: two
`)
	write(t, filepath.Join(dir, LocalConfigFile), `
defaults:
  env:
    SITE: local
environments:
  staging:
    mode: build
  demo:
    env:
      SITE: mine
  child:
    parent: ~
    env:
      A: ~
      B: local
  mine: {}
`)
	prod, err := LoadTarget(dir, "vm1:prod", nil)
	if err != nil {
		t.Fatal(err)
	}
	if prod.Mode != ModeImage || prod.Release.Run != "deploy" || len(prod.Release.Before) != 1 || prod.Release.Before[0].Remote || len(prod.Release.Prepare) != 1 || prod.Rollback == nil || prod.Rollback.Run != "deploy" || prod.Reload != "deploy" || prod.Keep != 3 {
		t.Errorf("prod: %+v", prod)
	}
	if prod.Env["SITE"] != "prod" || prod.Env["CERTRESOLVER"] != "acmedns" || prod.Env["DEVOPSY_WILDCARD_DOMAIN"] != "vm1.example.com" {
		t.Errorf("prod env: %v", prod.Env)
	}
	demo, err := LoadTarget(dir, "vm1:demo", nil)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := demo.Env["DEVOPSY_WILDCARD_DOMAIN"]; !ok || v != "" {
		t.Errorf("an empty value is kept: %v", demo.Env)
	}
	if _, ok := demo.Env["CERTRESOLVER"]; ok {
		t.Errorf("null removes a default: %v", demo.Env)
	}
	// The local file's demo changes one key, merged over the project's
	// demo as defaults: are: the rest stays the project's, and says so.
	if demo.Env["SITE"] != "mine" || demo.Keep != 1 || demo.Release.Run != "deploy --fast" || demo.Reload != "reload --quick" || len(demo.Release.Before) != 0 {
		t.Errorf("demo: %+v", demo)
	}
	local, project := filepath.Join(dir, LocalConfigFile), filepath.Join(dir, ConfigFile)
	if demo.From["env.SITE"] != local || demo.From["release"] != project || demo.From["env.DEVOPSY_WILDCARD_DOMAIN"] != project {
		t.Errorf("demo's origins: %v", demo.From)
	}
	if staging, err := LoadTarget(dir, "vm1:staging", nil); err != nil || staging.Mode != ModeBuild || staging.Release == nil || staging.Release.Run != "deploy" {
		t.Errorf("local merges over an environment: %+v %v", staging, err)
	}
	// ~ removes what the project's environment sets, a parent included.
	child, err := LoadTarget(dir, "vm1:child", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := child.Env["A"]; ok || child.Env["B"] != "local" || child.Env["SITE"] != "local" || child.Parent != "" || child.From["parent"] != "" || len(child.Inherit) != 1 || child.SnapshotsManual.Keep != 2 {
		t.Errorf("child: parent %q, env %v, inherit %v, snapshots %+v, origins %v", child.Parent, child.Env, child.Inherit, child.SnapshotsManual, child.From)
	}
	if _, err := LoadTarget(dir, "vm1:mine", nil); err != nil {
		t.Errorf("local-only environment: %v", err)
	}
}

// An instance's entry gives its instance its env between defaults: and an environment's own,
// outermost first as the address's scopes are: an environment that sets a key itself wins over
// its instance's entry, which wins over defaults:. ~ removes a key from the level below, ""
// stays an empty value, the local file's entry merges over the project's, each value says
// where it came from, and with no instance known (a lenient resolve) no entry applies. A name
// devopsy reserves, or that is no variable's, is refused for its entry's instance alone, the
// message naming the entry.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv).
func TestInstanceEnv(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	t.Setenv("DEVOPSY_INSTANCE", "")
	dir := t.TempDir()
	write(t, filepath.Join(dir, ConfigFile), `
project: shop
defaults:
  release: deploy
  env:
    SIZE: medium
    REGION: eu
    GONE: default
    EMPTIED: default
    LOCAL: default
instances:
  site1:
    env:
      SIZE: big
      SITE_ID: "1"
      GONE: ~
      EMPTIED: ""
      DROPPED: by-site1
      LOCAL: project
  site2: {}
  site3: ~
  bad-name:
    env: {NOT-A-NAME: x}
  reserved:
    env: {DEVOPSY_UID: "1"}
environments:
  prod: {}
  dev:
    env:
      SIZE: small
      DROPPED: ~
      REGION: ""
  "pr-*":
    env: {SIZE: tiny}
  bad-env:
    env: {NOT-A-NAME: x}
`)
	write(t, filepath.Join(dir, LocalConfigFile), `
instances:
  site1:
    env:
      LOCAL: mine
      SITE_ID: ~
  site4:
    env: {SIZE: huge}
`)
	project, local := filepath.Join(dir, ConfigFile), filepath.Join(dir, LocalConfigFile)
	load := func(addr string) *Target {
		t.Helper()
		tg, err := LoadTarget(dir, addr, nil)
		if err != nil {
			t.Fatalf("%s: %v", addr, err)
		}
		return tg
	}
	same := func(what string, tg *Target, env, from map[string]string) {
		t.Helper()
		if !maps.Equal(tg.Env, env) {
			t.Errorf("%s: env %v, want %v", what, tg.Env, env)
		}
		for k, want := range from {
			if got := tg.From["env."+k]; got != want {
				t.Errorf("%s: %s comes from %q, want %q", what, k, got, want)
			}
		}
	}
	entry := func(name, file string) string { return "instances: " + name + " in " + file }
	// The entry over defaults:, the local file's entry over the project's: its ~ removes
	// defaults:' key, the local file's ~ the project's entry's.
	same("site1/prod", load("vm1:site1/prod"),
		map[string]string{"SIZE": "big", "REGION": "eu", "EMPTIED": "", "DROPPED": "by-site1", "LOCAL": "mine"},
		map[string]string{"SIZE": entry("site1", project), "REGION": "defaults in " + project, "EMPTIED": entry("site1", project), "LOCAL": entry("site1", local), "GONE": "", "SITE_ID": ""})
	// The environment's own over its instance's entry: its value, its empty value and its ~,
	// which removes the entry's key and defaults:' alike.
	same("site1/dev", load("vm1:site1/dev"),
		map[string]string{"SIZE": "small", "REGION": "", "EMPTIED": "", "LOCAL": "mine"},
		map[string]string{"SIZE": project, "REGION": project, "DROPPED": "", "LOCAL": entry("site1", local)})
	// An entry with nothing ({} or ~), and an instance with none, take defaults: alone.
	for _, instance := range []string{"site2", "site3", "site9"} {
		same(instance+"/prod", load("vm1:"+instance+"/prod"),
			map[string]string{"SIZE": "medium", "REGION": "eu", "GONE": "default", "EMPTIED": "default", "LOCAL": "default"},
			map[string]string{"SIZE": "defaults in " + project})
	}
	// An entry of the local file alone.
	if tg := load("vm1:site4/prod"); tg.Env["SIZE"] != "huge" || tg.From["env.SIZE"] != entry("site4", local) {
		t.Errorf("site4/prod: %v %v", tg.Env, tg.From)
	}
	// Each value's origin, the config key it is under and its file: defaults, the instance's
	// entry, or the environment's own key as written, a pattern's too, and none for a key no
	// config sets.
	for _, c := range []struct{ addr, k, key, file string }{
		{"vm1:site1/prod", "REGION", "defaults", project},
		{"vm1:site1/prod", "SIZE", "instances: site1", project},
		{"vm1:site1/prod", "LOCAL", "instances: site1", local},
		{"vm1:site1/dev", "SIZE", "environments: dev", project},
		{"vm1:site1/pr-12", "SIZE", "environments: pr-*", project},
		{"vm1:site1/pr-12", "SITE_ID", "", ""},
	} {
		if key, file := load(c.addr).EnvOrigin(c.k); key != c.key || file != c.file {
			t.Errorf("%s: %s's origin is %q in %q, want %q in %q", c.addr, c.k, key, file, c.key, c.file)
		}
	}
	if got := OriginWords("instances: site1", "config.yaml"); got != "instances: site1 in config.yaml" {
		t.Errorf("an origin's words: %q", got)
	}
	// No instance known: no entry applies, and nothing is refused.
	tg, err := DescribeTarget(dir, "prod", nil)
	if err != nil || tg.Env["SIZE"] != "medium" || tg.Env["DROPPED"] != "" {
		t.Errorf("no instance known: %+v %v", tg, err)
	}
	// A name no variable has, or one devopsy reserves, refuses its entry's instance alone, by
	// the entry.
	for instance, want := range map[string]string{
		"bad-name": `environment "prod": env (` + entry("bad-name", project) + `): "NOT-A-NAME" is not a variable name`,
		"reserved": `environment "prod": env (` + entry("reserved", project) + `): DEVOPSY_UID is devopsy's`,
	} {
		if _, err := LoadTarget(dir, "vm1:"+instance+"/prod", nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s/prod: %v, want an error holding %q", instance, err, want)
		}
	}
	// An environment's own key is named the same way, by the key it is under, as every origin is.
	if _, err := LoadTarget(dir, "vm1:site1/bad-env", nil); err == nil || !strings.Contains(err.Error(), `environment "bad-env": env (environments: bad-env in `+project+`): "NOT-A-NAME" is not a variable name`) {
		t.Errorf("site1/bad-env: %v, want the environment's key named as its origin", err)
	}
}

// Not parallel: it sets DEVOPSY_HOME (t.Setenv).
func TestAliases(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DEVOPSY_HOME", home)
	src := t.TempDir()
	write(t, filepath.Join(src, ".devopsy", ConfigFile), "project: traefik\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  main: {}\n")
	write(t, filepath.Join(home, ConfigFile), `
aliases:
  vm1-traefik: {source: `+src+`, to: "vm1:main"}
  bare: {project: thing, to: "vm2:x/live"}
  prod: {project: thing, to: "vm3:live"}
  nothing: {to: "vm1:main"}
`)
	tr, err := LoadTarget("", "vm1-traefik", nil)
	if err != nil || !tr.User || tr.Alias != "vm1-traefik" || tr.Address != "vm1:main" || tr.Path != "traefik/main" || tr.ComposeName() != "traefik-main" || tr.Mode != ModeImage || tr.Release == nil {
		t.Fatalf("alias with source: %+v %v", tr, err)
	}
	if ok, _ := tr.ReleasesHere(""); ok {
		t.Error("an alias releases only from its source")
	}
	if ok, why := tr.ReleasesHere(filepath.Join(src, ".devopsy")); !ok {
		t.Errorf("from its source: %s", why)
	}
	if b, err := LoadTarget("", "bare", nil); err != nil || b.Path != "thing/x/live" || b.Host != "vm2" {
		t.Fatalf("alias with project: %+v %v", b, err)
	}
	if _, err := LoadTarget("", "nothing", nil); err == nil {
		t.Fatal("alias without source or project")
	}
	// An alias with source: takes its source's config whole, its instances' entries included,
	// at the instance its to: names; one with project: alone has no config, so none.
	sites := t.TempDir()
	write(t, filepath.Join(sites, ".devopsy", ConfigFile), "project: shop\ninstances:\n  site1:\n    env: {SITE_ID: \"1\"}\nenvironments:\n  prod: {}\n")
	write(t, filepath.Join(home, ConfigFile), "aliases:\n  site1: {source: "+sites+", to: \"vm1:site1/prod\"}\n  site2: {source: "+sites+", to: \"vm1:site2/prod\"}\n  bare: {project: shop, to: \"vm2:site1/prod\"}\n")
	for alias, want := range map[string]string{"site1": "1", "site2": "", "bare": ""} {
		if tg, err := LoadTarget("", alias, nil); err != nil || tg.Env["SITE_ID"] != want {
			t.Errorf("alias %s: SITE_ID %q, want %q (%v)", alias, tg.Env["SITE_ID"], want, err)
		}
	}
	write(t, filepath.Join(home, ConfigFile), `
aliases:
  vm1-traefik: {source: `+src+`, to: "vm1:main"}
  bare: {project: thing, to: "vm2:x/live"}
  prod: {project: thing, to: "vm3:live"}
  nothing: {to: "vm1:main"}
`)
	if _, err := LoadTarget("", "missing", nil); err == nil || !strings.Contains(err.Error(), "vm1-traefik") {
		t.Fatalf("missing alias should list the others: %v", err)
	}
	// Inside a project, its environment of the same name wins.
	project := t.TempDir()
	write(t, filepath.Join(project, ConfigFile), "project: app\nenvironments:\n  prod: {}\n")
	if p, err := LoadTarget(project, "vm1:prod", nil); err != nil || p.User || p.Host != "vm1" {
		t.Fatalf("project environment wins: %+v %v", p, err)
	}
	if v, err := LoadTarget(project, "vm1-traefik", nil); err != nil || !v.User {
		t.Fatalf("alias from a project: %+v %v", v, err)
	}
	names := []string{}
	for _, tg := range Targets(project) {
		names = append(names, tg.Name)
	}
	if strings.Join(names, " ") != "prod bare nothing prod vm1-traefik" {
		t.Errorf("Targets: %q", names)
	}
}

// Not parallel: it sets DEVOPSY_HOME, DEVOPSY_SERVER_PR and
// DEVOPSY_SERVER_PR_9 (t.Setenv).
func TestPatterns(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	dir := t.TempDir()
	write(t, filepath.Join(dir, ConfigFile), `
project: shop
environments:
  prod: {}
  "pr-*": {releases: {keep: 1}}
  "pr-big-*": {mode: image}
  "*-a": {}
  "x-*": {}
`)
	pr, err := LoadTarget(dir, "vm1:pr-123", nil)
	if err != nil || pr.Name != "pr-123" || pr.Pattern != "pr-*" || pr.Path != "shop/pr-123" || pr.Keep != 1 || pr.ComposeName() != "shop-pr-123" {
		t.Fatalf("pattern: %+v %v", pr, err)
	}
	if big, err := LoadTarget(dir, "vm1:pr-big-1", nil); err != nil || big.Pattern != "pr-big-*" {
		t.Fatalf("most specific: %+v %v", big, err)
	}
	if _, err := LoadTarget(dir, "vm1:x-a", nil); err == nil || !strings.Contains(err.Error(), "several patterns") {
		t.Fatalf("tie: %v", err)
	}
	if _, err := LoadTarget(dir, "vm1:pr-", nil); err == nil {
		t.Fatal("* matches one or more")
	}
	if got := PatternVar("pr-big-*"); got != "DEVOPSY_SERVER_PR_BIG" || PatternVar("*") != "" {
		t.Errorf("PatternVar: %s", got)
	}
	// A * inside a pattern goes with the - next to it, never leaving a
	// doubled _ that would read as an instance's __.
	for pattern, want := range map[string]string{"*-eu": "DEVOPSY_SERVER_EU", "pr-*-eu": "DEVOPSY_SERVER_PR_EU", "pr*": "DEVOPSY_SERVER_PR", "*-*": ""} {
		if got := PatternVar(pattern); got != want {
			t.Errorf("PatternVar(%s): %q, want %q", pattern, got, want)
		}
	}
	t.Setenv("DEVOPSY_SERVER_PR", "pr-box")
	if pr, err := LoadTarget(dir, "pr-9", nil); err != nil || pr.Host != "pr-box" || pr.From["server"] != "DEVOPSY_SERVER_PR" {
		t.Fatalf("pattern's server: %+v %v", pr, err)
	}
	t.Setenv("DEVOPSY_SERVER_PR_9", "nine")
	if pr, err := LoadTarget(dir, "pr-9", nil); err != nil || pr.Host != "nine" {
		t.Fatalf("the environment's own wins: %+v %v", pr, err)
	}
	if pats := Patterns(dir); len(pats) != 4 {
		t.Errorf("patterns: %v", pats)
	}
}

// The server of a target the address leaves it out of is the first set of
// ServerVars: the instance's environment, the instance's pattern, the
// instance at any environment, the environment at any instance, the
// pattern at any instance, then DEVOPSY_SERVER. Every combination of them set, for each kind of target,
// takes the first one set, and no variable of another instance or
// environment is ever read, however its name splits: instance ieee-css's
// prod and instance ieee's css-prod are two variables.
//
// Not parallel: it sets DEVOPSY_HOME and clears the server variables
// (t.Setenv), so the caller's never win over the project's .env.
func TestServerVarsOrder(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	t.Setenv(InstanceVar, "")
	sites, plain := t.TempDir(), t.TempDir()
	write(t, filepath.Join(sites, ConfigFile), "project: sites\ninstances: true\nenvironments:\n  prod: {}\n  \"pr-*\": {}\n  css-prod: {}\n")
	write(t, filepath.Join(plain, ConfigFile), "project: app\nenvironments:\n  prod: {}\n  \"pr-*\": {}\n  css-prod: {}\n")
	const s = ServerVar
	// Set in every combination: none of them names these targets' server.
	decoys := []string{
		s + "_IEEE__CSS_PROD",    // instance ieee's css-prod
		s + "_IEEE_CSS_PROD",     // css-prod at instance ieee, written without __
		s + "_CSS_PROD",          // css-prod at any instance
		s + "_OTHER__PROD",       // another instance's prod
		s + "__PROD",             // no instance
		s + "_IEEE_CSS__PR_9",    // another environment of the pattern
		s + "_IEEE_CSS__PROD_EU", // another environment
		s + "_IEEE__",            // instance ieee at any environment
		s + "_OTHER__",           // another instance at any environment
		s + "___",                // no instance at any environment
	}
	for _, c := range []struct {
		dir, addr string
		vars      []string
	}{
		{sites, "ieee-css/prod", []string{s + "_IEEE_CSS__PROD", s + "_IEEE_CSS__", s + "_PROD", s}},
		{sites, "ieee-css/pr-12", []string{s + "_IEEE_CSS__PR_12", s + "_IEEE_CSS__PR", s + "_IEEE_CSS__", s + "_PR_12", s + "_PR", s}},
		{plain, "prod", []string{s + "_PROD", s}},
		{plain, "pr-12", []string{s + "_PR_12", s + "_PR", s}},
	} {
		for _, k := range append(append([]string{}, c.vars...), decoys...) {
			t.Setenv(k, "")
		}
		inst, env, _ := strings.Cut(c.addr, "/")
		if env == "" {
			inst, env = "", inst
		}
		pattern := ""
		if strings.HasPrefix(env, "pr-") {
			pattern = "pr-*"
		}
		if got := ServerVars(inst, env, pattern); !slices.Equal(got, c.vars) {
			t.Errorf("ServerVars(%q, %q, %q): %v, want %v", inst, env, pattern, got, c.vars)
		}
		for mask := 0; mask < 1<<len(c.vars); mask++ {
			vars := map[string]string{}
			for _, d := range decoys {
				vars[d] = "decoy"
			}
			first := -1
			for i, k := range c.vars {
				if mask&(1<<i) != 0 {
					vars[k] = fmt.Sprintf("vm%d", i)
					if first < 0 {
						first = i
					}
				}
			}
			projectEnv := func(k string) (string, bool) { v, ok := vars[k]; return v, ok }
			tg, err := LoadTarget(c.dir, c.addr, projectEnv)
			if first < 0 {
				want := "set " + s + ", " + s + "_PROD for prod at any instance, " + s + "_IEEE_CSS__ for ieee-css at any environment, or " + s + "_IEEE_CSS__PROD for ieee-css/prod alone"
				switch {
				case err == nil || err.Error() != "no server for @"+c.addr:
					t.Errorf("%s, none set: %v, want no server", c.addr, err)
				case c.addr == "ieee-css/prod" && report.Remedies(err)[1].Text != want:
					t.Errorf("%s, none set: %q, want %q", c.addr, report.Remedies(err)[1].Text, want)
				}
				continue
			}
			if err != nil || tg.Host != vars[c.vars[first]] || tg.From["server"] != c.vars[first]+" in .devopsy/.env" {
				t.Errorf("%s, set %v: %+v %v, want %s", c.addr, vars, tg, err, c.vars[first])
			}
		}
	}

	// A parent resolves at its child's instance, by its own variables.
	write(t, filepath.Join(sites, ConfigFile), "project: sites\ninstances: true\nenvironments:\n  prod: {}\n  dev: {parent: prod}\n")
	vars := map[string]string{s + "_IEEE_CSS__DEV": "vm-dev", s + "_IEEE_CSS__PROD": "vm-prod", s + "_PROD": "vm-any"}
	projectEnv := func(k string) (string, bool) { v, ok := vars[k]; return v, ok }
	for _, k := range []string{s + "_IEEE_CSS__DEV", s + "_DEV", s + "_OTHER__DEV"} {
		t.Setenv(k, "")
	}
	if tg, err := LoadTarget(sites, "ieee-css/dev", projectEnv); err != nil || tg.Host != "vm-dev" || tg.ParentTarget == nil || tg.ParentTarget.Host != "vm-prod" {
		t.Errorf("parent at the instance: %+v %v", tg, err)
	}
	if tg, err := LoadTarget(sites, "other/dev", projectEnv); err == nil || tg != nil && tg.ParentTarget != nil {
		t.Errorf("other/dev has no server of its own: %+v %v", tg, err)
	}
	vars["DEVOPSY_SERVER_OTHER__DEV"] = "vm-other"
	if tg, err := LoadTarget(sites, "other/dev", projectEnv); err != nil || tg.Host != "vm-other" || tg.ParentTarget == nil || tg.ParentTarget.Host != "vm-any" {
		t.Errorf("parent at any instance: %+v %v", tg, err)
	}

	// An instance's name has single - only, in the address or DEVOPSY_INSTANCE.
	for _, addr := range []string{"vm1:ieee--css/prod", "vm1:-ieee/prod", "vm1:ieee-/prod", "vm1:ieee_css/prod"} {
		if _, err := LoadTarget(sites, addr, nil); err == nil || !strings.Contains(err.Error(), "lowercase letters, digits and -") {
			t.Errorf("%s: %v, want a refusal of the instance", addr, err)
		}
	}
	t.Setenv(InstanceVar, "ieee-")
	if _, err := LoadTarget(sites, "vm1:prod", nil); err == nil || !strings.Contains(err.Error(), InstanceVar) {
		t.Errorf("%s=ieee-: %v, want a refusal", InstanceVar, err)
	}

	// So has an environment's, even where a "*" pattern takes any name; an
	// alias's names no variable and keeps '.' and '_'.
	write(t, filepath.Join(plain, ConfigFile), "project: app\nenvironments:\n  \"*\": {}\n")
	for _, addr := range []string{"vm1:a--b", "vm1:a.b", "vm1:a_b", "vm1:a-"} {
		if _, err := LoadTarget(plain, addr, nil); err == nil || !strings.Contains(err.Error(), "lowercase letters, digits and - between them") {
			t.Errorf("%s: %v, want a refusal of the environment", addr, err)
		}
	}
	write(t, filepath.Join(os.Getenv("DEVOPSY_HOME"), "config.yaml"), "aliases:\n  edge.b_1: {project: app, to: \"vm1:prod\"}\n")
	if tg, err := LoadTarget(plain, "edge.b_1", nil); err != nil || tg.Host != "vm1" || tg.Name != "prod" {
		t.Errorf("an alias with . and _: %+v %v", tg, err)
	}
}

// Not parallel: it sets DEVOPSY_HOME and HOME (t.Setenv).
func TestReleaseSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DEVOPSY_HOME", home)
	t.Setenv("HOME", home)
	r, err := ReleaseSettings()
	if err != nil || r.Root != home || r.Keep != DefaultKeep || r.MaxKeep != DefaultKeep {
		t.Fatalf("defaults: %+v %v", r, err)
	}
	write(t, filepath.Join(home, ConfigFile), "releases:\n  root: /srv\n  keep: 9\n  max_keep: 3\n")
	if r, err := ReleaseSettings(); err != nil || r.Root != "/srv" || r.Keep != 3 || r.MaxKeep != 3 {
		t.Fatalf("set: %+v %v", r, err)
	}
	write(t, filepath.Join(home, ConfigFile), "releases:\n  root: relative\n")
	if _, err := ReleaseSettings(); err == nil {
		t.Fatal("relative root")
	}
	// firewall: metadata: block by default, allow, nothing else, never a project's.
	write(t, filepath.Join(home, ConfigFile), "releases:\n  keep: 2\n")
	if r, err := ReleaseSettings(); err != nil || r.Firewall.Metadata != MetadataBlock {
		t.Errorf("the firewall's default: %+v, %v", r.Firewall, err)
	}
	write(t, filepath.Join(home, ConfigFile), "firewall:\n  metadata: allow\n")
	if r, err := ReleaseSettings(); err != nil || r.Firewall.Metadata != MetadataAllow {
		t.Errorf("allow: %+v, %v", r.Firewall, err)
	}
	for conf, want := range map[string]string{"firewall:\n  metadata: open\n": `firewall: metadata: block or allow, not "open"`, "firewall:\n  ports: [80]\n": `firewall: unknown key "ports" (metadata)`} {
		write(t, filepath.Join(home, ConfigFile), conf)
		if _, err := ReleaseSettings(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", conf, err)
		}
	}
	project := filepath.Join(t.TempDir(), ConfigFile)
	write(t, project, "firewall:\n  metadata: allow\n")
	if _, err := readConfigFile(project, false); err == nil || !strings.Contains(err.Error(), "never to a project") {
		t.Errorf("a project's firewall: %v", err)
	}
	// Never /: releases would sit among the system's own directories.
	for _, root := range []string{"/", "//", "/."} {
		write(t, filepath.Join(home, ConfigFile), "releases:\n  root: "+root+"\n")
		if _, err := ReleaseSettings(); err == nil || !strings.Contains(err.Error(), "must not be /") {
			t.Errorf("root %s: %v", root, err)
		}
	}
	// snapshots: where they go (each environment's own by default) and
	// the cap on any environment's manual keep.
	write(t, filepath.Join(home, ConfigFile), "snapshots:\n  root: ~/backups\n  max_keep: 8\n")
	if r, err := ReleaseSettings(); err != nil || r.Snapshots.Root != filepath.Join(home, "backups") || r.Snapshots.MaxKeep != 8 || r.Snapshots.MirrorsOff() {
		t.Fatalf("snapshots: %+v %v", r, err)
	}
	// mirror: false turns every environment's mirror off; true or unset
	// leaves it to each.
	for conf, off := range map[string]bool{"snapshots:\n  mirror: false\n": true, "snapshots:\n  mirror: true\n": false} {
		write(t, filepath.Join(home, ConfigFile), conf)
		if r, err := ReleaseSettings(); err != nil || r.Snapshots.MirrorsOff() != off {
			t.Errorf("%q: %+v %v", conf, r.Snapshots, err)
		}
	}
	for conf, want := range map[string]string{"snapshots:\n  root: rel\n": "snapshots: root must be an absolute directory", "snapshots:\n  keep: 2\n": `snapshots: unknown key "keep" (root, max_keep, mirror)`} {
		write(t, filepath.Join(home, ConfigFile), conf)
		if _, err := ReleaseSettings(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", conf, err)
		}
	}
	// gc: the ages of what --gc removes, a Go duration or days, a day and 30 days by default,
	// never a project's.
	write(t, filepath.Join(home, ConfigFile), "releases:\n  keep: 2\n")
	if r, err := ReleaseSettings(); err != nil || r.GC.Containers != 24*time.Hour || r.GC.BuildCache != 30*24*time.Hour {
		t.Errorf("gc's defaults: %+v, %v", r.GC, err)
	}
	write(t, filepath.Join(home, ConfigFile), "gc:\n  containers: 6h\n  build_cache: 7d\n")
	if r, err := ReleaseSettings(); err != nil || r.GC.Containers != 6*time.Hour || r.GC.BuildCache != 7*24*time.Hour {
		t.Errorf("gc: %+v, %v", r.GC, err)
	}
	for conf, want := range map[string]string{
		"gc:\n  images: 1d\n":        `gc: unknown key "images" (containers, build_cache)`,
		"gc:\n  containers: soon\n":  `gc: containers: a duration (6h, 90m) or days (7d), not "soon"`,
		"gc:\n  build_cache: -2d\n":  `gc: build_cache: a duration (6h, 90m) or days (7d), not "-2d"`,
		"gc:\n  containers: 0s\n":    `gc: containers: a duration (6h, 90m) or days (7d), not "0s"`,
		"gc:\n  containers: [1d]\n":  `gc: containers: a duration (6h, 90m) or days (7d)`,
		"gc:\n  build_cache: 1.5d\n": `gc: build_cache: a duration (6h, 90m) or days (7d), not "1.5d"`,
	} {
		write(t, filepath.Join(home, ConfigFile), conf)
		if _, err := ReleaseSettings(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", conf, err)
		}
	}
	write(t, project, "gc:\n  containers: 1d\n")
	if _, err := readConfigFile(project, false); err == nil || !strings.Contains(err.Error(), "never to a project") {
		t.Errorf("a project's gc: %v", err)
	}
	// activity: the log's retention, 10 MiB and 366 days by default, an age rounded up to
	// whole days, never a project's.
	write(t, filepath.Join(home, ConfigFile), "releases:\n  keep: 2\n")
	if r, err := ReleaseSettings(); err != nil || r.Activity.MaxSize != 10<<20 || r.Activity.MaxDays != 366 || r.Activity.NoSyslog {
		t.Errorf("activity's defaults: %+v, %v", r.Activity, err)
	}
	write(t, filepath.Join(home, ConfigFile), "activity:\n  max_size: 500K\n  max_age: 36h\n")
	if r, err := ReleaseSettings(); err != nil || r.Activity.MaxSize != 500<<10 || r.Activity.MaxDays != 2 {
		t.Errorf("activity: %+v, %v", r.Activity, err)
	}
	// syslog: the copy on unless set false.
	for conf, off := range map[string]bool{"activity:\n  syslog: false\n": true, "activity:\n  syslog: true\n": false, "activity:\n  max_age: 1d\n": false} {
		write(t, filepath.Join(home, ConfigFile), conf)
		if r, err := ReleaseSettings(); err != nil || r.Activity.NoSyslog != off {
			t.Errorf("%q: the copy off %v, want %v (%v)", conf, r.Activity.NoSyslog, off, err)
		}
	}
	// The longest age a duration holds rounds up without overflowing into a negative count.
	write(t, filepath.Join(home, ConfigFile), "activity:\n  max_age: 106751d\n")
	if r, err := ReleaseSettings(); err != nil || r.Activity.MaxDays != 106751 {
		t.Errorf("activity: the longest age: %+v, %v", r.Activity, err)
	}
	for conf, want := range map[string]string{
		"activity:\n  copy: true\n":     `activity: unknown key "copy" (max_size, max_age, syslog)`,
		"activity:\n  syslog: maybe\n":  `activity: syslog: true or false, not "maybe"`,
		"activity:\n  syslog: ~\n":      `activity: syslog: true or false, not "~"`,
		"activity:\n  syslog: [true]\n": `activity: syslog: one value`,
		"activity:\n  max_size: 10MB\n": `activity: max_size: bytes, or a number with K, M or G (500K, 10M), not "10MB"`,
		"activity:\n  max_size: 0\n":    `activity: max_size: bytes`,
		"activity:\n  max_age: 1y\n":    `activity: max_age: a duration (6h, 90m) or days (7d), not "1y"`,
		"activity:\n  max_age: [1d]\n":  `activity: max_age: one value`,
	} {
		write(t, filepath.Join(home, ConfigFile), conf)
		if _, err := ReleaseSettings(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", conf, err)
		}
	}
	write(t, project, "activity:\n  max_age: 1d\n")
	if _, err := readConfigFile(project, false); err == nil || !strings.Contains(err.Error(), "never to a project") {
		t.Errorf("a project's activity: %v", err)
	}
}

// An age is a Go duration or a number of days.
func TestAge(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]time.Duration{"1d": 24 * time.Hour, "30d": 30 * 24 * time.Hour, "36h": 36 * time.Hour, "90m": 90 * time.Minute, "1h30m": 90 * time.Minute} {
		if got, err := ParseAge(in); err != nil || got != want {
			t.Errorf("%s: %v %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "d", "0d", "-1d", "1.5d", "1w", "0s", "-1h", "1d2h"} {
		if _, err := ParseAge(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

// snapshots: per environment, merged over defaults: key by key: true and
// false only turn a kind on or off, keep only counts, ~ goes back to the
// built-in (manual on, keep 3); a top-level snapshots: and a machine's
// keys in a project are errors.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv).
func TestSnapshotSettings(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	dir := t.TempDir()
	write(t, filepath.Join(dir, ConfigFile), `
project: app
defaults:
  snapshots:
    manual: {keep: 4}
environments:
  prod:
    snapshots:
      manual: {keep: 10}
  staging: {}
  pr-*:
    snapshots:
      manual: false
  off:
    snapshots:
      manual: {enabled: false}
  back:
    snapshots:
      manual: {keep: ~}
  none:
    snapshots: ~
  mirrored:
    snapshots:
      mirror: true
  unmirrored:
    snapshots:
      mirror: ~
  released:
    snapshots:
      release: true
  allkept:
    snapshots:
      release: {enabled: true, keep: all}
  kept4:
    snapshots:
      release: {keep: 4}
`)
	for env, want := range map[string]SnapshotSetting{
		"prod":    {true, 10},
		"staging": {true, 4},
		"pr-1":    {false, 4},
		"off":     {false, 4},
		"back":    {true, 3},
		"none":    {true, 3},
	} {
		tg, err := LoadTarget(dir, "vm1:"+env, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tg.SnapshotsManual != want {
			t.Errorf("%s: %+v, want %+v", env, tg.SnapshotsManual, want)
		}
	}
	// mirror: off unless an environment (or defaults:) says true; ~ back
	// to off; it merges beside manual's keys.
	// release: off and keep 1 by default; true turns it on alone, keep
	// counts alone, all every one whose release is kept.
	for env, want := range map[string]SnapshotSetting{
		"prod":     {false, 1},
		"released": {true, 1},
		"allkept":  {true, KeepAll},
		"kept4":    {false, 4},
	} {
		if tg, err := LoadTarget(dir, "vm1:"+env, nil); err != nil || tg.SnapshotsRelease != want {
			t.Errorf("%s: release %+v (%v), want %+v", env, tg.SnapshotsRelease, err, want)
		}
	}
	for env, want := range map[string]bool{"prod": false, "mirrored": true, "unmirrored": false, "none": false} {
		if tg, err := LoadTarget(dir, "vm1:"+env, nil); err != nil || tg.SnapshotsMirror != want || env == "mirrored" && tg.SnapshotsManual.Keep != 4 {
			t.Errorf("%s: mirror %v, manual %+v (%v), want mirror %v", env, tg.SnapshotsMirror, tg.SnapshotsManual, err, want)
		}
	}
	for conf, want := range map[string]string{
		"project: app\nsnapshots: {manual: true}\n":                                                "snapshots: goes under defaults: or an environment",
		"project: app\nenvironments:\n  prod: {snapshots: {root: /x}}\n":                           "snapshots: root belongs to each machine's user-level config",
		"project: app\nenvironments:\n  prod: {snapshots: {weekly: true}}\n":                       `snapshots: unknown key "weekly" (manual, release, mirror)`,
		"project: app\nenvironments:\n  prod: {snapshots: {manual: {keep: all}}}\n":                "keep: all is for release snapshots only",
		"project: app\nenvironments:\n  prod: {releases: {keep: 1}, snapshots: {release: true}}\n": "releases: keep: 1 with release snapshots on",
		"project: app\nenvironments:\n  prod: {snapshots: {manual: {keep: 0}}}\n":                  "keep is at least 1",
		"project: app\nenvironments:\n  prod: {snapshots: {manual: {every: 1}}}\n":                 `unknown key "every" (enabled, keep)`,
		"project: app\nenvironments:\n  prod: {snapshots: {manual: often}}\n":                      "true, false, or {enabled: true|false, keep: <n>}",
	} {
		write(t, filepath.Join(dir, ConfigFile), conf)
		if _, err := LoadTarget(dir, "vm1:prod", nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", conf, err)
		}
	}
}

// A release keeps the target's count, else the server's, at most its
// max_keep; the levels' .env files and shared/ are linked, relatively.
func TestActivateKeepAndLevels(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then printf 'root=%s\\nimages=%s\\nkeep=2\\nmax_keep=3\\n' \""+root+"\" \""+root+"\"; exit; fi\n")
	// flock, mv -T, a fake docker, and the real --images.
	fakeImageTools(t, bin)
	run := func(tg *Target, id string) string {
		t.Helper()
		write(t, filepath.Join(root, tg.Path, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		cmd := exec.Command("sh", "-c", ActivateScript(tg, id, "", Phases{Run: []string{"deploy"}}, nil))
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + root}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return string(out)
	}
	count := func(tg *Target) int {
		entries, _ := os.ReadDir(filepath.Join(root, tg.Path, "releases"))
		return len(entries)
	}

	tg := &Target{Name: "prod", Path: "app/prod", Levels: []Level{{Name: "project", Dir: "app", Link: "project.env"}}}
	for _, id := range []string{"1", "2", "3", "4"} {
		run(tg, id)
	}
	if n := count(tg); n != 2 {
		t.Errorf("server's keep: %d releases", n)
	}

	big := &Target{Name: "big", Path: "app/big", Keep: 9}
	var out string
	for _, id := range []string{"1", "2", "3", "4", "5"} {
		out = run(big, id)
	}
	if n := count(big); n != 3 || !strings.Contains(out, "keeping 3 releases, this server's max_keep, not 9") {
		t.Errorf("capped: %d releases\n%s", n, out)
	}

	// Every link is relative: moved elsewhere, each still leads to its file.
	inst := &Target{Name: "prod", Path: "app/b/prod", Levels: []Level{{Name: "project", Dir: "app", Link: "project.env"}, {Name: "instance", Dir: "app/b", Link: "instance.env"}}}
	run(inst, "1")
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(filepath.Join(root, "app"), moved); err != nil {
		t.Fatal(err)
	}
	for dot, links := range map[string]map[string]string{
		"prod/releases/4/code/.devopsy":   {"project.env": ".env", ".env": "prod/shared/.env", "mnt": "prod/shared/mnt", "inherit.env": "prod/shared/inherit.env"},
		"b/prod/releases/1/code/.devopsy": {"project.env": ".env", "instance.env": "b/.env", ".env": "b/prod/shared/.env", "mnt": "b/prod/shared/mnt"},
	} {
		for name, want := range links {
			link, err := os.Readlink(filepath.Join(moved, dot, name))
			if err != nil || filepath.IsAbs(link) || filepath.Join(moved, dot, link) != filepath.Join(moved, want) {
				t.Errorf("%s/%s: %q %v, want a relative link to %s", dot, name, link, err, want)
			}
		}
	}
}

// The schemas --debug schema prints are configs devopsy accepts.
func TestSchemas(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "project.yaml"), ProjectSchema)
	if _, err := readConfigFile(filepath.Join(dir, "project.yaml"), false); err != nil {
		t.Errorf("project schema: %v", err)
	}
	write(t, filepath.Join(dir, "user.yaml"), UserSchema)
	if _, err := readConfigFile(filepath.Join(dir, "user.yaml"), true); err != nil {
		t.Errorf("user schema: %v", err)
	}
}

func TestServers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ConfigFile), []byte("project: app\nenvironments:\n  prod: {}\n  staging-eu: {}\n  \"pr-*\": {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// An instance's variables are found by name, the instances listed
	// nowhere; one of another environment, or no instance's, is not.
	environ := []string{"DEVOPSY_SERVER=vm1", "DEVOPSY_SERVER_STAGING_EU=vm2", "DEVOPSY_SERVER_PR=vm1", "DEVOPSY_SERVER_OTHER=vm3",
		"DEVOPSY_SERVER_SHOP__PROD=vm4", "DEVOPSY_SERVER_SHOP__PR=vm5", "DEVOPSY_SERVER_SHOP__OTHER=vm6",
		"DEVOPSY_SERVER___PROD=vm7", "DEVOPSY_SERVER_A__B__PROD=vm8", "DEVOPSY_SERVER_SHOP_PROD=vm9", "OTHER_SHOP__PROD=vm10",
		"DEVOPSY_SERVER_SITE__=vm11", "DEVOPSY_SERVER___=vm12", "DEVOPSY_SERVER_A__B__=vm13"}
	got, err := Servers(dir, environ)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, " ") != "vm1 vm11 vm5 vm4 vm2" {
		t.Errorf("servers: %v", got)
	}
}

// Parents are named per environment, never in defaults:, and resolve one
// level, at the child's instance, on the server their variables name,
// never the child's; a placeholder copied into a server's variable is named as one.
//
// Not parallel: it sets DEVOPSY_HOME and the server variables
// (t.Setenv).
func TestParents(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	for _, k := range []string{"DEVOPSY_SERVER", "DEVOPSY_INSTANCE", "DEVOPSY_SERVER_PROD"} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, ConfigFile), `
project: shop
environments:
  prod: {}
  dev: {parent: prod}
  "pr-*": {parent: prod}
  a: {parent: b}
  b: {parent: prod}
`)
	load := func(addr string) *Target {
		t.Helper()
		tg, err := LoadTarget(dir, addr, nil)
		if err != nil {
			t.Fatalf("%s: %v", addr, err)
		}
		return tg
	}
	// The parent's server is never the child's: without a variable it
	// has none, which only a sync minds.
	if tg := load("vm1:dev"); tg.Parent != "prod" || tg.ParentTarget != nil || tg.ParentErr == nil || tg.ParentErr.Error() != "dev's parent, prod, has no server" || len(report.Details(tg.ParentErr)) != 1 || len(report.Remedies(tg.ParentErr)) != 1 || !strings.Contains(report.Remedies(tg.ParentErr)[0].Text, "DEVOPSY_SERVER_PROD={server} (or DEVOPSY_SERVER") || tg.From["parent"] != filepath.Join(dir, ConfigFile) {
		t.Fatalf("dev: %+v %v", tg, tg.ParentErr)
	}
	t.Setenv("DEVOPSY_SERVER", "vm1")
	tg := load("vm1:dev")
	if tg.ParentTarget == nil || tg.ParentTarget.Address != "vm1:prod" || tg.ParentTarget.Path != "shop/prod" || tg.ParentTarget.From["server"] != "DEVOPSY_SERVER" {
		t.Fatalf("dev: %+v %+v", tg, tg.ParentTarget)
	}
	if tg := load("vm1:prod"); tg.Parent != "" || tg.ParentTarget != nil {
		t.Errorf("prod: %q %+v", tg.Parent, tg.ParentTarget)
	}
	if tg := load("vm1:pr-3"); tg.ParentTarget.Address != "vm1:prod" {
		t.Errorf("pattern child: %+v", tg.ParentTarget)
	}
	if _, err := LoadTarget(dir, "vm1:x/dev", nil); err == nil || !strings.Contains(err.Error(), "shop has no instances") {
		t.Errorf("no instances: %v", err)
	}
	write(t, filepath.Join(dir, LocalConfigFile), "instances: true\n")
	if tg := load("vm1:x/dev"); tg.ParentTarget.Address != "vm1:x/prod" || tg.ParentTarget.Path != "shop/x/prod" {
		t.Errorf("instance kept: %+v", tg.ParentTarget)
	}
	// A child and its parent resolve at one instance, each taking that instance's entry.
	write(t, filepath.Join(dir, LocalConfigFile), "instances:\n  x:\n    env: {SITE_ID: \"7\"}\n")
	if tg := load("vm1:x/dev"); tg.Env["SITE_ID"] != "7" || tg.ParentTarget.Env["SITE_ID"] != "7" {
		t.Errorf("an instance's entry: the child's env %v, its parent's %v", tg.Env, tg.ParentTarget.Env)
	}
	if tg := load("vm1:y/dev"); tg.Env["SITE_ID"] != "" || tg.ParentTarget.Env["SITE_ID"] != "" {
		t.Errorf("another instance: the child's env %v, its parent's %v", tg.Env, tg.ParentTarget.Env)
	}
	if err := os.Remove(filepath.Join(dir, LocalConfigFile)); err != nil {
		t.Fatal(err)
	}
	// One level: a chain resolves the parent only, not its own.
	if tg := load("vm1:a"); tg.ParentTarget.Name != "b" || tg.ParentTarget.ParentTarget != nil || tg.ParentTarget.Parent != "prod" {
		t.Errorf("one level: %+v", tg.ParentTarget)
	}
	// The parent's own variable comes first.
	t.Setenv("DEVOPSY_SERVER_PROD", "vm9")
	if tg := load("vm1:dev"); tg.ParentTarget.Host != "vm9" || tg.ParentTarget.Address != "vm9:prod" {
		t.Errorf("DEVOPSY_SERVER_PROD: %+v", tg.ParentTarget)
	}
	t.Setenv("DEVOPSY_SERVER_PROD", "")
	t.Setenv("DEVOPSY_SERVER", "vm2")
	if tg := load("vm1:dev"); tg.ParentTarget.Host != "vm2" {
		t.Errorf("DEVOPSY_SERVER: %+v", tg.ParentTarget)
	}
	// A parent that cannot be resolved is no error for the child, until
	// something syncs.
	t.Setenv("DEVOPSY_SERVER_PROD", "bad:host")
	if tg := load("vm1:dev"); tg.ParentTarget != nil || tg.ParentErr == nil || !strings.HasPrefix(tg.ParentErr.Error(), "environment dev: parent prod: server \"bad:host\"") || !strings.Contains(fmt.Sprint(report.Remedies(tg.ParentErr)), "~/.ssh/config") {
		// Wrapped, its fixes with it.
		t.Errorf("unresolved parent: %+v %v", tg.ParentTarget, tg.ParentErr)
	}
	// Its fix's placeholder copied unchanged into the variable is named as one, as in an
	// address typed (placeholderError), for the parent and for the environment itself.
	t.Setenv("DEVOPSY_SERVER_PROD", "{server}")
	if tg := load("vm1:dev"); tg.ParentErr == nil || !strings.Contains(tg.ParentErr.Error(), "{server} is a placeholder") || !strings.Contains(fmt.Sprint(report.Remedies(tg.ParentErr)), "write the server's address in place of {server}") {
		t.Errorf("a placeholder in the parent's variable: %v", tg.ParentErr)
	}
	if _, err := LoadTarget(dir, "prod", nil); err == nil || !strings.Contains(err.Error(), "{server} is a placeholder") {
		t.Errorf("a placeholder in the environment's variable: %v", err)
	}
	t.Setenv("DEVOPSY_SERVER_PROD", "")
	// --debug and help resolve it leniently: without a server, it has none
	// yet.
	if tg, err := DescribeTarget(dir, "dev", nil); err != nil || tg.Parent != "prod" || tg.ParentTarget == nil || tg.ParentTarget.Host != "vm2" {
		t.Errorf("describe: %+v %v", tg, err)
	}
	t.Setenv("DEVOPSY_SERVER", "")
	if tg, err := DescribeTarget(dir, "dev", nil); err != nil || tg.ParentTarget == nil || tg.ParentTarget.Host != "" || tg.ParentTarget.Name != "prod" {
		t.Errorf("describe without a server: %+v %v", tg, err)
	}
	t.Setenv("DEVOPSY_SERVER", "vm1")

	for name, c := range map[string]struct{ config, want string }{
		"pattern parent": {"project: app\nenvironments:\n  prod: {}\n  dev: {parent: \"pr-*\"}\n  \"pr-*\": {}\n", "dev: parent: the name of another environment"},
		"missing parent": {"project: app\nenvironments:\n  prod: {}\n  dev: {parent: nope}\n", "dev: parent nope is not an environment"},
		"not a name":     {"project: app\nenvironments:\n  prod: {}\n  dev: {parent: [prod]}\n", "dev: parent: the name of another environment"},
		// A parent is written where its child is: defaults: never give one.
		"in defaults": {"project: app\ndefaults: {parent: prod}\nenvironments:\n  prod: {}\n  dev: {}\n", `defaults: unknown key "parent" (mode, env, release, rollback, destroy, reload, releases, snapshots, inherit)`},
		"itself":      {"project: app\nenvironments:\n  prod: {parent: prod}\n", "parents form a cycle: prod > prod"},
	} {
		d := t.TempDir()
		write(t, filepath.Join(d, ConfigFile), c.config)
		if _, err := LoadTarget(d, "vm1:prod", nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// parent: ~ is no parent, as for any key; inherit: ~ removes the
	// defaults' list.
	d0 := t.TempDir()
	write(t, filepath.Join(d0, ConfigFile), "project: app\ndefaults: {inherit: [DB]}\nenvironments:\n  prod: {}\n  dev: {parent: prod}\n  solo: {parent: ~, inherit: ~}\n  qa: {inherit: [A, B]}\n")
	if tg, err := LoadTarget(d0, "vm1:solo", nil); err != nil || tg.Parent != "" || tg.ParentTarget != nil || tg.From["parent"] != "" || tg.Inherit != nil || tg.From["inherit"] != "" {
		t.Errorf("parent: ~: %+v %v", tg, err)
	}
	if tg, err := LoadTarget(d0, "vm1:dev", nil); err != nil || tg.Parent != "prod" || !slices.Equal(tg.ParentTarget.Inherit, []string{"DB"}) || !strings.HasPrefix(tg.ParentTarget.From["inherit"], "defaults in ") {
		t.Errorf("inherit from defaults: %+v %v", tg, err)
	}
	if tg, err := LoadTarget(d0, "vm1:qa", nil); err != nil || !slices.Equal(tg.Inherit, []string{"A", "B"}) {
		t.Errorf("inherit: %+v %v", tg, err)
	}
}

// Server commands take a server alone, or any target for its server.
//
// Not parallel: it sets DEVOPSY_HOME, DEVOPSY_SERVER and
// DEVOPSY_INSTANCE (t.Setenv).
func TestServerTarget(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DEVOPSY_HOME", home)
	t.Setenv("DEVOPSY_SERVER", "")
	t.Setenv("DEVOPSY_INSTANCE", "")
	write(t, filepath.Join(home, ConfigFile), "aliases:\n  box: {project: box, to: \"vm9:live\"}\n")
	dir := t.TempDir()
	write(t, filepath.Join(dir, ConfigFile), "project: shop\ninstances: true\nenvironments:\n  prod: {}\n  \"pr-*\": {}\n")
	env := map[string]string{"DEVOPSY_SERVER": "vm1"}
	projectEnv := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	for addr, want := range map[string]string{
		"vm2":        "vm2", // no environment or alias of that name
		"vm2:":       "vm2",
		"prod:":      "prod", // explicitly a server
		"prod":       "vm1",  // the environment's server, no instance needed
		"pr-3":       "vm1",  // a pattern's
		"vm3:prod":   "vm3",
		"vm3:b/prod": "vm3",
		"box":        "vm9", // an alias's
		"vm3:5369:":  "vm3:5369",
		"::1:":       "::1",
		"[::1]:22:":  "[::1]:22",
	} {
		tg, err := ServerTarget(dir, addr, projectEnv)
		if err != nil || tg.Host != want {
			t.Errorf("%s: %+v %v", addr, tg, err)
			continue
		}
		if strings.HasSuffix(addr, ":") || addr == "vm2" {
			if tg.Name != "" || tg.Project == nil || tg.Project.Name != "shop" {
				t.Errorf("%s: a server alone, with the checkout's project: %+v", addr, tg)
			}
		}
	}
	if _, err := ServerTarget(dir, ":", projectEnv); err == nil {
		t.Error(": alone")
	}
	if _, err := ServerTarget(dir, "vm3:prod:", projectEnv); err == nil || !strings.Contains(err.Error(), `server "vm3:prod": not`) {
		t.Errorf("a server alone that is none: %v", err)
	}
	delete(env, "DEVOPSY_SERVER")
	if _, err := ServerTarget(dir, "prod", projectEnv); err == nil || !strings.Contains(err.Error(), "no server for @prod") {
		t.Errorf("an environment without a server: %v", err)
	}
	// Outside a project: no project, aliases still.
	if tg, err := ServerTarget("", "vm2", nil); err != nil || tg.Host != "vm2" || tg.Project != nil {
		t.Errorf("outside a project: %+v %v", tg, err)
	}
	if tg, err := ServerTarget("", "box", nil); err != nil || tg.Host != "vm9" {
		t.Errorf("alias outside a project: %+v %v", tg, err)
	}
}

// A script's $snaps is the environment's snapshots/, or its path under
// the server's snapshot root.
func TestPreludeSnapshotDir(t *testing.T) {
	t.Parallel()
	tg := &Target{Path: "app/prod", Address: "vm1:prod"}
	for root, want := range map[string]string{"": "/srv/app/prod/snapshots", "/mnt/backups": "/mnt/backups/app/prod"} {
		bin := t.TempDir()
		write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\nprintf 'root=/srv\\nkeep=5\\nmax_keep=5\\nsnapshot_root="+root+"\\nsnapshot_max_keep=7\\n'\n")
		os.Chmod(filepath.Join(bin, "devopsy"), 0o755)
		cmd := exec.Command("sh", "-c", basePrelude(tg)+`echo "$snaps $snap_max_keep"`)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != want+" 7" {
			t.Errorf("root %q: %v %s", root, err, out)
		}
	}
}

// borders: is the user-level config's, true or false, and no project's.
func TestConfigBorders(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, ConfigFile)
	for conf, want := range map[string]bool{"borders: true\n": true, "borders: false\n": false, "aliases: {}\n": false} {
		write(t, file, conf)
		if f, err := readConfigFile(file, true); err != nil || f.borders != want {
			t.Errorf("%q: %+v, %v", conf, f, err)
		}
	}
	write(t, file, "borders: boxes\n")
	if _, err := readConfigFile(file, true); err == nil || !strings.Contains(err.Error(), "borders: true or false") {
		t.Errorf("borders: boxes: %v", err)
	}
	write(t, file, "project: app\nborders: true\n")
	if _, err := readConfigFile(file, false); err == nil || !strings.Contains(err.Error(), `unknown key "borders"`) {
		t.Errorf("a project's borders: %v", err)
	}
}

// PatternVar is the server variable of an environment pattern, by its
// patternName (pr-*: DEVOPSY_SERVER_PR, pr-big-*: DEVOPSY_SERVER_PR_BIG);
// "" for "*" alone.
func PatternVar(pattern string) string {
	if name := patternName(pattern); name != "" {
		return EnvironmentVar(name)
	}
	return ""
}

// An environment whose own config sets a manual keep while defaults: turn manual snapshots off
// is one of KeepsOff, manual first: KeepsOff reads the keep's and the switch's origins by a key
// it builds ("snapshots.manual.keep"), which origins records.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv).
func TestKeepsOffManual(t *testing.T) {
	t.Setenv("DEVOPSY_HOME", t.TempDir())
	dir := t.TempDir()
	write(t, filepath.Join(dir, ConfigFile), `
project: app
defaults:
  snapshots:
    manual: false
environments:
  prod:
    snapshots:
      manual: {keep: 5}
`)
	tg, err := LoadTarget(dir, "vm1:prod", nil)
	if err != nil {
		t.Fatal(err)
	}
	if tg.SnapshotsManual.Enabled {
		t.Fatalf("manual snapshots on: %+v", tg.SnapshotsManual)
	}
	if !slices.Contains(tg.KeepsOff(), KeepOff{"manual", 5}) {
		t.Errorf("KeepsOff %+v, want manual's keep 5 among them (origins: %v)", tg.KeepsOff(), tg.From)
	}
}
