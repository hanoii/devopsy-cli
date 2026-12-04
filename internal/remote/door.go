package remote

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/door"
	"go.yaml.in/yaml/v3"
)

// MntReadyFlag is the hidden flag that gets an environment's shared/mnt ready, in
// the deploy user's space for a project user (cmd/devopsy's runMntReady).
const MntReadyFlag = "--mnt-ready"

// FreeUIDsFlag is the hidden flag that frees an environment's uid claim, a --destroy's last
// step (cmd/devopsy's runFreeUIDs), through the door for a project user.
const FreeUIDsFlag = "--free-uids"

// Door is a server's `door:`, the deploy user's: who may ask it what, for a project
// user with no Docker socket. A key in a project's config could grant itself, so
// this is read only from the deploy user's own.
type Door struct {
	// Space is the deploy user's directory for it, on a mount of its own with nosuid
	// and nodev.
	Space string `yaml:"space"`
	// Vets ask programs of the admin's about what a compose file claims.
	Vets []DoorVet `yaml:"vets"`
	// Labels are the labels the admin lets through with no vet, each a key or a namespace
	// (door.MatchesLabel): at a start the door refuses a label no vet's and none of these match
	// (door.UncheckedLabel).
	Labels []string `yaml:"labels"`
	// Users are the project users, by Unix name.
	Users map[string]DoorUser `yaml:"users"`
}

// DoorVet is a role holder's say over labels others set: devopsy matches its label, a key or
// a namespace (door.MatchesLabel), and understands none of it. The program gets the rendered file on stdin and exit 0
// allows; anything else refuses, with what it said.
type DoorVet struct {
	Label   string `yaml:"label"`
	Command string `yaml:"command"`
}

// DoorUser is what one project user may do.
type DoorUser struct {
	// Project is the project it holds.
	Project string `yaml:"project"`
	// Tree is its release root's project directory: by default <home>/<project>.
	Tree string `yaml:"tree"`
	// Joinable are shared networks it may join.
	Joinable []string `yaml:"joinable"`
	// Roles are the roles it was given.
	Roles []string `yaml:"roles"`
	// Space, Vets, Labels, Others and Users are the server's, filled in by DoorSettingsOf.
	Space  string    `yaml:"-"`
	Vets   []DoorVet `yaml:"-"`
	Labels []string  `yaml:"-"`
	Others []string  `yaml:"-"`
	Users  []string  `yaml:"-"`
}

func decodeDoor(node yaml.Node) (*Door, error) {
	var keys struct {
		Space  string               `yaml:"space"`
		Vets   []DoorVet            `yaml:"vets"`
		Labels []string             `yaml:"labels"`
		Users  map[string]yaml.Node `yaml:"users"`
	}
	if err := node.Decode(&keys); err != nil {
		return nil, err
	}
	var top map[string]yaml.Node
	if err := node.Decode(&top); err != nil {
		return nil, err
	}
	for k := range top {
		if k != "space" && k != "users" && k != "vets" && k != "labels" {
			return nil, fmt.Errorf("unknown key %q (space, vets, labels, users)", k)
		}
	}
	if err := checkDoorLabels(keys.Vets, keys.Labels); err != nil {
		return nil, err
	}
	d := &Door{Space: keys.Space, Vets: keys.Vets, Labels: keys.Labels, Users: map[string]DoorUser{}}
	for name, n := range keys.Users {
		u, err := decodeDoorUser(name, n)
		if err != nil {
			return nil, err
		}
		d.Users[name] = u
	}
	return d, nil
}

// checkDoorLabels refuses a label of door: vets: or door: labels: that reads two ways: one
// door.CheckLabelEntry refuses, a vet with none or no command, and one that overlaps another
// vet's, devopsy's own or compose's, or, for a vet's, a door: labels: one or image metadata
// (door.LabelsOverlap): a label matching both would be judged by two vets, by a vet and let
// through, or let through past the door's own rules. Labels of door: labels: may overlap each
// other and image metadata, all letting labels through alike.
func checkDoorLabels(vets []DoorVet, labels []string) error {
	own := []string{"devopsy.*", "com.docker.compose.*"}
	// Each one's own first, so an empty one is said as empty, never as overlapping.
	for _, v := range vets {
		if v.Label == "" {
			return errors.New("vets: a vet with no label")
		}
		if err := door.CheckLabelEntry(v.Label); err != nil {
			return fmt.Errorf("vets: %w", err)
		}
		if v.Command == "" {
			return fmt.Errorf("vets: the vet of %s has no command", v.Label)
		}
	}
	for _, l := range labels {
		if err := door.CheckLabelEntry(l); err != nil {
			return fmt.Errorf("labels: %w", err)
		}
	}
	for i, v := range vets {
		// An image's metadata passes on an image, where a vet's label is refused.
		for _, m := range door.Metadata() {
			if door.LabelsOverlap(v.Label, m) {
				return fmt.Errorf("vets: %s overlaps %s, image metadata the door lets through", v.Label, m)
			}
		}
		for _, w := range vets[i+1:] {
			if door.LabelsOverlap(v.Label, w.Label) {
				return fmt.Errorf("vets: %s overlaps the vet of %s", v.Label, w.Label)
			}
		}
		for _, o := range own {
			if door.LabelsOverlap(v.Label, o) {
				return fmt.Errorf("vets: %s overlaps %s, whose labels the door's own rules judge", v.Label, o)
			}
		}
	}
	for _, l := range labels {
		for _, v := range vets {
			if door.LabelsOverlap(l, v.Label) {
				return fmt.Errorf("labels: %s overlaps the vet of %s", l, v.Label)
			}
		}
		for _, o := range own {
			if door.LabelsOverlap(l, o) {
				return fmt.Errorf("labels: %s overlaps %s, whose labels the door's own rules judge", l, o)
			}
		}
	}
	return nil
}

// decodeDoorUser reads one project user's entry, under door: users: or in a file of its own.
func decodeDoorUser(name string, n yaml.Node) (DoorUser, error) {
	var fields map[string]yaml.Node
	if err := n.Decode(&fields); err != nil {
		return DoorUser{}, fmt.Errorf("%s: %w", name, err)
	}
	for k := range fields {
		switch k {
		case "project", "tree", "joinable", "roles":
		default:
			return DoorUser{}, fmt.Errorf("%s: unknown key %q (project, tree, joinable, roles)", name, k)
		}
	}
	var u DoorUser
	if err := n.Decode(&u); err != nil {
		return DoorUser{}, fmt.Errorf("%s: %w", name, err)
	}
	if !nameRe.MatchString(u.Project) {
		return DoorUser{}, fmt.Errorf("%s: project: lowercase letters, digits and -", name)
	}
	// Every name of the user's comes from its project (door.UserOf): one named otherwise
	// would have keys, a builder and logins nothing finds by its name.
	if name != door.UserOf(u.Project) {
		return DoorUser{}, fmt.Errorf("%s: a project user is named for its project, %s", name, door.UserOf(u.Project))
	}
	return u, nil
}

// DoorDir is the deploy user's directory of what devopsy writes for the door, beside its
// config: users/<user>.yaml, one project user's entry each, and keys/<user>, its keys.
// config.yaml stays its admin's and devopsy-server's, which rewrites its own at each run.
func DoorDir() string {
	file := UserConfigFile()
	if file == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(file), "door")
}

// ServerDoor is the server's door: config.yaml's door:, its users with those of DoorDir's
// users/. A user in both is an error: which one holds is nobody's guess. Nil, with no error,
// for a server with no door.
func ServerDoor() (*Door, error) {
	file := UserConfigFile()
	if file == "" {
		return nil, errors.New("no config")
	}
	f, err := readConfigFile(file, true)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var d *Door
	if f != nil {
		d = f.door
	}
	entries, _ := filepath.Glob(filepath.Join(DoorDir(), "users", "*.yaml"))
	for _, e := range entries {
		name := strings.TrimSuffix(filepath.Base(e), ".yaml")
		data, err := os.ReadFile(e)
		if err != nil {
			return nil, &DoorUnread{Err: err}
		}
		var n yaml.Node
		if err := yaml.Unmarshal(data, &n); err != nil {
			return nil, &DoorUnread{Err: fmt.Errorf("%s: %w", e, err)}
		}
		if len(n.Content) == 0 {
			return nil, &DoorUnread{Err: fmt.Errorf("%s: empty", e)}
		}
		u, err := decodeDoorUser(name, *n.Content[0])
		if err != nil {
			return nil, &DoorUnread{Err: fmt.Errorf("%s: %w", e, err)}
		}
		if d == nil {
			return nil, &DoorUnread{Err: fmt.Errorf("%s: a project user, and no door: in %s", e, file)}
		}
		if _, ok := d.Users[name]; ok {
			return nil, &DoorUnread{Err: fmt.Errorf("%s: %s is under door: users: in %s too", e, name, file)}
		}
		d.Users[name] = u
	}
	return d, nil
}

// DoorUnread is an error of the door's own settings (config.yaml's door:, a user's entry),
// which the door refuses every project user for: a reader of the config tells it from the
// config's other errors, to say it by the door's code.
type DoorUnread struct{ Err error }

func (e *DoorUnread) Error() string { return e.Err.Error() }
func (e *DoorUnread) Unwrap() error { return e.Err }

// ErrNotADoorUser is DoorSettingsOf's error for a user the server's door does not have, the
// server having no door: or no such user under it; any other is a config that does not read,
// the admin's.
var ErrNotADoorUser = errors.New("not a project user of this server's door")

// DoorSettingsOf reads what the deploy user's own config says of a project user.
func DoorSettingsOf(who string) (DoorUser, error) {
	d, err := ServerDoor()
	if err != nil {
		return DoorUser{}, err
	}
	if d == nil {
		return DoorUser{}, fmt.Errorf("%w: no door: in its config", ErrNotADoorUser)
	}
	u, ok := d.Users[who]
	if !ok {
		return DoorUser{}, ErrNotADoorUser
	}
	u.Space, u.Vets, u.Labels = d.Space, d.Vets, d.Labels
	for name, other := range d.Users {
		u.Users = append(u.Users, name)
		if name != who && other.Project != u.Project {
			u.Others = append(u.Others, other.Project)
		}
	}
	return u, nil
}
