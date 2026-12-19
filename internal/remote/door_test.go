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
	write(entry, "project: blog\njoinable: [tunnel]\nshutdown-priority: 100\n")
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
	if u.ShutdownPriority == nil || *u.ShutdownPriority != 100 {
		t.Errorf("the entry's shutdown priority: %v, want 100", u.ShutdownPriority)
	}
	if u, err := DoorSettingsOf("devopsy-shop"); err != nil || !slices.Contains(u.Others, "blog") || u.ShutdownPriority != nil {
		t.Errorf("config.yaml's user, beside the entry's, with no priority given: %+v %v", u, err)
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
	// An entry is read written out, as the config is: a key a merge brings is the entry's.
	write(filepath.Join("door", "users", "devopsy-shop.yaml"), "<<: {shell: /bin/bash}\nproject: shop\n")
	if _, err := ServerDoor(); err == nil || !strings.Contains(err.Error(), `unknown key "shell"`) {
		t.Errorf("an entry with a key nobody knows, brought by a merge: %v", err)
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
	// A door: that does not read is the door's alone: its error is ServerDoor's, by its code
	// (DoorUnread), and the deploy user's other reads of the config (its release settings, its
	// aliases) go on, so the sessions it opens to fix it (--shell-host, --server-info) still run.
	write(ConfigFile, "releases:\n  keep: 4\naliases:\n  shop: {project: shop, to: \"vm1:prod\"}\ndoor:\n  space: /space\n  vets:\n    - {prefix: traefik., command: /bin/true}\n")
	var unread *DoorUnread
	if _, err := ServerDoor(); !errors.As(err, &unread) {
		t.Errorf("a door: that does not read, not the door's error: %v", err)
	}
	if r, err := ReleaseSettings(); err != nil || r.Keep != 4 {
		t.Errorf("the release settings beside a door: that does not read: %+v %v", r, err)
	}
	if c, err := LoadConfig(""); err != nil || c.Aliases["shop"].Project != "shop" {
		t.Errorf("the aliases beside a door: that does not read: %v", err)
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

// A project user's shutdown-priority fits the 32 bits a label's does (shutdown.ParsePriority):
// one beyond could never match its label, refused for good at every release.
func TestDoorUserShutdownPriorityFits(t *testing.T) {
	t.Parallel()
	for value, ok := range map[string]bool{"2147483647": true, "-2147483648": true, "2147483648": false, "-9000000000": false} {
		var n yaml.Node
		if err := yaml.Unmarshal([]byte("project: shop\nshutdown-priority: "+value+"\n"), &n); err != nil {
			t.Fatal(err)
		}
		if _, err := decodeDoorUser("devopsy-shop", *n.Content[0]); (err == nil) != ok {
			t.Errorf("%s: %v", value, err)
		}
	}
}

// A project user's activity-lines is a whole number of lines, 1 or more: none would write
// nothing of what the door does for it.
func TestDoorUserActivityLinesArePositive(t *testing.T) {
	t.Parallel()
	for value, ok := range map[string]bool{"400": true, "1": true, "0": false, "-5": false, "1.5": false, "many": false} {
		var n yaml.Node
		if err := yaml.Unmarshal([]byte("project: shop\nactivity-lines: "+value+"\n"), &n); err != nil {
			t.Fatal(err)
		}
		if _, err := decodeDoorUser("devopsy-shop", *n.Content[0]); (err == nil) != ok {
			t.Errorf("%s: %v", value, err)
		}
	}
}

// door: labels: lists the labels the admin lets through with no vet, and each of door: vets:
// the label its program judges and its command (checkDoorLabels): no vet with no label or no
// command, said before its label's own mistakes, a key it does not know said before both (a
// renamed prefix: is no vet with no label), and whatever door.CheckLabels refuses of the
// entries, both lists as they read.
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
		"vets:\n  - {label: '', command: /bin/true}\n":                                  "vets: a vet with no label",
		"vets:\n  - {command: /bin/true}\n":                                             "vets: a vet with no label",
		"vets:\n  - {label: a.*, command: /a}\n  - {label: '', command: /b}\n":          "vets: a vet with no label",
		"vets:\n  - {label: a.*}\n":                                                     "vets: the vet of a.* has no command",
		"vets:\n  - {prefix: traefik., command: /a}\n":                                  `vets: unknown key "prefix" (label, command)`,
		"labels: [Traefik.http.*]\nvets:\n  - {label: traefik.*, command: /bin/true}\n": "labels: Traefik.http.* overlaps the vet of traefik.*",
		"vets:\n  - {label: traefik., command: /a}\n":                                   "vets: traefik.: a namespace ends in *",
		"labels: org.opencontainers.*\n":                                                "cannot unmarshal",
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
