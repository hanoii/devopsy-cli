package door

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// The door's pull selects as compose's pull does: the services named, active or not, else the
// active ones, their dependencies only with --include-deps, in the order of their names, each
// image once. It skips a service with no image, one of the project's own (a build's name, a
// hold), one the project set to pull_policy never, and one that builds with --ignore-buildable;
// one that builds is otherwise claimed. A service that shares a build's image is skipped or
// claimed as that build is, but in image mode, where a registry serves builds. A service the
// file does not have is refused.
func TestPlanPullSelectsAsComposeDoes(t *testing.T) {
	t.Parallel()
	file := parse(t, `{"name":"shop-prod","services":{
		"web":    {"image":"registry.example.com/web:1","depends_on":{"db":{"condition":"service_started"}}},
		"db":     {"image":"postgres:16","depends_on":["cache"]},
		"cache":  {"image":"valkey:8"},
		"worker": {"image":"registry.example.com/web:1"},
		"built":  {"image":"registry.example.com/built:1","build":{"context":"."}},
		"share":  {"image":"registry.example.com/built:1"},
		"own":    {"image":"devopsy.internal/shop-prod/own"},
		"hold":   {"image":"busybox:devopsy-shop-prod-20240101000000"},
		"never":  {"image":"registry.example.com/never:1","pull_policy":"never"},
		"none":   {"build":{"context":"."}},
		"extra":  {"image":"registry.example.com/extra:1","profiles":["debug"]}
	}}`)
	active := []string{"web", "db", "cache", "worker", "built", "share", "own", "hold", "never", "none"}
	for _, c := range []struct {
		argv []string
		want []string
	}{
		{[]string{"pull"}, []string{"registry.example.com/built:1", "valkey:8", "postgres:16", "registry.example.com/web:1"}},
		{[]string{"pull", "--ignore-buildable"}, []string{"valkey:8", "postgres:16", "registry.example.com/web:1"}},
		{[]string{"pull", "web"}, []string{"registry.example.com/web:1"}},
		{[]string{"pull", "share"}, []string{"registry.example.com/built:1"}},
		{[]string{"pull", "--ignore-buildable", "share"}, nil},
		{[]string{"pull", "--include-deps", "web"}, []string{"valkey:8", "postgres:16", "registry.example.com/web:1"}},
		{[]string{"pull", "extra", "-q"}, []string{"registry.example.com/extra:1"}},
		{[]string{"pull", "own", "hold", "never", "none"}, nil},
	} {
		pull, err := PlanPull(file, active, c.argv, testPolicy)
		if err != nil || !slices.Equal(pull.Images, c.want) {
			t.Errorf("%q: %q (%v), want %q", c.argv, pull.Images, err, c.want)
		}
	}
	// pull_policy missing or if_not_present: pulled only when missing, unless another service
	// pulls the same image always.
	missing := parse(t, `{"name":"shop-prod","services":{
		"a": {"image":"postgres:16","pull_policy":"missing"},
		"b": {"image":"valkey:8","pull_policy":"if_not_present"},
		"c": {"image":"valkey:8"}
	}}`)
	if pull, err := PlanPull(missing, []string{"a", "b", "c"}, []string{"pull"}, testPolicy); err != nil || !pull.IfMissing["postgres:16"] || pull.IfMissing["valkey:8"] {
		t.Errorf("pulled only when missing: %+v (%v)", pull, err)
	}
	// In image mode a registry serves the builds, and a sharer is no build's: it is pulled.
	imageMode := testPolicy
	imageMode.ImageMode = func() (bool, error) { return true, nil }
	if pull, err := PlanPull(file, active, []string{"pull", "--ignore-buildable", "share"}, imageMode); err != nil || !slices.Equal(pull.Images, []string{"registry.example.com/built:1"}) {
		t.Errorf("an image mode sharer under --ignore-buildable: %q (%v)", pull.Images, err)
	}
	pull, err := PlanPull(file, active, []string{"pull", "--quiet", "--ignore-pull-failures"}, testPolicy)
	if err != nil || !pull.Quiet || !pull.IgnoreFailures {
		t.Errorf("the flags: %+v (%v)", pull, err)
	}
	if _, err := PlanPull(file, active, []string{"pull", "web", "nosuch"}, testPolicy); err == nil || !strings.Contains(err.Error(), "no such service: nosuch") {
		t.Errorf("an unknown service: %v", err)
	}
}

// A start can start the active services, every service its words name (a run's, an up's),
// and what those depend on; nothing else. A word that is a service's name only by chance (a
// command's argument) widens it, never narrows it.
func TestMayStartIsActiveNamedAndDependencies(t *testing.T) {
	t.Parallel()
	file := map[string]any{"services": map[string]any{
		"web":   map[string]any{"depends_on": map[string]any{"cache": map[string]any{}}},
		"cache": map[string]any{"profiles": []any{"extra"}},
		"tool":  map[string]any{"profiles": []any{"tools"}, "depends_on": []any{"db"}},
		"db":    map[string]any{"profiles": []any{"tools"}},
		"other": map[string]any{"profiles": []any{"tools"}},
	}}
	keys := func(m map[string]bool) []string { return slices.Sorted(maps.Keys(m)) }
	for _, c := range []struct {
		argv []string
		want []string
	}{
		{[]string{"up", "-d"}, []string{"cache", "web"}},
		{[]string{"run", "--rm", "tool", "sh"}, []string{"cache", "db", "tool", "web"}},
		{[]string{"run", "--rm", "-e", "X=1", "web", "echo", "other"}, []string{"cache", "other", "web"}},
		{[]string{"up"}, []string{"cache", "web"}},
	} {
		if got := keys(MayStart(file, []string{"web"}, c.argv)); !slices.Equal(got, c.want) {
			t.Errorf("%v: %v, want %v", c.argv, got, c.want)
		}
	}
	if !Profiled(file) {
		t.Error("a file with profiles is not profiled")
	}
	if Profiled(map[string]any{"services": map[string]any{"web": map[string]any{"profiles": []any{}}}}) {
		t.Error("an empty profiles list is a profile")
	}
}
