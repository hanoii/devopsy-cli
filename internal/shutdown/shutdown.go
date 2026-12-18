// Package shutdown is the model of a server's ordered stop at shutdown and its start after
// Docker's: the priority a project says by its label, read the same way by a release's check,
// the door and the step. Pure logic; it imports nothing of devopsy's.
//
// Rules: internals/server-setup.md.
package shutdown

import (
	"cmp"
	"errors"
	"slices"
	"strconv"
	"strings"
)

// PriorityLabel is a project's place in its server's shutdown, on any of its services: the
// highest stops earlier and starts later, a project without it at 0.
const PriorityLabel = "devopsy.shutdown.priority"

// ParsePriority reads a priority, a whole number that fits 32 bits, signed.
func ParsePriority(v string) (int, error) {
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil {
		return 0, errors.New("a shutdown priority is a whole number (for example 100 or -10)")
	}
	return int(n), nil
}

// The labels the step reads of a container besides its priority: compose's project, service
// and one-off mark.
const (
	projectLabel = "com.docker.compose.project"
	serviceLabel = "com.docker.compose.service"
	oneOffLabel  = "com.docker.compose.oneoff"
)

// UserLabel names the project user whose door made a container (door.DoorLabel is this one).
const UserLabel = "devopsy.door"

// Container is a container as the step reads it.
type Container struct {
	ID string
	// Restart is its restart policy's name ("no", "always", "unless-stopped", "on-failure").
	Restart string
	// Running is whether it runs; Health its healthcheck's state, "" with none.
	Running bool
	Health  string
	Labels  map[string]string
}

// Project is a compose project's name, and its user, the project user whose door made its
// containers, "" for the deploy user's.
func (c Container) Project() string { return c.Labels[projectLabel] }
func (c Container) User() string    { return c.Labels[UserLabel] }

// Loose says whether the step stops and starts c alone, by its id: a container of no compose
// project, or a one-off of one (compose run), which a project's stop and start leave as it is.
func (c Container) Loose() bool { return c.Project() == "" || c.Labels[oneOffLabel] == "True" }

// Kept says whether c comes back once the step stopped it: Docker brings back a container
// killed at a shutdown unless its policy is no, so the step starts each of those again.
func (c Container) Kept() bool { return c.Restart != "" && c.Restart != "no" }

// Project is one compose project in a group: its name, its project user ("" for the deploy
// user's), the services of its containers the step acts on (a start starts those alone), the ids
// of those containers, and whether the group waits for it.
type Project struct {
	Name, User string
	Services   []string
	IDs        []string
	// Waited is false only for a project user's the admin gave no priority: its
	// stop_grace_period and its healthchecks are its own, and would hold the others.
	Waited bool
}

// Group is the projects of one priority, in name order.
type Group struct {
	Priority int
	Projects []Project
}

// Plan groups the projects of the containers of cs that act says the step acts on by priority,
// highest first (the stop's order; a start goes through it backwards), and lists the loose
// containers' ids apart. A project's priority comes from all of cs, so a start places a project
// whose labelled service is back already where its stop placed it. A deploy user's project's
// priority is the highest its containers say (a value that is no number counts as 0); a project
// user's is the one given (given, nil for none), its labels never read: one given none is at 0,
// not waited for.
func Plan(cs []Container, given func(user string) *int, act func(Container) bool) (groups []Group, loose []string) {
	type project struct {
		// user is the project user whose door made one of its containers, "" for none.
		user     string
		label    int
		labelled bool
		services map[string]bool
		ids      []string
	}
	projects := map[string]*project{}
	for _, c := range cs {
		if c.Loose() {
			if act(c) {
				loose = append(loose, c.ID)
			}
			continue
		}
		p := projects[c.Project()]
		if p == nil {
			p = &project{services: map[string]bool{}}
			projects[c.Project()] = p
		}
		if s := c.Labels[serviceLabel]; s != "" && act(c) {
			p.services[s] = true
		}
		if act(c) {
			p.ids = append(p.ids, c.ID)
		}
		if u := c.User(); u != "" {
			p.user = u
		}
		if v, ok := c.Labels[PriorityLabel]; ok {
			if n, _ := ParsePriority(v); !p.labelled || n > p.label {
				p.label, p.labelled = n, true
			}
		}
	}
	byPriority := map[int][]Project{}
	for name, p := range projects {
		if len(p.ids) == 0 {
			continue
		}
		priority, waited := p.label, true
		if p.user != "" {
			priority, waited = 0, false
			if n := given(p.user); n != nil {
				priority, waited = *n, true
			}
		}
		services := make([]string, 0, len(p.services))
		for s := range p.services {
			services = append(services, s)
		}
		slices.Sort(services)
		slices.Sort(p.ids)
		byPriority[priority] = append(byPriority[priority], Project{Name: name, User: p.user, Services: services, IDs: p.ids, Waited: waited})
	}
	for n, ps := range byPriority {
		slices.SortFunc(ps, func(a, b Project) int { return strings.Compare(a.Name, b.Name) })
		groups = append(groups, Group{Priority: n, Projects: ps})
	}
	slices.SortFunc(groups, func(a, b Group) int { return cmp.Compare(b.Priority, a.Priority) })
	slices.Sort(loose)
	return groups, loose
}

// Record is the ids a stop records before its first stop: those of running whose policy
// brings them back (Kept), then those of earlier, an earlier record's containers that still
// exist, which do not run: a start cut by this shutdown left them for this record.
func Record(running, earlier []Container) []string {
	var ids []string
	for _, c := range running {
		if c.Running && c.Kept() {
			ids = append(ids, c.ID)
		}
	}
	for _, c := range earlier {
		if !c.Running && !slices.Contains(ids, c.ID) {
			ids = append(ids, c.ID)
		}
	}
	return ids
}

// RecordText is ids as the record's file holds them, one a line.
func RecordText(ids []string) []byte {
	if len(ids) == 0 {
		return nil
	}
	return []byte(strings.Join(ids, "\n") + "\n")
}

// ParseRecord reads a record's file: its lines that are container ids (hex), any other dropped,
// which no docker call then reads as a flag.
func ParseRecord(data []byte) []string {
	var ids []string
	for _, l := range strings.Split(string(data), "\n") {
		if l = strings.TrimSpace(l); l != "" && strings.Trim(l, "0123456789abcdef") == "" && !slices.Contains(ids, l) {
			ids = append(ids, l)
		}
	}
	return ids
}
