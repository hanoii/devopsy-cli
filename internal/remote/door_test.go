package remote

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/testfile"
	"go.yaml.in/yaml/v3"
)

// A project user's entry is a file of its own beside the config, which devopsy writes and
// devopsy-server's rewrite of config.yaml leaves alone; door: users: in config.yaml still
// counts, and a user in both is refused, as is an entry on a server with no door.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv).
func TestServerDoorReadsUserEntries(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DEVOPSY_HOME", home)
	write := func(name, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(home, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := testfile.Write(filepath.Join(home, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	entry := filepath.Join("door", "users", "devopsy-blog.yaml")
	write(entry, "project: blog\njoinable: [tunnel]\n")
	if _, err := ServerDoor(); err == nil || !strings.Contains(err.Error(), "no door:") {
		t.Errorf("an entry with no door: %v", err)
	}
	write(ConfigFile, "door:\n  space: /space\n  labels: [org.opencontainers.*]\n  users:\n    devopsy-shop: {project: shop}\n")
	u, err := DoorSettingsOf("devopsy-blog")
	if err != nil {
		t.Fatal(err)
	}
	if u.Project != "blog" || u.Space != "/space" || !slices.Equal(u.Joinable, []string{"tunnel"}) || !slices.Contains(u.Others, "shop") || !slices.Equal(u.Labels, []string{"org.opencontainers.*"}) {
		t.Errorf("the entry's user: %+v", u)
	}
	if u, err := DoorSettingsOf("devopsy-shop"); err != nil || !slices.Contains(u.Others, "blog") {
		t.Errorf("config.yaml's user, beside the entry's: %+v %v", u, err)
	}
	write(filepath.Join("door", "users", "devopsy-shop.yaml"), "project: shop\n")
	if _, err := ServerDoor(); err == nil || !strings.Contains(err.Error(), "too") {
		t.Errorf("a user in both: %v", err)
	}
	write(filepath.Join("door", "users", "devopsy-shop.yaml"), "project: shop\nshell: /bin/bash\n")
	write(ConfigFile, "door:\n  space: /space\n")
	if _, err := ServerDoor(); err == nil || !strings.Contains(err.Error(), "unknown key") {
		t.Errorf("an entry with a key nobody knows: %v", err)
	}
	// A config that does not read is no user missing (ErrNotADoorUser), which the door says
	// apart, by the admin's code.
	if _, err := DoorSettingsOf("devopsy-shop"); err == nil || errors.Is(err, ErrNotADoorUser) {
		t.Errorf("a config that does not read, taken for a user missing: %v", err)
	}
	if err := os.Remove(filepath.Join(home, "door", "users", "devopsy-shop.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, err := DoorSettingsOf("devopsy-shop"); !errors.Is(err, ErrNotADoorUser) {
		t.Errorf("a user the door does not have: %v", err)
	}
	write(ConfigFile, "projects: {}\n")
	if _, err := DoorSettingsOf("devopsy-blog"); err == nil || errors.Is(err, ErrNotADoorUser) {
		t.Errorf("a config.yaml that does not read: %v", err)
	}
	// A door: with no space: reads, for the deploy user's own reads of its config: only the
	// door has nothing without one, which the door's readiness says (doorServes).
	write(ConfigFile, "door:\n  users:\n    devopsy-shop: {project: shop}\n")
	if _, err := ServerDoor(); err != nil {
		t.Errorf("a door: with no space: does not read: %v", err)
	}
}

// A project user's entry names it for its project (door.UserOf): every name of the user's (its
// keys, its builder, its logins) comes from the project, so an entry named otherwise is refused
// where it is read, never served halfway.
func TestDoorUserIsNamedForItsProject(t *testing.T) {
	t.Parallel()
	var n yaml.Node
	if err := yaml.Unmarshal([]byte("project: shop\n"), &n); err != nil {
		t.Fatal(err)
	}
	if _, err := decodeDoorUser("devopsy-shop", *n.Content[0]); err != nil {
		t.Errorf("the control: %v", err)
	}
	if _, err := decodeDoorUser("alice", *n.Content[0]); err == nil || !strings.Contains(err.Error(), "named for its project, devopsy-shop") {
		t.Errorf("an entry named otherwise: %v", err)
	}
}

// door: labels: lists the labels the admin lets through with no vet, and each of door: vets:
// the label its program judges, each a key or a namespace that reads one way only
// (checkDoorLabels): none that door.CheckLabelEntry refuses, no vet with none, none of a vet's
// overlapping another vet's, a labels: entry or image metadata, and none overlapping devopsy's
// or compose's, in any case, as the door matches them. A vet's namespace beside a key of image
// metadata, which no key under it is, reads (maintainers.*, which maintainer as a prefix once
// refused).
func TestDoorLabelsRead(t *testing.T) {
	t.Parallel()
	decode := func(conf string) (*Door, error) {
		var n yaml.Node
		if !strings.Contains(conf, "space:") {
			conf = "space: /space\n" + conf
		}
		if err := yaml.Unmarshal([]byte(conf), &n); err != nil {
			t.Fatal(err)
		}
		return decodeDoor(*n.Content[0])
	}
	d, err := decode("labels: [org.opencontainers.*, maintainer, name]\nvets:\n  - {label: traefik.*, command: /bin/true}\n")
	if err != nil || !slices.Equal(d.Labels, []string{"org.opencontainers.*", "maintainer", "name"}) || len(d.Vets) != 1 || d.Vets[0].Label != "traefik.*" {
		t.Errorf("labels: %+v %v", d, err)
	}
	for conf, want := range map[string]string{
		"labels: ['']\n":  "labels: an empty label",
		"labels: ['*']\n": "labels: * alone",
		"labels: [a*b]\n": "labels: a*b: a * is only for a namespace",
		"labels: [a.]\n":  "labels: a.: no label ends in a dot; for every label under it, write a.*",
		"labels: [Traefik.http.*]\nvets:\n  - {label: traefik.*, command: /bin/true}\n": "labels: Traefik.http.* overlaps the vet of traefik.*",
		"labels: [tr*]\nvets:\n  - {label: traefik.*, command: /bin/true}\n":            "labels: tr* overlaps the vet of traefik.*",
		"labels: [traefik.enable]\nvets:\n  - {label: traefik.*, command: /bin/true}\n": "labels: traefik.enable overlaps the vet of traefik.*",
		"labels: [traefik]\nvets:\n  - {label: traefik.*, command: /bin/true}\n":        "",
		"labels: [devopsy.x]\n":                        "labels: devopsy.x overlaps devopsy.*",
		"labels: [com.docker.*]\n":                     "labels: com.docker.* overlaps com.docker.compose.*",
		"labels: [a.*, a.b.*, name, io.buildah.*]\n":   "",
		"vets:\n  - {label: '', command: /bin/true}\n": "vets: a vet with no label",
		"vets:\n  - {command: /bin/true}\n":            "vets: a vet with no label",
		"vets:\n  - {label: traefik., command: /a}\n":  "vets: traefik.: no label ends in a dot",
		"vets:\n  - {label: traefik.*, command: /a}\n  - {label: Traefik.http.*, command: /b}\n": "vets: traefik.* overlaps the vet of Traefik.http.*",
		"vets:\n  - {label: autoheal, command: /a}\n  - {label: Autoheal, command: /b}\n":        "vets: autoheal overlaps the vet of Autoheal",
		"vets:\n  - {label: devopsy.x.*, command: /a}\n":                                         "vets: devopsy.x.* overlaps devopsy.*",
		"vets:\n  - {label: a.*, command: /a}\n  - {label: '', command: /b}\n":                   "vets: a vet with no label",
		"vets:\n  - {label: a.*}\n":                             "vets: the vet of a.* has no command",
		"vets:\n  - {label: org.*, command: /a}\n":              "vets: org.* overlaps org.opencontainers.*, image metadata",
		"vets:\n  - {label: Name, command: /a}\n":               "vets: Name overlaps name, image metadata",
		"vets:\n  - {label: io.k8s.description, command: /a}\n": "vets: io.k8s.description overlaps io.k8s.description, image metadata",
		"vets:\n  - {label: maintainers.*, command: /a}\n  - {label: name.*, command: /b}\n  - {label: io.k8s.*x, command: /c}\n": "vets: io.k8s.*x: a * is only",
		"vets:\n  - {label: maintainers.*, command: /a}\n  - {label: name.*, command: /b}\n  - {label: autoheal, command: /c}\n":  "",
		"labels: org.opencontainers.*\n": "cannot unmarshal",
	} {
		_, err := decode(conf)
		if want == "" {
			if err != nil {
				t.Errorf("%q: %v", conf, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", conf, err, want)
		}
	}
}
