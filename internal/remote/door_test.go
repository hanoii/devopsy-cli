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
	write(ConfigFile, "door:\n  space: /space\n  labels: [org.opencontainers.]\n  users:\n    devopsy-shop: {project: shop}\n")
	u, err := DoorSettingsOf("devopsy-blog")
	if err != nil {
		t.Fatal(err)
	}
	if u.Project != "blog" || u.Space != "/space" || !slices.Equal(u.Joinable, []string{"tunnel"}) || !slices.Contains(u.Others, "shop") || !slices.Equal(u.Labels, []string{"org.opencontainers."}) {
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
	// A door: with no space: reads, for the deploy user's own reads of its config, and gives
	// the door no settings: no request is answered without its space.
	write(ConfigFile, "door:\n  users:\n    devopsy-shop: {project: shop}\n")
	if _, err := ServerDoor(); err != nil {
		t.Errorf("a door: with no space: does not read: %v", err)
	}
	if _, err := DoorSettingsOf("devopsy-shop"); err == nil || errors.Is(err, ErrNotADoorUser) || !strings.Contains(err.Error(), "no space:") {
		t.Errorf("a door: with no space: %v", err)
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

// door: labels: lists the prefixes of labels the admin lets through with no vet, and door:
// vets: the prefixes its programs judge, each a prefix that reads one way only
// (checkDoorPrefixes): none empty or missing, which would cover every label (a vet with none
// turned the door's default for labels under no prefix off), none of a vet's covering or
// covered by another vet's or a labels: prefix, and none covering or covered by devopsy's or
// compose's, in any case, as the door matches them.
func TestDoorPrefixesRead(t *testing.T) {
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
	d, err := decode("labels: [org.opencontainers., maintainer]\nvets:\n  - {prefix: traefik., command: /bin/true}\n")
	if err != nil || !slices.Equal(d.Labels, []string{"org.opencontainers.", "maintainer"}) {
		t.Errorf("labels: %+v %v", d, err)
	}
	for conf, want := range map[string]string{
		"labels: ['']\n": "labels: an empty prefix",
		"labels: [Traefik.http.]\nvets:\n  - {prefix: traefik., command: /bin/true}\n": "labels: Traefik.http. overlaps the vet prefix traefik.",
		"labels: [tr]\nvets:\n  - {prefix: traefik., command: /bin/true}\n":            "labels: tr overlaps the vet prefix traefik.",
		"labels: [devopsy.x]\n":                         "labels: devopsy.x overlaps devopsy.",
		"labels: [com.docker.]\n":                       "labels: com.docker. overlaps com.docker.compose.",
		"labels: [a., a.b.]\n":                          "",
		"vets:\n  - {prefix: '', command: /bin/true}\n": "vets: a vet with no prefix",
		"vets:\n  - {command: /bin/true}\n":             "vets: a vet with no prefix",
		"vets:\n  - {prefix: traefik., command: /a}\n  - {prefix: Traefik.http., command: /b}\n": "vets: traefik. overlaps the vet prefix Traefik.http.",
		"vets:\n  - {prefix: devopsy.x., command: /a}\n":                                         "vets: devopsy.x. overlaps devopsy.",
		"vets:\n  - {prefix: a., command: /a}\n  - {prefix: '', command: /b}\n":                  "vets: a vet with no prefix",
		"vets:\n  - {prefix: a.}\n":                                                              "vets: the vet of a. has no command",
		"vets:\n  - {prefix: org., command: /a}\n":                                               "vets: org. overlaps org.opencontainers., image metadata",
		"vets:\n  - {prefix: maintainer, command: /a}\n":                                         "vets: maintainer overlaps maintainer, image metadata",
		"labels: org.opencontainers.\n":                                                          "cannot unmarshal",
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
