package door

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// relayDaemon answers an inspect by a container's name or full id with its full id.
type relayDaemon map[string]struct {
	id     string
	labels map[string]string
}

func (d relayDaemon) Inspect(target string) (string, map[string]string, error) {
	for name, c := range d {
		if target == name || target == c.id {
			return c.id, c.labels, nil
		}
	}
	return "", nil, errors.New("no such container")
}

func (relayDaemon) Containers() ([]string, error)          { return nil, nil }
func (relayDaemon) Image(string) (string, []string, error) { return "", nil, errors.New("none") }

// A forward's relay is taken only as devopsy writes it, and the door runs its own line: the
// target by the full id it read, a container it made for this user with compose's service
// label under the compose name the relay is labelled with; the uid that environment's claim
// gives; devopsy's binary as the door knows it, read-only; and its own label. Refused: a
// container of another environment, one the door did not make, a util container (no service
// label), two different containers, a hardening word missing, a caller's mount, the host's
// network or another container's, root or another uid, another command, a beat of 0 or past
// its bound, a third argument, another's name.
func TestDoorRelay(t *testing.T) {
	t.Parallel()
	const full = "4f1c9e0a7b2d4f1c9e0a7b2d4f1c9e0a7b2d4f1c9e0a7b2d4f1c9e0a7b2d4f1c"
	service := map[string]string{DoorLabel: "devopsy-shop", projectLabel: "shop-prod", serviceLabel: "web"}
	d := relayDaemon{
		"shop-prod-web-1": {full, service},
		"blog-prod-web-1": {"b" + full[1:], map[string]string{DoorLabel: "devopsy-blog", projectLabel: "blog-prod", serviceLabel: "web"}},
		// The deploy user's, under this project's names.
		"shop-prod-db-1": {"c" + full[1:], map[string]string{projectLabel: "shop-prod", serviceLabel: "db"}},
		// A util container the door made: no compose service.
		"devopsy-sync-shop-prod-1": {"d" + full[1:], map[string]string{DoorLabel: "devopsy-shop", envLabel: "shop-prod", taskLabel: "sync-1"}},
		"shop-dev-web-1":           {"e" + full[1:], map[string]string{DoorLabel: "devopsy-shop", projectLabel: "shop-dev", serviceLabel: "web"}},
	}
	p := Policy{Project: "shop", User: "devopsy-shop", EnvUID: func(name string) (uint32, bool) {
		return map[string]uint32{"shop-prod": 2000000123, "shop-dev": 2000000456}[name], strings.HasPrefix(name, "shop-")
	}}
	known := Known{Image: "devopsy.internal/util:5", Devopsy: "/home/devopsy/.local/bin/devopsy"}
	relay := Relay{Target: "shop-prod-web-1", UID: 2000000123, Devopsy: known.Devopsy, Env: "shop-prod", Name: "devopsy-forward-shop-prod-42", Port: 8080, Beat: 5, Image: known.Image}
	a, err := Decide(relay.Run(), p, d, nil, known)
	if err != nil {
		t.Fatalf("devopsy's own relay: %v", err)
	}
	want := relay
	want.Target = full
	line := want.Run()
	line = slices.Insert(line, slices.Index(line, known.Image), "--label", DoorLabel+"=devopsy-shop")
	if !slices.Equal(a.Docker, line) {
		t.Errorf("the door's line:\n%q\nwant\n%q", a.Docker, line)
	}

	edit := func(f func(r *Relay)) []string {
		r := relay
		f(&r)
		return r.Run()
	}
	swap := func(from, to string) []string {
		args := relay.Run()
		i := slices.Index(args, from)
		if i < 0 {
			t.Fatalf("no %q in %q", from, args)
		}
		args[i] = to
		return args
	}
	without := func(words ...string) []string {
		args := relay.Run()
		i := slices.Index(args, words[0])
		return slices.Delete(args, i, i+len(words))
	}
	for name, args := range map[string][]string{
		"another environment's container": edit(func(r *Relay) { r.Target, r.Env = "blog-prod-web-1", "blog-prod" }),
		"another environment's label":     edit(func(r *Relay) { r.Env = "shop-dev" }),
		"one the door did not make":       edit(func(r *Relay) { r.Target = "shop-prod-db-1" }),
		"a util container":                edit(func(r *Relay) { r.Target = "devopsy-sync-shop-prod-1" }),
		"no container":                    edit(func(r *Relay) { r.Target = "gone" }),
		"two containers":                  swap("container:shop-prod-web-1", "container:shop-dev-web-1"),
		"the host's network":              swap("container:shop-prod-web-1", "host"),
		"no --read-only":                  without("--read-only"),
		"capabilities":                    without("--cap-drop", "ALL"),
		"privileges":                      without("--security-opt", "no-new-privileges"),
		"a pull":                          without("--pull", "never"),
		"a caller's binary":               edit(func(r *Relay) { r.Devopsy = "/home/devopsy-shop/devopsy" }),
		"a mount written":                 swap("type=bind,source="+known.Devopsy+",target=/devopsy,readonly", "type=bind,source="+known.Devopsy+",target=/devopsy"),
		"root":                            edit(func(r *Relay) { r.UID = 0 }),
		"another uid":                     edit(func(r *Relay) { r.UID = 2000000456 }),
		"another command":                 swap(RelayBinary, "/bin/sh"),
		"a beat of 0":                     edit(func(r *Relay) { r.Beat = 0 }),
		"a beat past its bound":           edit(func(r *Relay) { r.Beat = RelayMaxBeat + 1 }),
		"port 0":                          edit(func(r *Relay) { r.Port = 0 }),
		"a third argument":                append(relay.Run(), "x"),
		"a watched target's words":        edit(func(r *Relay) { r.TargetPID, r.TargetStart = 7, "98765" }),
		"another's name":                  edit(func(r *Relay) { r.Name = "devopsy-forward-blog-prod-42" }),
		"another image":                   edit(func(r *Relay) { r.Image = "busybox" }),
	} {
		if a, err := Decide(args, p, d, nil, known); err == nil {
			t.Errorf("%s: taken as %q", name, a.Docker)
		}
	}
	// Outside the relay's form, its words are no util container's either.
	for _, extra := range [][]string{{"--pid", "container:shop-prod-web-1"}, {"--network", "container:shop-prod-web-1"}, {"--user", "2000000123:2000000123"}} {
		args := append(append([]string{"run", "--rm"}, extra...), known.Image, "du", "-sk", "/m")
		if _, err := Decide(args, p, d, nil, known); err == nil {
			t.Errorf("a util container with %q taken", extra)
		}
	}
}
