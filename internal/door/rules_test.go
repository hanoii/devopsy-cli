package door

import (
	"encoding/json"
	"errors"
	"github.com/hanoii/devopsy-cli/internal/uids"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/images"
)

var testPolicy = Policy{
	Project: "shop", User: "devopsy-shop", UID: "1", Space: "/space", Tree: "/home/devopsy-shop/shop",
	Joinable: []string{"traefik"}, ForbiddenIDs: []int{1000, 1001, 999},
	UIDs: []uint32{10001, 1900000000}, ProjectUIDs: []uint32{10001, 1900000000, 2000000000},
	Vets: []string{"traefik.*", "vetted.*"}, Labels: []string{"com.example.*", "solo"},
}

// fakePaths answers as a project user's tree would: links lists where a path
// ends, fails the paths whose read fails, and anything else ends where it says.
type fakePaths struct {
	links  map[string]string
	fails  map[string]error
	sealed []string
}

func (f *fakePaths) Real(path string) (string, error) {
	if err, ok := f.fails[path]; ok {
		return "", err
	}
	if r, ok := f.links[path]; ok {
		return r, nil
	}
	return filepath.Clean(path), nil
}

func (f *fakePaths) Within(root, rel string) error { return nil }

func (f *fakePaths) Seal(path string) (string, error) {
	f.sealed = append(f.sealed, path)
	return "/space/sealed/shop/abc/x", nil
}

func parse(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// safe is a service the rules take, with the given keys added.
func safe(extra string) string {
	return `{"image":"busybox:1.37","user":"10001:10001","security_opt":["no-new-privileges"]` + extra + `}`
}

func TestCheckFileTakesWhatTemplatesUse(t *testing.T) {
	t.Parallel()
	file := parse(t, `{"name":"shop-prod","x-any":1,
	  "networks":{"default":{"name":"shop-prod_default","internal":true},"proxy":{"name":"shop-prod_proxy"},"tunnel":{"name":"traefik","external":true}},
	  "volumes":{"data":{"name":"shop-prod_data"}},
	  "services":{"shop-web":`+safe(`,"read_only":true,"cap_add":["NET_BIND_SERVICE"],"cap_drop":["ALL"],"tmpfs":["/tmp"],
	    "labels":{"traefik.enable":"true","devopsy.data":"volumes","":""},
	    "environment":{"A":"b"},"networks":{"default":null,"tunnel":null},"logging":{"driver":"local"},
	    "deploy":{"resources":{"limits":{"memory":"1g"}}},"post_start":[{"command":["true"]}],
	    "volumes":[{"type":"volume","source":"data","target":"/d"},{"type":"tmpfs","target":"/t"}]`)+`}}`)
	if errs := CheckFile(file, testPolicy, "up", &fakePaths{}); len(errs) != 0 {
		t.Fatalf("refused: %v", errs)
	}
	labels := file["services"].(map[string]any)["shop-web"].(map[string]any)["labels"].(map[string]any)
	if _, ok := labels[""]; ok {
		t.Error("a label that interpolated to nothing stayed")
	}
}

// The pull policies under which compose runs the image the door read, and no network at all.
func TestCheckFileTakesWhatPullsNothingAtAStart(t *testing.T) {
	t.Parallel()
	for _, extra := range []string{`,"pull_policy":"missing"`, `,"pull_policy":"never"`, `,"pull_policy":"if_not_present"`, `,"network_mode":"none"`} {
		file := parse(t, `{"name":"shop-prod","services":{"web":`+safe(extra)+`}}`)
		if errs := CheckFile(file, testPolicy, "up", &fakePaths{}); len(errs) != 0 {
			t.Errorf("%s refused: %v", extra, errs)
		}
	}
}

// A rendered file escapes its `$` by doubling: what compose then makes of it is a `$`.
func TestCheckFileTakesEscapedDollars(t *testing.T) {
	t.Parallel()
	file := parse(t, `{"name":"shop-prod","services":{"web":`+safe(`,"command":["sh","-c","echo $$HOME"],"environment":{"A":"p$$w"}`)+`}}`)
	if errs := CheckFile(file, testPolicy, "up", &fakePaths{}); len(errs) != 0 {
		t.Errorf("refused: %v", errs)
	}
}

// The file compose runs behind the door names no variable alone, in a service's environment
// or a build's args, in either form (a map's null, a list's bare name): compose gives
// such a name its own environment's value, which behind the door is the door's (the deploy
// user's HOME, its PATH, DOCKER_CONFIG, a build's BUILDX_CONFIG), never the caller's, whose
// render resolved every name its environment sets. So one left is taken out (dropUnset), a
// value given kept as it is.
func TestCheckFileLeavesNoVariableToTheDoorsEnvironment(t *testing.T) {
	t.Parallel()
	ctx := "/home/devopsy-shop/shop/prod/releases/1/code"
	// alone are the variables v names with no value.
	alone := func(v any) []string {
		var names []string
		switch x := v.(type) {
		case map[string]any:
			for _, k := range sortedKeys(x) {
				if x[k] == nil {
					names = append(names, k)
				}
			}
		case []any:
			for _, e := range x {
				if s, ok := e.(string); ok && !strings.Contains(s, "=") {
					names = append(names, s)
				}
			}
		}
		return names
	}
	for _, tt := range []struct{ name, verb, extra string }{
		{"a service's environment, as compose renders it", "up", `,"environment":{"A":"b","HOME":null}`},
		{"a service's environment, as a list", "run", `,"environment":["A=b","PATH"]`},
		{"a service's environment at a create", "create", `,"environment":{"DOCKER_CONFIG":null}`},
		{"a build's args, as compose renders them", "build", `,"build":{"context":"` + ctx + `","args":{"A":"b","HOME":null}}`},
		{"a build's args, as a list", "build", `,"build":{"context":"` + ctx + `","args":["A=b","BUILDX_CONFIG"]}`},
	} {
		file := parse(t, `{"name":"shop-prod","services":{"web":`+safe(tt.extra)+`}}`)
		if errs := CheckFile(file, testPolicy, tt.verb, &fakePaths{}); len(errs) != 0 {
			t.Errorf("%s (%s): refused, where only its unset variables go: %v", tt.name, tt.verb, errs)
			continue
		}
		web := mapOf(mapOf(file["services"])["web"])
		left := append(alone(web["environment"]), alone(mapOf(web["build"])["args"])...)
		if len(left) != 0 {
			t.Errorf("%s (%s): compose behind the door is left %v to resolve in the door's own environment", tt.name, tt.verb, left)
		}
	}
	// The control: a variable with its value, an empty one included, passes as it is.
	file := parse(t, `{"name":"shop-prod","services":{"web":`+safe(`,"environment":{"A":"b","EMPTY":""},"build":{"context":"`+ctx+`","args":{"A":"b","EMPTY":""}}`)+`}}`)
	if errs := CheckFile(file, testPolicy, "build", &fakePaths{}); len(errs) != 0 {
		t.Fatalf("the control: a variable with its value refused: %v", errs)
	}
	web := mapOf(mapOf(file["services"])["web"])
	for _, key := range []any{web["environment"], mapOf(web["build"])["args"]} {
		if m := mapOf(key); m["A"] != "b" || m["EMPTY"] != "" || len(m) != 2 {
			t.Errorf("the control: a variable with its value changed: %v", m)
		}
	}
}

// A shutdown priority is the admin's to give, as a role is: the one given passes, however the
// number is written, and any other value refuses, a number or not.
func TestCheckFileShutdownPriorityAsGiven(t *testing.T) {
	t.Parallel()
	p, given := testPolicy, 100
	p.ShutdownPriority = &given
	file := func(v string) map[string]any {
		return parse(t, `{"name":"shop-prod","services":{"web":`+safe(`,"labels":{"devopsy.shutdown.priority":"`+v+`"}`)+`}}`)
	}
	for _, v := range []string{"100", "+100"} {
		if errs := CheckFile(file(v), p, "up", &fakePaths{}); len(errs) != 0 {
			t.Errorf("%s, the priority given: refused, %v", v, errs)
		}
	}
	for _, v := range []string{"99", "200", "high", ""} {
		if errs := CheckFile(file(v), p, "up", &fakePaths{}); !anyHolds(errs, "the shutdown priority") {
			t.Errorf("%s, not the priority given: %v, want a refusal", v, errs)
		}
	}
}

// Each is a way a compose file reaches past its project, and what refuses it.
func TestCheckFileRefuses(t *testing.T) {
	t.Parallel()
	svc := func(extra string) string { return `{"name":"shop-prod","services":{"web":` + safe(extra) + `}}` }
	tests := []struct{ name, file, want string }{
		{"another project's name", `{"name":"other-prod","services":{}}`, "another project's name"},
		{"a name that only starts the same", `{"name":"shopx-prod","services":{}}`, "another project's name"},
		{"an unknown top key", `{"name":"shop-prod","secrets":{}}`, "top: secrets"},
		{"privileged", svc(`,"privileged":true`), "web: privileged"},
		{"env_file, read as whoever runs compose", svc(`,"env_file":["/x"]`), "web: env_file"},
		{"label_file", svc(`,"label_file":["/x"]`), "web: label_file"},
		{"extends", svc(`,"extends":{"file":"/x","service":"y"}`), "web: extends"},
		{"provider, a program run as whoever runs compose", svc(`,"provider":{"type":"/tmp/evil"}`), "web: provider"},
		{"pid", svc(`,"pid":"host"`), "web: pid"},
		{"ipc", svc(`,"ipc":"host"`), "web: ipc"},
		{"devices", svc(`,"devices":["/dev/sda"]`), "web: devices"},
		{"volumes_from", svc(`,"volumes_from":["x"]`), "web: volumes_from"},
		{"runtime", svc(`,"runtime":"x"`), "web: runtime"},
		{"cgroup_parent", svc(`,"cgroup_parent":"x"`), "web: cgroup_parent"},
		{"a key nobody knows yet", svc(`,"new_in_compose_9":1`), "web: new_in_compose_9"},
		{"the host's network", svc(`,"network_mode":"host"`), "network_mode host"},
		{"another container's network", svc(`,"network_mode":"container:victim"`), "network_mode container:victim"},
		// Docker's default bridge, docker0, which every service with it shares, its
		// containers talking to each other's ports: none of the project's names.
		{"the default bridge", svc(`,"network_mode":"bridge"`), "network_mode bridge"},
		{"ports", svc(`,"ports":[{"target":80}]`), "web: ports"},
		{"a capability", svc(`,"cap_add":["SYS_ADMIN"]`), "cap_add SYS_ADMIN"},
		{"sysctls", svc(`,"sysctls":{"net.ipv4.ip_forward":"1"}`), "sysctls"},
		{"group_add", svc(`,"group_add":["999"]`), "group_add"},
		{"a log driver reaching out", svc(`,"logging":{"driver":"syslog"}`), "a log driver"},
		{"deploy past resources", svc(`,"deploy":{"mode":"host"}`), "deploy holds only"},
		{"a hook as root", svc(`,"post_start":[{"command":["x"],"user":"0"}]`), "hook may hold only"},
		{"a compose label", svc(`,"labels":{"com.docker.compose.project":"other-prod"}`), "label com.docker.compose.project"},
		{"devopsy's container label", svc(`,"labels":{"devopsy.env":"other-prod"}`), "label devopsy.env"},
		{"the door's label", svc(`,"labels":{"devopsy.door":"devopsy-shop"}`), "label devopsy.door"},
		{"a role not given", svc(`,"labels":{"devopsy.role":"proxy"}`), "the role proxy"},
		{"a shutdown priority not given", svc(`,"labels":{"devopsy.shutdown.priority":"100"}`), "the shutdown priority 100"},
		{"a bind mount of type npipe", svc(`,"volumes":[{"type":"npipe","source":"x"}]`), "a mount of type npipe"},
		{"a bind of the host", svc(`,"volumes":[{"type":"bind","source":"/","target":"/h"}]`), "a host path"},
		{"a bind of the socket", svc(`,"volumes":[{"type":"bind","source":"/var/run/docker.sock","target":"/s"}]`), "a host path"},
		{"another's entry", svc(`,"volumes":[{"type":"bind","source":"/space/mnt/other-prod/data","target":"/d"}]`), "a host path"},
		{"its mnt itself, not an entry", svc(`,"volumes":[{"type":"bind","source":"/space/mnt/shop-prod","target":"/d"}]`), "a host path"},
		{"its tree, writable", svc(`,"volumes":[{"type":"bind","source":"/home/devopsy-shop/shop/prod/x","target":"/d"}]`), "a host path"},
		{"a volume with options", `{"name":"shop-prod","volumes":{"v":{"name":"shop-prod_v","driver_opts":{"device":"/"}}}}`, "volume v"},
		{"another's volume", `{"name":"shop-prod","volumes":{"v":{"name":"other-prod_v","external":true}}}`, "volume v"},
		{"an external network not given", `{"name":"shop-prod","networks":{"n":{"name":"other-prod_default","external":true}}}`, "another's"},
		{"a macvlan network", `{"name":"shop-prod","networks":{"n":{"name":"shop-prod_n","driver":"macvlan"}}}`, "plain network"},
		{"bind propagation, reaching the host's mounts", svc(`,"volumes":[{"type":"bind","source":"/space/mnt/shop-prod/data","target":"/d","bind":{"propagation":"rshared"}}]`), "a mount's bind: propagation"},
		{"selinux relabeling the source", svc(`,"volumes":[{"type":"bind","source":"/space/mnt/shop-prod/data","target":"/d","bind":{"selinux":"z"}}]`), "a mount's bind: selinux"},
		{"a mount of a key nobody knows", svc(`,"volumes":[{"type":"tmpfs","target":"/d","x":1}]`), "a mount: x"},
		{"a network's driver options on a service", svc(`,"networks":{"default":{"driver_opts":{"a":"b"}}}`), "network default: driver_opts"},
		{"a mac address", svc(`,"networks":{"default":{"mac_address":"x"}}`), "network default: mac_address"},
		{"a volume's labels and driver", `{"name":"shop-prod","volumes":{"v":{"name":"shop-prod_v","driver":"x"}}}`, "volume v"},
		// What compose and devopsy read of a volume is theirs, as on the door's volume create.
		{"a volume labelled as compose's", `{"name":"shop-prod","volumes":{"v":{"name":"shop-prod_v","labels":{"com.docker.compose.project":"other-prod"}}}}`, "volume v"},
		{"a volume labelled as devopsy's", `{"name":"shop-prod","volumes":{"v":{"name":"shop-prod_v","labels":{"devopsy.data":"true"}}}}`, "volume v"},
		// IPv6 a project's network does without: fewer paths across its server to keep shut.
		{"a network with IPv6", `{"name":"shop-prod","networks":{"n":{"name":"shop-prod_n","enable_ipv6":true}}}`, "plain network"},
		{"a network's address space", `{"name":"shop-prod","networks":{"n":{"name":"shop-prod_n","ipam":{"config":[{"subnet":"10.0.0.0/8"}]}}}}`, "plain network"},
		// A bridge of another name than Docker's (br-+) is one the project users' firewall
		// does not match: only the deploy user renames one.
		{"a network's bridge renamed", `{"name":"shop-prod","networks":{"n":{"name":"shop-prod_n","driver_opts":{"com.docker.network.bridge.name":"eth9"}}}}`, "plain network"},
		{"labels in another form", svc(`,"labels":"a=b"`), "labels must be a map"},
		{"mounts in another form", svc(`,"volumes":{"a":"b"}`), "volumes must be a list"},
		{"ports in another form", svc(`,"ports":"80:80"`), "ports must be a list"},
		{"a capability in another form", svc(`,"cap_add":"SYS_ADMIN"`), "cap_add must be a list"},
		{"a variable in a service", svc(`,"image":"${X}"`), "a variable"},
		{"a variable in a key", `{"name":"shop-prod","services":{"${X}":{}}}`, "a variable"},
		// A start runs the image the door read: compose pulling or building one then would run another.
		{"a pull at every start", svc(`,"pull_policy":"always"`), "pull_policy always"},
		{"a pull once a day", svc(`,"pull_policy":"daily"`), "pull_policy daily"},
		{"a build at every start", svc(`,"pull_policy":"build"`), "pull_policy build"},
		{"an alias on a shared network", `{"name":"shop-prod","networks":{"t":{"name":"traefik","external":true}},"services":{"shop-web":` + safe(`,"networks":{"t":{"aliases":["victim"]}}`) + `}}`, "an alias on the shared network"},
		// Compose makes a service's name an alias on each of its networks.
		{"another's name on a shared network", `{"name":"shop-prod","networks":{"t":{"name":"traefik","external":true}},"services":{"traefik":` + safe(`,"networks":{"t":null}`) + `}}`, "a service is named shop-<name>"},
		{"another's name on a shared default", `{"name":"shop-prod","networks":{"default":{"name":"traefik","external":true}},"services":{"traefik":` + safe(``) + `}}`, "a service is named shop-<name>"},
		// No networks of its own, said as an empty map or none: compose puts it on default all
		// the same, as with no key.
		{"another's name on a shared default, networks empty", `{"name":"shop-prod","networks":{"default":{"name":"traefik","external":true}},"services":{"traefik":` + safe(`,"networks":{}`) + `}}`, "a service is named shop-<name>"},
		{"another's name on a shared default, networks null", `{"name":"shop-prod","networks":{"default":{"name":"traefik","external":true}},"services":{"traefik":` + safe(`,"networks":null`) + `}}`, "a service is named shop-<name>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			errs := CheckFile(parse(t, tt.file), testPolicy, "up", &fakePaths{})
			if !anyHolds(errs, tt.want) {
				t.Errorf("want a refusal holding %q, got %v", tt.want, errs)
			}
		})
	}
}

// A refusal a project user reads says what the rule takes, never an example the next check
// refuses: a user that is a name, none at all or the host's points to this environment's uid
// as uid and gid; sysctls and group_add are named apart; a capability names the one allowed.
func TestCheckFileRefusalsSayTheRule(t *testing.T) {
	t.Parallel()
	const uid = `this environment's uid goes, as uid and gid ("${DEVOPSY_UID:?}:${DEVOPSY_UID:?}", or DEVOPSY_PROJECT_UID)`
	for name, c := range map[string]struct{ service, want string }{
		"a name":       {`{"image":"busybox:1.37","user":"root","security_opt":["no-new-privileges"]}`, `web: user "root": a name, where this environment's uid goes in numbers, as uid and gid`},
		"none":         {`{"image":"busybox:1.37","security_opt":["no-new-privileges"]}`, "web: no user:, where " + uid},
		"the host's":   {`{"image":"busybox:1.37","user":"0:0","security_opt":["no-new-privileges"]}`, "web: user 0:0: an id of the host's, where " + uid},
		"sysctls":      {safe(`,"sysctls":{"net.ipv4.ip_forward":"1"}`), "web: sysctls, which a project user's service may not set"},
		"a key":        {safe(`,"privileged":true`), "web: privileged, a key a project user's service may not hold"},
		"a capability": {safe(`,"cap_add":["SYS_ADMIN"]`), "web: cap_add SYS_ADMIN: NET_BIND_SERVICE is the one capability a project user's service may add"},
	} {
		errs := CheckFile(parse(t, `{"name":"shop-prod","services":{"web":`+c.service+`}}`), testPolicy, "up", &fakePaths{})
		if !anyHolds(errs, c.want) {
			t.Errorf("%s: want a refusal holding %q, got %v", name, c.want, errs)
		}
		if name == "sysctls" && anyHolds(errs, "group_add") {
			t.Errorf("sysctls alone refused as group_add too: %v", errs)
		}
	}
}

// A service's labels in a list are checked as in a map: the file is the caller's, and
// compose takes a list too (docker compose config turns it into these labels), where
// checkLabels and carriesLabel would leave a role, devopsy's own labels and the vet's
// labels unread.
func TestCheckFileLabelsInListForm(t *testing.T) {
	t.Parallel()
	for _, label := range []string{"devopsy.role=proxy", "devopsy.env=other-prod", "devopsy.task=owners"} {
		file := parse(t, `{"name":"shop-prod","services":{"web":`+safe(`,"labels":["`+label+`"]`)+`}}`)
		if errs := CheckFile(file, testPolicy, "up", &fakePaths{}); len(errs) == 0 {
			t.Errorf("%s went through in a list", label)
		}
	}
}

// At a start a service's label passes under devopsy's own prefix (in its case: the door's
// rules read those exactly), as a vet's or one the admin lets through (door: labels:), a key or
// a namespace, in any case, or as image metadata (a namespace like io.buildah.*, a key like
// name), and any other is refused as an UncheckedLabel, which the door says with the admin's
// code: devopsy knows no tool that reads labels, so no other is harmless by default. A verb
// that starts nothing takes it, so what runs can still be read and taken down.
func TestCheckFileUncheckedLabels(t *testing.T) {
	t.Parallel()
	file := func(key string) map[string]any {
		return parse(t, `{"name":"shop-prod","services":{"web":`+safe(`,"labels":{"`+key+`":"x"}`)+`}}`)
	}
	for _, key := range []string{"traefik.enable", "Traefik.Enable", "vetted.x", "com.example.a", "COM.Example.a", "solo", "Solo", "devopsy.data",
		"org.opencontainers.image.title", "org.label-schema.name", "maintainer", "io.buildah.version", "io.s2i.scripts-url",
		"io.k8s.description", "name", "Name", "cpe", "usage"} {
		if errs := CheckFile(file(key), testPolicy, "up", &fakePaths{}); len(errs) != 0 {
			t.Errorf("%s refused: %v", key, errs)
		}
	}
	for _, verb := range []string{"up", "create", "run"} {
		for _, key := range []string{"ofelia.job-exec.x.command", "com.examplex", "traefik", "solo.x", "maintainers", "org.opencontainersx",
			"io.k8s.x", "namespace.x", "help", "run", "install"} {
			errs := CheckFile(file(key), testPolicy, verb, &fakePaths{})
			var u *UncheckedLabel
			if len(errs) != 1 || !errors.As(errs[0], &u) || u.Service != "web" || !slices.Equal(u.Keys, []string{key}) {
				t.Errorf("%s at %s: %v", key, verb, errs)
			}
		}
	}
	// devopsy's or compose's namespace in another case is refused for the project alone, without
	// the admin's code: no admin can let it through, as the config refuses such an entry.
	for _, key := range []string{"Devopsy.data", "COM.Docker.Compose.x"} {
		errs := CheckFile(file(key), testPolicy, "up", &fakePaths{})
		var u *UncheckedLabel
		if len(errs) != 1 || errors.As(errs[0], &u) || !strings.Contains(errs[0].Error(), key) {
			t.Errorf("%s: %v", key, errs)
		}
	}
	// A service's labels neither checked nor let through are one refusal, named together.
	two := parse(t, `{"name":"shop-prod","services":{"web":`+safe(`,"labels":{"b.x":"1","a.x":"1","traefik.enable":"true"}`)+`}}`)
	if errs := CheckFile(two, testPolicy, "up", &fakePaths{}); len(errs) != 1 || errs[0].Error() != "refused: web: the labels a.x and b.x are ones this server neither checks nor lets through" {
		t.Errorf("two unchecked labels: %v", errs)
	}
	for _, verb := range []string{"logs", "down", "ps", "pull", "build"} {
		if errs := CheckFile(file("ofelia.job-exec.x.command"), testPolicy, verb, &fakePaths{}); len(errs) != 0 {
			t.Errorf("at %s, an unchecked label refused: %v", verb, errs)
		}
	}
}

// A source compose would interpolate is refused: the door checks words and compose then
// interpolates them, the file being the caller's with no `$$` guaranteed (docker compose
// config gives this source as /space/mnt/shop-prod/..). The daemon would then bind
// /space/mnt, every project's entries, and the container's uid is the caller's to choose.
func TestCheckFileBindSurvivesInterpolation(t *testing.T) {
	t.Parallel()
	file := parse(t, `{"name":"shop-prod","services":{"web":`+safe(`,"volumes":[{"type":"bind","source":"/space/mnt/shop-prod/${X:-..}","target":"/d"}]`)+`}}`)
	if errs := CheckFile(file, testPolicy, "up", &fakePaths{}); len(errs) == 0 {
		t.Errorf("an interpolated source went through: %v", file["services"].(map[string]any)["web"].(map[string]any)["volumes"])
	}
}

func anyHolds(errs []error, want string) bool {
	for _, err := range errs {
		var r *Refusal
		if errors.As(err, &r) && strings.Contains(r.Why, want) {
			return true
		}
	}
	return false
}

func TestCheckFileIdentity(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, service string
		refused       bool
	}{
		{"numbers", `{"user":"10001:10001","security_opt":["no-new-privileges"]}`, false},
		{"no-new-privileges:true", `{"user":"10001:10001","security_opt":["no-new-privileges:true"]}`, false},
		{"no user", `{"security_opt":["no-new-privileges"]}`, true},
		{"root", `{"user":"0:0","security_opt":["no-new-privileges"]}`, true},
		// A project user made later takes an id of that range, which no container holds.
		{"a project user's range", `{"user":"50000:10001","security_opt":["no-new-privileges"]}`, true},
		{"a project user's range, its group", `{"user":"10001:59999","security_opt":["no-new-privileges"]}`, true},
		{"past a uid", `{"user":"99999999999999999999:1","security_opt":["no-new-privileges"]}`, true},
		// Only the environment's uid or its project's, uid and gid alike: no other
		// environment's container shares it.
		{"the project's uid", `{"user":"1900000000:1900000000","security_opt":["no-new-privileges"]}`, false},
		{"another environment's uid", `{"user":"2000000000:2000000000","security_opt":["no-new-privileges"]}`, true},
		{"a uid no claim holds", `{"user":"49999:49999","security_opt":["no-new-privileges"]}`, true},
		{"uid and gid apart", `{"user":"10001:1900000000","security_opt":["no-new-privileges"]}`, true},
		// The end's own uid (EndUID), whose kill(-1) reaches what runs as it.
		{"the end's uid", `{"user":"2147483646:10001","security_opt":["no-new-privileges"]}`, true},
		{"root's group", `{"user":"10001:0","security_opt":["no-new-privileges"]}`, true},
		{"a name, which an image's passwd can make root", `{"user":"app:app","security_opt":["no-new-privileges"]}`, true},
		{"a uid alone, leaving the image's group", `{"user":"10001","security_opt":["no-new-privileges"]}`, true},
		{"a host user's uid", `{"user":"1000:10001","security_opt":["no-new-privileges"]}`, true},
		{"the socket's group", `{"user":"10001:999","security_opt":["no-new-privileges"]}`, true},
		{"no no-new-privileges", `{"user":"10001:10001"}`, true},
		{"seccomp off beside it", `{"user":"10001:10001","security_opt":["no-new-privileges","seccomp=unconfined"]}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			errs := CheckFile(parse(t, `{"name":"shop-prod","services":{"web":`+tt.service+`}}`), testPolicy, "up", &fakePaths{})
			if (len(errs) != 0) != tt.refused {
				t.Errorf("refused %v, want %v: %v", len(errs) != 0, tt.refused, errs)
			}
		})
	}
}

// A path that ends in an entry is pinned to where it ends, so a link swapped in
// later reaches no restart; and one that ends elsewhere is refused, whatever it says.
func TestCheckFilePinsBinds(t *testing.T) {
	t.Parallel()
	through := "/home/devopsy-shop/shop/prod/current/.devopsy/mnt/data"
	entry := "/space/mnt/shop-prod/data"
	conf := "/home/devopsy-shop/shop/prod/current/.devopsy/conf"
	confReal := "/home/devopsy-shop/shop/prod/releases/1/code/.devopsy/conf"
	paths := &fakePaths{links: map[string]string{through: entry, conf: confReal}}
	file := parse(t, `{"name":"shop-prod","services":{"web":`+safe(`,"volumes":[
	  {"type":"bind","source":"`+through+`","target":"/d"},
	  {"type":"bind","source":"`+conf+`","target":"/c","read_only":true}]`)+`}}`)
	if errs := CheckFile(file, testPolicy, "up", paths); len(errs) != 0 {
		t.Fatal(errs)
	}
	vols := file["services"].(map[string]any)["web"].(map[string]any)["volumes"].([]any)
	if got := vols[0].(map[string]any)["source"]; got != entry {
		t.Errorf("the entry holds %v, want %s", got, entry)
	}
	if got := vols[1].(map[string]any)["source"]; got != "/space/sealed/shop/abc/x" {
		t.Errorf("the release file holds %v, want its sealed copy", got)
	}
	if len(paths.sealed) != 1 || paths.sealed[0] != confReal {
		t.Errorf("sealed %v, want its real path", paths.sealed)
	}
	// A verb that makes no container seals nothing (a read, an extract and a hash for none),
	// its paths checked all the same; one that does seals as up does.
	for verb, seals := range map[string]bool{"ps": false, "logs": false, "exec": false, "down": false, "pull": false, "create": true, "run": true} {
		paths := &fakePaths{links: map[string]string{through: entry, conf: confReal}}
		file := parse(t, `{"name":"shop-prod","services":{"web":`+safe(`,"volumes":[
		  {"type":"bind","source":"`+conf+`","target":"/c","read_only":true}]`)+`}}`)
		if errs := CheckFile(file, testPolicy, verb, paths); len(errs) != 0 {
			t.Fatalf("%s: %v", verb, errs)
		}
		if got := len(paths.sealed) == 1; got != seals {
			t.Errorf("%s sealed %v", verb, paths.sealed)
		}
	}
	// shared/mnt swapped for a link to another's entries.
	paths = &fakePaths{links: map[string]string{through: "/space/mnt/other-prod/data"}}
	file = parse(t, `{"name":"shop-prod","services":{"web":`+safe(`,"volumes":[{"type":"bind","source":"`+through+`","target":"/d"}]`)+`}}`)
	if errs := CheckFile(file, testPolicy, "up", paths); !anyHolds(errs, "a host path") {
		t.Errorf("a swapped shared/mnt: %v", errs)
	}
}

func TestCheckFileBuild(t *testing.T) {
	t.Parallel()
	ctx := "/home/devopsy-shop/shop/prod/releases/1/code"
	build := func(b string) string {
		return `{"name":"shop-prod","services":{"web":{"user":"10001:10001","security_opt":["no-new-privileges"],"build":` + b + `}}}`
	}
	service := func(file map[string]any) map[string]any {
		return file["services"].(map[string]any)["web"].(map[string]any)
	}
	file := parse(t, build(`{"context":"`+ctx+`","dockerfile":"docker/Dockerfile","args":{"A":"b"}}`))
	if errs := CheckFile(file, testPolicy, "build", &fakePaths{}); len(errs) != 0 {
		t.Fatal(errs)
	}
	b := service(file)["build"].(map[string]any)
	if b["context"] != "/space/sealed/shop/abc/x" || b["dockerfile"] != "docker/Dockerfile" {
		t.Errorf("not built from a sealed copy: %v", b)
	}
	// Any other verb never reads the block.
	file = parse(t, build(`{"context":"/etc","ssh":["default"]}`))
	if errs := CheckFile(file, testPolicy, "up", &fakePaths{}); len(errs) != 0 {
		t.Fatal(errs)
	}
	if s := service(file); s["build"] != nil {
		t.Errorf("an up keeps the build: %v", s["build"])
	}
	// Nor a pull, which runs no compose: the door reads only that the service builds.
	file = parse(t, build(`{"context":"/etc"}`))
	if errs := CheckFile(file, testPolicy, "pull", &fakePaths{}); len(errs) != 0 {
		t.Fatal(errs)
	}
	tests := []struct{ name, block, want string }{
		{"a context outside", `{"context":"/home/devopsy"}`, "a context outside"},
		{"a Dockerfile outside", `{"context":"` + ctx + `","dockerfile":"../../../../../../home/devopsy/.ssh/id"}`, "a Dockerfile outside"},
		{"ssh, the deploy user's agent", `{"context":"` + ctx + `","ssh":["default"]}`, "build: ssh"},
		{"secrets", `{"context":"` + ctx + `","secrets":["k"]}`, "build: secrets"},
		{"another context, a path", `{"context":"` + ctx + `","additional_contexts":{"a":"/etc"}}`, "only another service's build"},
		{"the host's network", `{"context":"` + ctx + `","network":"host"}`, "build: network"},
		{"privileged", `{"context":"` + ctx + `","privileged":true}`, "build: privileged"},
		{"an entitlement", `{"context":"` + ctx + `","entitlements":["network.host"]}`, "build: entitlements"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if errs := CheckFile(parse(t, build(tt.block)), testPolicy, "build", &fakePaths{}); !anyHolds(errs, tt.want) {
				t.Errorf("want %q, got %v", tt.want, errs)
			}
		})
	}
	// A build writes devopsy's name for it, whatever image: says (a registry's included),
	// so no name a project writes is one a registry serves; a start runs that name, unless
	// devopsy's own file holds the service on a pin or a hold of its own.
	named := func(image string) string {
		return `{"name":"shop-prod","services":{"web":{"image":"` + image + `","user":"10001:10001","security_opt":["no-new-privileges"],"build":{"context":"` + ctx + `"}}}}`
	}
	for _, image := range []string{"", "mongo-express:1", "other-prod-app", "shop-prod-app:1", "shop-prod-app:devopsy-other-prod-1", "registry.example.com/shop/app:1"} {
		for _, verb := range []string{"build", "up", "run", "down"} {
			file = parse(t, named(image))
			if errs := CheckFile(file, testPolicy, verb, &fakePaths{}); len(errs) != 0 {
				t.Fatalf("%s %s: %v", verb, image, errs)
			}
			if got := service(file)["image"]; got != "devopsy.internal/shop-prod/web" {
				t.Errorf("%s of image %q runs %v", verb, image, got)
			}
		}
	}
	for _, image := range []string{"registry.example.com/shop/app:1@sha256:abc", "devopsy.internal/shop-prod/web:devopsy-shop-prod-20260101000000", "devopsy.internal/shop-stage/web"} {
		file = parse(t, named(image))
		if errs := CheckFile(file, testPolicy, "up", &fakePaths{}); len(errs) != 0 {
			t.Fatalf("%s: %v", image, errs)
		}
		if got := service(file)["image"]; got != image {
			t.Errorf("a start held on %s runs %v", image, got)
		}
	}
	// A pull fetches what a registry serves under image: (image mode's builds): never renamed.
	file = parse(t, named("registry.example.com/shop/app:1"))
	if errs := CheckFile(file, testPolicy, "pull", &fakePaths{}); len(errs) != 0 {
		t.Fatal(errs)
	}
	if got := service(file)["image"]; got != "registry.example.com/shop/app:1" {
		t.Errorf("a pull renamed its image: %v", got)
	}
	// A context that is a link out of the tree.
	paths := &fakePaths{links: map[string]string{ctx + "/ctx": "/home/devopsy"}}
	if errs := CheckFile(parse(t, build(`{"context":"`+ctx+`/ctx"}`)), testPolicy, "build", paths); !anyHolds(errs, "a context outside") {
		t.Errorf("a linked context: %v", errs)
	}
}

func TestCheckVerb(t *testing.T) {
	t.Parallel()
	tests := []struct {
		argv string
		ok   bool
	}{
		{"up -d --wait --remove-orphans", true},
		// A start runs the image the door read: compose pulling one then would run another.
		{"up --pull never web", true},
		{"up --pull missing web", false},
		{"create --pull=never", true},
		{"up --pull always web", false},
		{"up -d --pull=always", false},
		{"create --pull always", false},
		{"up --wait-timeout=30", true},
		{"down -v --rmi local", true},
		{"down --rmi=local", true},
		{"logs --tail 10 -f web", true},
		{"ps -q web --all", true},
		{"pull --ignore-buildable", true},
		{"exec -T web sh -c --anything", true},
		{"run --rm -T web --privileged", true},
		{"build --pull", true},
		{"down --rmi all", false},
		{"down --rmi=all", false},
		{"up --build", false},
		{"up --env-file /x", false},
		{"exec -u 0 web sh", false},
		{"exec --privileged web sh", false},
		// Who a shell runs as is held as a service's user: is: numbers, never root or a
		// host id (ForbiddenIDs), and never a name, which the image maps to any uid.
		{"exec -u 10001:10001 web sh", true},
		{"exec -u 1000 web sh", false},
		{"exec -u 10001:999 web sh", false},
		{"exec --user app web sh", false},
		{"exec -u admin web sh", false},
		{"exec --user=admin:admin web sh", false},
		{"exec -u root:root web sh", false},
		{"exec -u 1:0 web sh", false},
		{"exec -u 00 web sh", false},
		{"run -v /:/h web", false},
		{"run --cap-add ALL web", false},
		{"run --service-ports web", false},
		// An entrypoint is the container's own process, as the file's entrypoint: is, and
		// the flags after its value are still checked.
		{"run --rm --no-deps --quiet-pull -T --entrypoint sh web -c x", true},
		{"run --entrypoint= web", true},
		{"run --entrypoint sh -v /:/h web", false},
		{"run --entrypoint", false},
		{"exec --entrypoint sh web sh", false},
		// A variable named alone would take the door's own value: the client gives the
		// caller's (composeEnvNamed), so one reaching the door has its value.
		{"run -e A=1 --env B= web", true},
		{"exec -e=A=1 --env=B=x web sh", true},
		{"run -e HOME web", false},
		{"exec --env HOME web sh", false},
		{"run -e=HOME web", false},
		{"exec --env=PATH web sh", false},
		{"cp web:/x /y", false},
		{"config", false},
		{"publish x", false},
		{"bridge convert", false},
		{"up --wait-timeout", false},
		{"up -d=true", false},
		{"web --privileged", false},
		{"logs web --unknown", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.argv, func(t *testing.T) {
			t.Parallel()
			err := testPolicy.CheckVerb(strings.Fields(tt.argv))
			if (err == nil) != tt.ok {
				t.Errorf("ok %v, want %v: %v", err == nil, tt.ok, err)
			}
		})
	}
}

// Every way compose's flags (pflag 1.0.10, compose 5.5's run and exec) read a variable named
// alone is refused, so compose behind the door never fills one from the door's environment: the
// shorthand with its value attached or after other shorthands, a value that is empty, a flag
// given again after one with its value, the flag past a `--`, and the file of variables, which
// compose would read as the deploy user. The control is the same variable with its value.
func TestCheckVerbRefusesEverySpellingOfAVariableNamedAlone(t *testing.T) {
	t.Parallel()
	for _, argv := range [][]string{
		{"run", "-eHOME", "web"},
		{"exec", "-eHOME", "web", "sh"},
		{"run", "-Te", "HOME", "web"},
		{"run", "-TeHOME", "web"},
		{"exec", "-de=HOME", "web", "sh"},
		{"exec", "-Te=HOME", "web", "sh"},
		{"run", "-T=true", "-e", "HOME", "web"},
		{"run", "-e", "", "web"},
		{"run", "-e=", "web"},
		{"run", "--env=", "web"},
		{"exec", "--env", "", "web", "sh"},
		{"run", "-e"},
		{"exec", "--env"},
		{"run", "-e", "A=1", "-e", "HOME", "web"},
		{"exec", "--env=A=1", "--env=HOME", "web", "sh"},
		{"run", "-e", "A=1", "--env", "HOME", "-e", "B=2", "web"},
		{"run", "-e", "HOME\n", "web"},
		{"run", "-e", " HOME", "web"},
		{"run", "--", "-e", "HOME", "web"},
		{"run", "--ENV", "HOME", "web"},
		{"run", "-E", "HOME", "web"},
		{"run", "--env-from-file", "/etc/environment", "web"},
		{"run", "--env-from-file=/etc/environment", "web"},
		{"exec", "--env-from-file", "/etc/environment", "web", "sh"},
	} {
		if err := testPolicy.CheckVerb(argv); err == nil {
			t.Errorf("%q passed: compose would resolve a variable in the door's own environment", argv)
		}
	}
	for _, argv := range [][]string{
		{"run", "-e", "HOME=/x", "web"},
		{"exec", "-e=HOME=/x", "--env=PATH=", "web", "sh"},
		{"run", "-e", "A=1", "--env", "B=a b\nc", "web"},
		// Past the service the words are its command's, which compose leaves alone (run's and
		// exec's flags are not interspersed).
		{"run", "-e", "A=1", "web", "env", "-e", "HOME"},
		{"exec", "web", "sh", "-e", "HOME"},
	} {
		if err := testPolicy.CheckVerb(argv); err != nil {
			t.Errorf("the control: %q refused: %v", argv, err)
		}
	}
}

// A value handed over (Policy.EnvValues) passes only with the exec or the run that names its
// variable alone among compose's own flags, before the service: every other verb, which has
// no such flag, refuses it, and so do a variable given its value on the command line and one
// named past the service, in its command's words. Compose would otherwise read a file of
// variables holding a name nothing it runs asked for.
func TestCheckVerbTakesAValueOnlyOfAVariableExecOrRunNames(t *testing.T) {
	t.Parallel()
	p := testPolicy
	p.EnvValues = map[string]string{"A": "1"}
	names := [][]string{{"-e", "A", "web"}, {"--env", "A", "web", "true"}, {"-e=A", "web"}, {"--env=A", "web"}, {"-T", "-e", "A", "-e", "A", "web"}}
	others := [][]string{nil, {"web"}, {"web", "-e", "A"}, {"-e", "A=2", "web"}, {"-e", "B=1", "web"}, {"-w", "-e", "A", "web"}, {"-e"}}
	for _, verb := range slices.Sorted(maps.Keys(Verbs)) {
		named := verb == "exec" || verb == "run"
		for _, rest := range names {
			if err := p.CheckVerb(append([]string{verb}, rest...)); (err == nil) != named {
				t.Errorf("%s %q with a value of A: %v, want it taken only by exec and run", verb, rest, err)
			}
		}
		for _, rest := range others {
			if err := p.CheckVerb(append([]string{verb}, rest...)); err == nil {
				t.Errorf("%s %q with a value of A, which it does not name alone: taken", verb, rest)
			}
		}
		// The control: the verb itself passes with no value handed over, so the value refuses it.
		if err := testPolicy.CheckVerb([]string{verb, "web"}); err != nil {
			t.Fatalf("the control: %s web refused with no value handed over: %v", verb, err)
		}
	}
}

// A service's environment or a build's args in a form compose would not render is still left
// with no name for compose to resolve behind the door: a list's entry that is no string, which
// compose refuses to read, stays for compose to refuse, and a name alone goes whatever is
// beside it.
func TestCheckFileDropsANameAloneBesideAnything(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ extra, want string }{
		{`,"environment":["HOME","A=","B=1","PATH","=x"," HOME","HOME "]`, `["A=","B=1","=x"]`},
		{`,"environment":{"HOME":null,"A":"","B":1,"C":true,"":null}`, `{"A":"","B":1,"C":true}`},
		{`,"environment":["HOME",1,null,"A=1"]`, `[1,null,"A=1"]`},
		{`,"environment":null`, `null`},
	} {
		file := parse(t, `{"name":"shop-prod","services":{"web":`+safe(tt.extra)+`}}`)
		if errs := CheckFile(file, testPolicy, "run", &fakePaths{}); len(errs) != 0 {
			t.Errorf("%s: refused: %v", tt.extra, errs)
			continue
		}
		got, err := json.Marshal(mapOf(mapOf(file["services"])["web"])["environment"])
		if err != nil || string(got) != tt.want {
			t.Errorf("%s: compose is left the environment %s (%v), want %s", tt.extra, got, err, tt.want)
		}
	}
}

func TestNameOf(t *testing.T) {
	t.Parallel()
	tree := testPolicy.Tree
	tests := []struct{ path, want string }{
		{tree + "/prod", "shop-prod"},
		{tree + "/eu/prod", "shop-eu-prod"},
		{tree, ""},
		{tree + "/../other/prod", ""},
		{tree + "/a/b/c", ""},
		{tree + "/Prod", ""},
		{tree + "/.hidden", ""},
		{"/home/devopsy-other/other/prod", ""},
		{tree + "x/prod", ""},
	}
	for _, tt := range tests {
		got, err := testPolicy.NameOf(tt.path)
		if got != tt.want || (err == nil) != (tt.want != "") {
			t.Errorf("%s: %q, %v, want %q", tt.path, got, err, tt.want)
		}
	}
}

// A compose name of this project's is one word: OwnName goes by a prefix and Mnt by
// filepath.Join, so a name holding `..` would put its mnt anywhere. CheckFile would take a
// bind of it, and the door's `entries`, which runs on a file not yet checked, would set an
// ACL and make a directory there as the deploy user (TestDoorEntriesStayInItsMnt).
func TestCheckFileNameIsOneWord(t *testing.T) {
	t.Parallel()
	name := "shop-x/../../../home/deploy/.docker"
	if testPolicy.OwnName(name) {
		t.Errorf("%s is this project's", name)
	}
	file := parse(t, `{"name":"`+name+`","services":{"web":`+safe(`,"volumes":[{"type":"bind","source":"/home/deploy/.docker/cli-plugins","target":"/x"}]`)+`}}`)
	if errs := CheckFile(file, testPolicy, "up", &fakePaths{}); len(errs) == 0 {
		t.Errorf("a bind of the deploy user's home taken: %v", file["services"])
	}
}

// NameOf leaves out Others, as OwnName does: <tree>/eu-prod is the compose name of the
// project shop-eu's prod, and the door's `mnt` would open that project's
// <space>/mnt/shop-eu-prod to this user by an ACL (closedDir), no longer "closed to every
// other user", its data readable.
func TestNameOfLeavesLongerProjects(t *testing.T) {
	t.Parallel()
	p := testPolicy
	p.Others = []string{"shop-eu"}
	for _, env := range []string{"/eu-prod", "/eu/prod"} {
		if got, err := p.NameOf(p.Tree + env); err == nil {
			t.Errorf("%s: %s, another project's", env, got)
		}
	}
}

// A build takes another service's build of the same file as a context (compose's
// additional_contexts: service:<name>), its way to build one service on another: that build
// runs on the project's own builder from its own release, under the project's own name. Any
// other context is refused: a path the client would read with the deploy user's rights, an
// image (docker-image://) the project's builder would fetch past a claim, a URL, the service
// itself, a service with no build or none of the file, a name not one word.
func TestCheckFileBuildOnAnotherServicesBuild(t *testing.T) {
	t.Parallel()
	ctx := "/home/devopsy-shop/shop/prod/releases/1/code"
	file := func(contexts string) map[string]any {
		return parse(t, `{"name":"shop-prod","services":{`+
			`"base":`+safe(`,"build":{"context":"`+ctx+`/base"}`)+`,`+
			`"db":`+strings.Replace(safe(``), "busybox:1.37", "mariadb:11.8", 1)+`,`+
			`"app":`+safe(`,"build":{"context":"`+ctx+`","additional_contexts":`+contexts+`}`)+`}}`)
	}
	if errs := CheckFile(file(`{"shop-base":"service:base"}`), testPolicy, "build", &fakePaths{}); len(errs) != 0 {
		t.Errorf("another service's build as a context: %v", errs)
	}
	for contexts, want := range map[string]string{
		`{"shop-base":"/etc"}`:                       "only another service's build",
		`{"shop-base":"../base"}`:                    "only another service's build",
		`{"shop-base":"docker-image://alpine:3.22"}`: "only another service's build",
		`{"shop-base":"https://example.com/x.git"}`:  "only another service's build",
		`{"shop-base":"target:base"}`:                "only another service's build",
		`{"shop-base":"service:app"}`:                "no other service of this file that builds",
		`{"shop-base":"service:db"}`:                 "no other service of this file that builds",
		`{"shop-base":"service:blog"}`:               "no other service of this file that builds",
		`{"shop base":"service:base"}`:               "a name not one word",
		`["shop-base=service:base"]`:                 "additional_contexts must be a map",
	} {
		if errs := CheckFile(file(contexts), testPolicy, "build", &fakePaths{}); !anyHolds(errs, want) {
			t.Errorf("%s: %v, want %q", contexts, errs, want)
		}
	}
}

// A bind's source, a build's context or its Dockerfile whose read failed (Paths.Real) refuses,
// that read's error kept in the refusal's chain: its caller tells a read that ran out of its
// request's time from a refusal of the path.
func TestCheckFileKeepsWhyAPathDidNotRead(t *testing.T) {
	t.Parallel()
	ran := errors.New("the read ran out of time")
	ctx := "/home/devopsy-shop/shop/prod/code"
	for path, svc := range map[string]string{
		ctx + "/conf":       safe(`,"volumes":[{"type":"bind","source":"` + ctx + `/conf","target":"/c","read_only":true}]`),
		ctx:                 safe(`,"build":{"context":"` + ctx + `"}`),
		ctx + "/Dockerfile": safe(`,"build":{"context":"` + ctx + `"}`),
	} {
		file := parse(t, `{"name":"shop-prod","services":{"web":`+svc+`}}`)
		errs := CheckFile(file, testPolicy, "build", &fakePaths{fails: map[string]error{path: ran}})
		var r *Refusal
		if len(errs) != 1 || !errors.As(errs[0], &r) || !errors.Is(errs[0], ran) {
			t.Errorf("%s not read: %v", path, errs)
		}
	}
}

// A build takes no labels of its own, as checkLabels reads a service's only: a build's go
// on the image and from there on every container of it, as an image's LABEL does (`docker
// inspect` shows them in .Config.Labels), which is what imports read for a role and what a
// proxy reads for its routes, and the vet (carriesLabel) sees neither. A Dockerfile's LABEL
// needs a check at the daemon's side, which this test does not ask.
func TestCheckFileBuildLabels(t *testing.T) {
	t.Parallel()
	file := parse(t, `{"name":"shop-prod","services":{"web":`+safe(`,"build":{"context":"/home/devopsy-shop/shop/prod/code","labels":{"devopsy.role":"proxy"}}`)+`}}`)
	if errs := CheckFile(file, testPolicy, "build", &fakePaths{}); len(errs) == 0 {
		t.Error("a role claimed through a build's labels")
	}
}

// Compose's pull verb writes no hold of another project's, as the door's own pull and a
// claim do not (Claimable): that project runs its hold by name, so whoever serves the tag
// would choose what its next start, rollback or restart runs.
func TestCheckFileRefusesAPullOverAnotherHold(t *testing.T) {
	t.Parallel()
	p := testPolicy
	p.Others = []string{"blog"}
	hold := "registry.example.com/blog/app:devopsy-blog-prod-20240101000000"
	if _, err := Decide([]string{"pull", "-q", hold}, p, testDaemon, &fakeHost{}, testKnown); err == nil {
		t.Fatal("the control: the door's own pull takes another's hold")
	}
	file := parse(t, `{"name":"shop-prod","services":{"web":{"image":"`+hold+`","user":"10001:10001","security_opt":["no-new-privileges"]}}}`)
	if errs := CheckFile(file, p, "pull", &fakePaths{}); len(errs) == 0 {
		t.Errorf("compose's pull of another project's hold %s is taken", hold)
	}
	// A build's name is the door's to write, never a pull's: another project's is refused,
	// this project's own left out of the pull (PlanPull); a registry's name is anyone's to
	// pull, a project's name at its start included (no build is named so).
	p.Others = []string{"mongo"}
	for image, want := range map[string]string{"devopsy.internal/blog-prod/web": "refused", "devopsy.internal/blog-prod/web:1": "refused", "devopsy.internal/shop-prod/web": "skipped", "mongo-express:1": "pulled"} {
		file := parse(t, `{"name":"shop-prod","services":{"web":{"image":"`+image+`","user":"10001:10001","security_opt":["no-new-privileges"]}}}`)
		errs := CheckFile(file, p, "pull", &fakePaths{})
		got := "pulled"
		if len(errs) > 0 {
			got = "refused"
		} else if pull, err := PlanPull(file, []string{"web"}, []string{"pull"}, p); err != nil || len(pull.Images) == 0 {
			got = "skipped"
		}
		if got != want {
			t.Errorf("a pull of %s: %s, want %s (%v)", image, got, want, errs)
		}
	}
}

// One rule says what of the door's mnts a path is, for a mount's kind, a bind's source, and
// what a copy wrote to give back: this project's mnt, or one of its entries, a Word; never
// deeper, another project's, or a name a Word is not.
func TestMntPath(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]string{
		"/space/mnt/shop-prod":                "shop-prod ",
		"/space/mnt/shop-prod/db":             "shop-prod db",
		"/space/mnt/shop-eu-prod/app.ini":     "shop-eu-prod app.ini",
		"/space/mnt/shop-prod/db/sub":         "",
		"/space/mnt/blog-prod/db":             "",
		"/space/mnt/shop-prod/-x":             "",
		"/space/mnt/shop-prod/..":             "",
		"/space/mnt":                          "",
		"/space/clones/shop/abc/1/mnt/db":     "",
		"/home/devopsy-shop/shop/prod/mnt/db": "",
	} {
		got := ""
		if name, entry, ok := testPolicy.MntPath(path); ok {
			got = name + " " + entry
		}
		if got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
}

// A release in build mode runs each of its builds by its bookmark, which devopsy's own
// compose file names (images.ComposeFile, <build's name>:devopsy-<compose name>-<id>), so
// every render of a live release carries one per built service. A compose pull there (a
// run step's `devopsy pull <service>`, a restart command's, an operator's by hand) is about
// the services that pull: the built one is skipped (its build: kept for that), and the
// project's own bookmark is no name a pull writes.
func TestCheckFilePullInAReleaseRunningByBookmarks(t *testing.T) {
	t.Parallel()
	bookmark := "devopsy.internal/shop-prod/web:devopsy-shop-prod-20260101000000"
	if !testPolicy.OwnRef(bookmark) {
		t.Fatalf("the control: %s is no name of this project's own", bookmark)
	}
	file := parse(t, `{"name":"shop-prod","services":{`+
		`"web":{"image":"`+bookmark+`","build":{"context":"/home/devopsy-shop/shop/prod/releases/20260101000000/code"},"user":"10001:10001","security_opt":["no-new-privileges"]},`+
		`"proxy":`+safe(``)+`}}`)
	if errs := CheckFile(file, testPolicy, "pull", &fakePaths{}); len(errs) != 0 {
		t.Errorf("a pull in a release whose build runs by its bookmark: %v", errs)
	}
}

// What a build writes for a service is what the next start of it reads: for the deploy
// user's project compose tags the image: of the rendered file, the release's bookmark
// (images.ComposeFile), and the `up` after it runs that build.
func TestCheckFileBuildLandsWhereAStartReads(t *testing.T) {
	t.Parallel()
	bookmark := "devopsy.internal/shop-prod/web:devopsy-shop-prod-20260101000000"
	image := func(verb string) string {
		file := parse(t, `{"name":"shop-prod","services":{"web":{"image":"`+bookmark+`",`+
			`"build":{"context":"/home/devopsy-shop/shop/prod/releases/20260101000000/code"},"user":"10001:10001","security_opt":["no-new-privileges"]}}}`)
		if errs := CheckFile(file, testPolicy, verb, &fakePaths{}); len(errs) != 0 {
			t.Fatalf("%s: %v", verb, errs)
		}
		got, _ := file["services"].(map[string]any)["web"].(map[string]any)["image"].(string)
		return got
	}
	if built, started := image("build"), image("up"); built != started {
		t.Errorf("a build lands on %s, and the start after it runs %s", built, started)
	}
}

// A release's file passes the door's check before its fetch as it does after: the server's judge
// of what its up would start runs before the fetch, on a render with no devopsy-compose.yaml (a
// build with no image:, a pull by its name), and the up after the switch runs on its bookmarks.
// Its labels, which the vets judge, are the same either way.
func TestCheckFilePassesBeforeAFetchAsAfter(t *testing.T) {
	t.Parallel()
	code := "/home/devopsy-shop/shop/prod/releases/20260101000000/code"
	labels := `"labels":{"vetted.http.routers.shop-prod_web.rule":"Host(\u0060shop.example.com\u0060)"}`
	for name, f := range map[string]string{
		"before": `{"name":"shop-prod","services":{"web":{"build":{"context":"` + code + `"},"user":"10001:10001","security_opt":["no-new-privileges"],` + labels + `},` +
			`"db":` + safe("") + `}}`,
		"after": `{"name":"shop-prod","services":{"web":{"image":"devopsy.internal/shop-prod/web:devopsy-shop-prod-20260101000000","build":{"context":"` + code + `"},"user":"10001:10001","security_opt":["no-new-privileges"],` + labels + `},` +
			`"db":{"image":"busybox:devopsy-shop-prod-20260101000000","user":"10001:10001","security_opt":["no-new-privileges"]}}}`,
	} {
		file := parse(t, f)
		if errs := CheckFile(file, testPolicy, "up", &fakePaths{}); len(errs) != 0 {
			t.Errorf("%s the fetch: %v", name, errs)
		}
		web := file["services"].(map[string]any)["web"].(map[string]any)
		if got := web["labels"].(map[string]any)["vetted.http.routers.shop-prod_web.rule"]; got != "Host(`shop.example.com`)" || web["build"] != nil {
			t.Errorf("%s the fetch: web is %v", name, web)
		}
	}
}

// A service with no build: whose image: is the name a service's build has (a sharer: migrate
// on web's shop-web, or on shop-prod-web, compose's name for a build with no image:) runs that
// build, by the door's name for it, for every verb but a pull: the name it wrote is a
// registry's, which no one but compose's build ever meant. One devopsy's own file names (a pin,
// a bookmark) stays as it is, and one whose image two services build is refused: each is an
// image of its own here, so its name says neither.
func TestCheckFileRunsASharerOnItsBuildersBuild(t *testing.T) {
	t.Parallel()
	const ctx = `"build":{"context":"/home/devopsy-shop/shop/prod/releases/20260101000000/code"},"user":"10001:10001","security_opt":["no-new-privileges"]`
	builder := func(name, image string) string {
		if image != "" {
			image = `"image":"` + image + `",`
		}
		return `"` + name + `":{` + image + ctx + `}`
	}
	migrate := func(image string) string {
		return `"migrate":{"image":"` + image + `","user":"10001:10001","security_opt":["no-new-privileges"]}`
	}
	check := func(verb string, services ...string) (string, []error) {
		file := parse(t, `{"name":"shop-prod","services":{`+strings.Join(services, ",")+`}}`)
		errs := CheckFile(file, testPolicy, verb, &fakePaths{})
		got, _ := file["services"].(map[string]any)["migrate"].(map[string]any)["image"].(string)
		return got, errs
	}
	const build = "devopsy.internal/shop-prod/web"
	for _, c := range []struct{ verb, web, image string }{
		{"up", "shop-web", "shop-web"},
		{"build", "shop-web", "shop-web"},
		{"run", "shop-web", "shop-web:latest"},
		{"up", "", "shop-prod-web"},
	} {
		if got, errs := check(c.verb, builder("web", c.web), migrate(c.image)); len(errs) != 0 || got != build {
			t.Errorf("%s, web on %q, migrate on %q: migrate runs %q (%v), want %s", c.verb, c.web, c.image, got, errs, build)
		}
	}
	pin := "shop-web@sha256:" + strings.Repeat("a", 64)
	bookmark := build + ":devopsy-shop-prod-20260101000000"
	for _, c := range []struct{ verb, image string }{{"pull", "shop-web"}, {"up", pin}, {"up", bookmark}, {"up", "other-web"}} {
		if got, errs := check(c.verb, builder("web", "shop-web"), migrate(c.image)); len(errs) != 0 || got != c.image {
			t.Errorf("the control: %s, migrate on %s: runs %q (%v)", c.verb, c.image, got, errs)
		}
	}
	// Devopsy's own file names web and migrate on one image (a release's bookmark, a pin):
	// migrate keeps it (named), never moved onto devopsy's name for the build, which holds the
	// environment's newest build, not the release's.
	for _, image := range []string{pin, bookmark} {
		if got, errs := check("up", builder("web", image), migrate(image)); len(errs) != 0 || got != image {
			t.Errorf("web and migrate both on %s from devopsy's own file: migrate runs %q (%v)", image, got, errs)
		}
	}
	if _, errs := check("up", builder("web", "shop-web"), builder("worker", "shop-web"), migrate("shop-web")); len(errs) != 1 ||
		!strings.Contains(errs[0].Error(), "migrate: its image shop-web is built by both web and worker") {
		t.Errorf("a sharer of two builds: %v", errs)
	}
	if _, errs := check("pull", builder("web", "shop-web"), builder("worker", "shop-web"), migrate("shop-web")); len(errs) != 0 {
		t.Errorf("a pull of a sharer of two builds: %v", errs)
	}
}

// A hostname on a shared network is one of the project's names (OwnName), as its service's is:
// Docker (Engine 25 on) answers for a container's hostname on each of its networks, so one of
// another's (traefik, another project's service) would draw visitors' requests meant for it.
func TestCheckFileRefusesAnothersHostnameOnASharedNetwork(t *testing.T) {
	t.Parallel()
	shared := `"networks":{"default":{"name":"shop-prod_default"},"tunnel":{"name":"traefik","external":true}}`
	for _, extra := range []string{`,"hostname":"traefik"`, `,"hostname":"other-web"`, `,"hostname":"other-web","domainname":"example.com"`, `,"hostname":"shop-EU-web"`, `,"hostname":7`} {
		file := parse(t, `{"name":"shop-prod",`+shared+`,"services":{"shop-web":`+safe(extra+`,"networks":{"tunnel":null}`)+`}}`)
		if errs := CheckFile(file, testPolicy, "up", &fakePaths{}); len(errs) == 0 {
			t.Errorf("%s on a shared network: not refused", extra)
		}
	}
	// On its own networks a hostname answers to nobody else, and one of its own names is its own.
	for _, s := range []string{
		`"services":{"web":` + safe(`,"hostname":"db","networks":{"default":null}`) + `}`,
		`"services":{"shop-web":` + safe(`,"hostname":"shop-web","networks":{"tunnel":null}`) + `}`,
	} {
		file := parse(t, `{"name":"shop-prod",`+shared+`,`+s+`}`)
		if errs := CheckFile(file, testPolicy, "up", &fakePaths{}); len(errs) != 0 {
			t.Errorf("%s: refused: %v", s, errs)
		}
	}
}

// Every bind the door passes holds create_host_path false, whatever the file said: the door
// makes what it binds before compose runs, so a source gone since (a sealed copy pruned as
// another environment chose it) fails the start, never binds an empty directory Docker made.
func TestCheckFileBindsNoSourceDockerMakes(t *testing.T) {
	t.Parallel()
	for _, bind := range []string{``, `,"bind":{"create_host_path":true}`} {
		file := parse(t, `{"name":"shop-prod","services":{"web":`+safe(`,"volumes":[{"type":"bind","source":"/space/mnt/shop-prod/data","target":"/d"`+bind+`}]`)+`}}`)
		if errs := CheckFile(file, testPolicy, "up", &fakePaths{}); len(errs) != 0 {
			t.Fatal(errs)
		}
		v := list(file["services"].(map[string]any)["web"].(map[string]any)["volumes"])[0].(map[string]any)
		if opts, _ := v["bind"].(map[string]any); opts["create_host_path"] != false {
			t.Errorf("%q: the bind passes as %v", bind, v)
		}
	}
}

// A bind is an entry itself, never a directory inside one (`./mnt/data/sub`): the project
// user writes inside an entry, so such a path has a part it can change.
func TestCheckFileRefusesABindInsideAnEntry(t *testing.T) {
	t.Parallel()
	file := parse(t, `{"name":"shop-prod","services":{"web":`+safe(`,"volumes":[{"type":"bind","source":"/space/mnt/shop-prod/data/sub","target":"/d"}]`)+`}}`)
	if errs := CheckFile(file, testPolicy, "up", &fakePaths{}); !anyHolds(errs, "a host path") {
		t.Errorf("a bind of a directory inside an entry: %v", errs)
	}
}

// In image mode a registry serves the builds, and the listing names no sharer (images.ParseComposeConfig
// without doorBuilds), so neither does the render: a service on a build's image keeps the
// name it wrote, which the record claimed, and two builds of one name are no refusal there.
func TestCheckFileLeavesAnImageModeSharerAsItsListingDoes(t *testing.T) {
	t.Parallel()
	const config = `{"name":"shop-prod","services":{
		"tool":{"image":"registry.example.com/shop/tool:1","profiles":["tools"],"build":{"context":"/home/devopsy-shop/shop/prod/releases/20260101000000/code"},"user":"10001:10001","security_opt":["no-new-privileges"]},
		"migrate":{"image":"registry.example.com/shop/tool:1","profiles":["tools"],"user":"10001:10001","security_opt":["no-new-privileges"]}}}`
	svcs, err := images.ParseComposeConfig([]byte(config), false)
	if err != nil {
		t.Fatal(err)
	}
	listed := ""
	for _, s := range svcs {
		if s.Name == "migrate" {
			listed = s.Ref
		}
	}
	imageMode := testPolicy
	imageMode.ImageMode = func() (bool, error) { return true, nil }
	file := parse(t, config)
	if errs := CheckFile(file, imageMode, "run", &fakePaths{}); len(errs) != 0 {
		t.Fatal(errs)
	}
	if got, _ := file["services"].(map[string]any)["migrate"].(map[string]any)["image"].(string); got != listed {
		t.Errorf("in image mode a start runs migrate on %q, and its release listed and claimed %q", got, listed)
	}
	twice := parse(t, `{"name":"shop-prod","services":{
		"web":{"image":"registry.example.com/shop/web:1","build":{"context":"/home/devopsy-shop/shop/prod/releases/20260101000000/code"},"user":"10001:10001","security_opt":["no-new-privileges"]},
		"worker":{"image":"registry.example.com/shop/web:1","build":{"context":"/home/devopsy-shop/shop/prod/releases/20260101000000/code"},"user":"10001:10001","security_opt":["no-new-privileges"]},
		"migrate":{"image":"registry.example.com/shop/web:1","user":"10001:10001","security_opt":["no-new-privileges"]}}}`)
	if errs := CheckFile(twice, imageMode, "logs", &fakePaths{}); len(errs) != 0 {
		t.Errorf("in image mode, a sharer of two builds: %v", errs)
	}
}

// A release's mode that did not read (Policy.ImageMode's error, a read the request's time ended
// among them) refuses, that error in the refusal's chain, never guessed: build mode would run a
// build's name where the release runs its registry's image, and drop a sharer's claim. Asked
// only of a file with a build devopsy's own file does not name or a sharer, as before.
func TestCheckFileRefusesAModeThatDidNotRead(t *testing.T) {
	t.Parallel()
	unread := errors.New("the record did not read")
	p := testPolicy
	p.ImageMode = func() (bool, error) { return false, unread }
	const image = "registry.example.com/shop/web:1"
	svc := func(keys string) string {
		return `{` + keys + `"user":"10001:10001","security_opt":["no-new-privileges"]}`
	}
	build := `"build":{"context":"/home/devopsy-shop/shop/prod/releases/20260101000000/code"},`
	for name, config := range map[string]string{
		"a build":   `{"name":"shop-prod","services":{"web":` + svc(`"image":"`+image+`",`+build) + `}}`,
		"a sharer":  `{"name":"shop-prod","services":{"web":` + svc(`"image":"`+image+`",`+build) + `,"worker":` + svc(`"image":"`+image+`",`) + `}}`,
		"no build":  `{"name":"shop-prod","services":{"web":` + svc(`"image":"`+image+`",`) + `}}`,
		"its build": `{"name":"shop-prod","services":{"web":` + svc(build) + `}}`,
	} {
		file := parse(t, config)
		errs := CheckFile(file, p, "up", &fakePaths{})
		asked := name == "a build" || name == "a sharer"
		var r *Refusal
		if asked && (len(errs) == 0 || !errors.As(errs[0], &r) || !errors.Is(errs[0], unread)) || !asked && len(errs) != 0 {
			t.Errorf("%s: %v", name, errs)
		}
		if got, _ := file["services"].(map[string]any)["web"].(map[string]any)["image"].(string); asked && got != image {
			t.Errorf("%s: web runs %q, a mode guessed", name, got)
		}
	}
	file := parse(t, `{"name":"shop-prod","services":{"web":`+svc(`"image":"`+image+`",`+build)+`,"worker":`+svc(`"image":"`+image+`",`)+`}}`)
	if _, err := PlanPull(file, []string{"web", "worker"}, []string{"pull"}, p); !errors.Is(err, unread) {
		t.Errorf("a pull of a sharer, its mode not read: %v", err)
	}
}

// In image mode a registry serves a project's builds: a service with build: runs the image:
// it names, claimed as any registry's is, so one devopsy's own file does not pin (a build
// only under a profile, which no release pulls) keeps that name for a start; a build by hand
// still lands on devopsy's name for it, never a registry's.
func TestCheckFileKeepsAnImageModeBuildsRegistryName(t *testing.T) {
	t.Parallel()
	const tool = "registry.example.com/shop/tool:1"
	imageMode := testPolicy
	imageMode.ImageMode = func() (bool, error) { return true, nil }
	for verb, want := range map[string]string{"run": tool, "up": tool, "build": "devopsy.internal/shop-prod/tool"} {
		file := parse(t, `{"name":"shop-prod","services":{"tool":{"image":"`+tool+`","profiles":["tools"],"build":{"context":"/home/devopsy-shop/shop/prod/releases/20260101000000/code"},"user":"10001:10001","security_opt":["no-new-privileges"]}}}`)
		if errs := CheckFile(file, imageMode, verb, &fakePaths{}); len(errs) != 0 {
			t.Fatalf("%s: %v", verb, errs)
		}
		if got, _ := file["services"].(map[string]any)["tool"].(map[string]any)["image"].(string); got != want {
			t.Errorf("image mode, %s: tool runs %q, want %q", verb, got, want)
		}
	}
}

// A request's directory is an environment's by its path's first part, or first two, whose
// compose name is the file's (EnvOfDir), and a line names it in the log's directory form
// (EnvPath), its project's level for an owner of no environment.
func TestEnvOfDir(t *testing.T) {
	t.Parallel()
	tree := "/home/devopsy-shop/shop"
	for _, c := range []struct{ real, name, want string }{
		{tree + "/prod/releases/1/code", "shop-prod", "shop/prod"},
		{tree + "/eu/prod/releases/1", "shop-eu-prod", "shop/eu/prod"},
		{tree + "/prod", "shop-eu-prod", ""},
		{tree + "/eu/prod", "shop-prod", ""},
		{"/home/devopsy-shop/shopx/prod", "shop-prod", ""},
	} {
		o, ok := EnvOfDir("shop", tree, c.real, c.name)
		if got := map[bool]string{true: EnvPath(o)}[ok]; got != c.want {
			t.Errorf("%s as %s: %q, want %q", c.real, c.name, got, c.want)
		}
	}
	if got := EnvPath(uids.Owner{Project: "shop"}); got != "shop/" {
		t.Errorf("a project's owner: %q", got)
	}
}
