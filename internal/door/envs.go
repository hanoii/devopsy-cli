package door

import (
	"strings"

	"github.com/hanoii/devopsy-cli/internal/uids"
)

// EnvOfDir is the environment a request's directory real is of, under tree, the project's tree:
// the path whose first part, or first two, give the compose name name, a file's, which the door
// checked (an environment's, or an instance's and its environment's). The one reading of a
// directory as an environment, for what a start may run as (cmd/devopsy's dirOwners) and for
// the door's activity lines (EnvPath). False for a directory that is no environment's of that
// name.
func EnvOfDir(project, tree, real, name string) (uids.Owner, bool) {
	rel, ok := strings.CutPrefix(real, strings.TrimRight(tree, "/")+"/")
	if !ok {
		return uids.Owner{}, false
	}
	parts := strings.Split(rel, "/")
	candidates := [][2]string{{"", parts[0]}}
	if len(parts) > 1 {
		candidates = append(candidates, [2]string{parts[0], parts[1]})
	}
	for _, c := range candidates {
		if o, err := uids.EnvOwner(project, c[0], c[1]); err == nil && o.ComposeName() == name {
			return o, true
		}
	}
	return uids.Owner{}, false
}

// EnvPath is o's environment in the activity log's directory form,
// <project>/[<instance>/]<environment>, or its project's level, <project>/, for an owner of no
// environment.
func EnvPath(o uids.Owner) string {
	switch {
	case o.Env == "":
		return ProjectLevel(o.Project)
	case o.Instance == "":
		return o.Project + "/" + o.Env
	}
	return o.Project + "/" + o.Instance + "/" + o.Env
}

// ProjectLevel is project's level in the activity log's directory form, <project>/: what a door
// line says where its request is no one environment's.
func ProjectLevel(project string) string { return project + "/" }
