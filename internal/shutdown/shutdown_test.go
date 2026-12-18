package shutdown

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A priority is a signed whole number of 32 bits; anything else is no priority.
func TestParsePriority(t *testing.T) {
	t.Parallel()
	for v, want := range map[string]int{"0": 0, "100": 100, "-10": -10, "+5": 5} {
		if got, err := ParsePriority(v); err != nil || got != want {
			t.Errorf("ParsePriority(%q) = %d, %v; want %d", v, got, err, want)
		}
	}
	for _, v := range []string{"", "1.5", "high", "${P}", "4294967296", " 1"} {
		if _, err := ParsePriority(v); err == nil {
			t.Errorf("ParsePriority(%q) took it", v)
		}
	}
}

// c is a running container of project's service, with more labels as k=v.
func c(id, project, service string, labels ...string) Container {
	l := map[string]string{}
	if project != "" {
		l[projectLabel], l[serviceLabel] = project, service
	}
	for _, kv := range labels {
		k, v, _ := strings.Cut(kv, "=")
		l[k] = v
	}
	return Container{ID: id, Restart: "unless-stopped", Running: true, Labels: l}
}

// The groups go from the highest priority down, a project's the highest of its containers'
// (a value that is no number counting as 0, none at all being 0); a project user's is the one
// its admin gave, whatever its labels say, and one given none is at 0, not waited for; a
// container of no project and a one-off are loose, by id.
func TestPlan(t *testing.T) {
	t.Parallel()
	hundred := 100
	given := map[string]*int{"devopsy-shop": &hundred}
	groups, loose := Plan([]Container{
		c("t1", "traefik-prod", "traefik", PriorityLabel+"=100"),
		c("t2", "traefik-prod", "dockerproxy"),
		c("cf", "cloudflared-prod", "cloudflared", PriorityLabel+"=200"),
		c("a1", "app-prod", "app", PriorityLabel+"=high"),
		c("a2", "app-prod", "database"),
		c("db", "shared-prod", "db", PriorityLabel+"=-10", PriorityLabel+"x=1"),
		c("two1", "two-prod", "a", PriorityLabel+"=5"),
		c("two2", "two-prod", "b", PriorityLabel+"=7"),
		c("s1", "shop-prod", "web", UserLabel+"=devopsy-shop", PriorityLabel+"=1000"),
		c("b1", "blog-prod", "web", UserLabel+"=devopsy-blog", PriorityLabel+"=1000"),
		c("run", "app-prod", "app", oneOffLabel+"=True"),
		c("bare", "", ""),
		c("big", "big-prod", "a", PriorityLabel+"=2147483647"),
		c("small", "small-prod", "a", PriorityLabel+"=-2147483648"),
	}, func(u string) *int { return given[u] }, func(Container) bool { return true })
	want := []Group{
		{2147483647, []Project{{"big-prod", "", []string{"a"}, []string{"big"}, true}}},
		{200, []Project{{"cloudflared-prod", "", []string{"cloudflared"}, []string{"cf"}, true}}},
		{100, []Project{{"shop-prod", "devopsy-shop", []string{"web"}, []string{"s1"}, true}, {"traefik-prod", "", []string{"dockerproxy", "traefik"}, []string{"t1", "t2"}, true}}},
		{7, []Project{{"two-prod", "", []string{"a", "b"}, []string{"two1", "two2"}, true}}},
		{0, []Project{{"app-prod", "", []string{"app", "database"}, []string{"a1", "a2"}, true}, {"blog-prod", "devopsy-blog", []string{"web"}, []string{"b1"}, false}}},
		{-10, []Project{{"shared-prod", "", []string{"db"}, []string{"db"}, true}}},
		{-2147483648, []Project{{"small-prod", "", []string{"a"}, []string{"small"}, true}}},
	}
	if !reflect.DeepEqual(groups, want) {
		t.Errorf("groups:\n got %+v\nwant %+v", groups, want)
	}
	if !slices.Equal(loose, []string{"bare", "run"}) {
		t.Errorf("loose: %v, want bare and run", loose)
	}
}

// A start acts on the containers down alone, each project at the priority all its containers
// say: a project whose labelled service is back already starts where its stop placed it, and
// one with none down is not in the plan.
func TestPlanActsOnSome(t *testing.T) {
	t.Parallel()
	up := func(c Container) Container { c.Running = true; return c }
	down := func(c Container) Container { c.Running = false; return c }
	groups, loose := Plan([]Container{
		up(c("t1", "traefik-prod", "traefik", PriorityLabel+"=100")),
		down(c("t2", "traefik-prod", "dockerproxy")),
		up(c("w1", "whoami-prod", "web")),
		down(c("a1", "app-prod", "app")),
		up(c("bare", "", "")),
	}, func(string) *int { return nil }, func(c Container) bool { return !c.Running })
	want := []Group{
		{100, []Project{{"traefik-prod", "", []string{"dockerproxy"}, []string{"t2"}, true}}},
		{0, []Project{{"app-prod", "", []string{"app"}, []string{"a1"}, true}}},
	}
	if !reflect.DeepEqual(groups, want) || len(loose) != 0 {
		t.Errorf("groups:\n got %+v %v\nwant %+v", groups, loose, want)
	}
}

// A container comes back after a shutdown's kill unless its restart policy is no, so only those
// are kept for the start; a policy not read keeps none.
func TestKept(t *testing.T) {
	t.Parallel()
	for policy, want := range map[string]bool{"always": true, "unless-stopped": true, "on-failure": true, "no": false, "": false} {
		if got := (Container{Restart: policy}).Kept(); got != want {
			t.Errorf("%q: kept %v, want %v", policy, got, want)
		}
	}
}

// A record holds the running containers that come back after a kill, then an earlier record's
// that exist and do not run (a start cut by this shutdown), each once; read back, it gives the
// same ids, and a line that is no id is dropped.
func TestRecord(t *testing.T) {
	t.Parallel()
	no := c("ccc", "p", "s")
	no.Restart = "no"
	down, up := c("aaa", "p", "s"), c("eee", "p", "s")
	down.Running = false
	ids := Record([]Container{c("bbb", "p", "s"), no, up}, []Container{down, up})
	if !slices.Equal(ids, []string{"bbb", "eee", "aaa"}) {
		t.Errorf("record: %v, want bbb eee aaa", ids)
	}
	if got := ParseRecord(append(RecordText(ids), "--all\n\nbbb\n"...)); !slices.Equal(got, ids) {
		t.Errorf("read back: %v, want %v", got, ids)
	}
}
