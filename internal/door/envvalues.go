package door

import (
	"maps"
	"regexp"
	"slices"
	"strings"
)

// EnvValuesKey is the key of a rendered file under which the client hands over the values of
// the variables exec or run names alone (-e NAME), its environment's or its files' of
// variables: a file of the project user's, which the door takes and unlinks, so no value is
// on a command line, in sudo's log or in the door's refusals. Compose renders no top-level key
// outside its own and x-, so no project's file holds it, and CheckFile refuses it wherever the
// door leaves it (TakeEnvValues).
const EnvValuesKey = "devopsy-env"

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// composeSets are the names compose sets in its project's environment itself, from where it
// runs, before it reads a file of variables, which never overrides a name already set.
var composeSets = []string{"PWD"}

// TakeEnvValues takes the values the client handed over out of file, before anything reads
// it (CheckFile, a vet), for compose run in env, its environment: each a variable's name and a
// string. A name compose would read from elsewhere first (one env sets, one compose sets itself,
// composeSets), one it reads as its own setting from a file of variables (COMPOSE_*), Docker's
// (DOCKER_*), and a value no environment can hold (a NUL) are refused.
func TakeEnvValues(file map[string]any, env []string) (map[string]string, error) {
	raw, ok := file[EnvValuesKey]
	if !ok {
		return nil, nil
	}
	delete(file, EnvValuesKey)
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, refuse("%s: not a map", EnvValuesKey)
	}
	values := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		v, ok := m[k].(string)
		switch {
		case !envName.MatchString(k):
			return nil, refuse("%s: not a variable's name: %q", EnvValuesKey, k)
		case strings.HasPrefix(k, "COMPOSE_") || strings.HasPrefix(k, "DOCKER_"):
			return nil, refuse("%s: compose's or Docker's own setting: %s", EnvValuesKey, k)
		case slices.Contains(composeSets, k) || slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, k+"=") }):
			return nil, refuse("%s: a name compose behind the door gives its own value: %s", EnvValuesKey, k)
		case !ok:
			return nil, refuse("%s: %s: not a string", EnvValuesKey, k)
		case strings.ContainsRune(v, 0):
			return nil, refuse("%s: %s: a value no environment holds", EnvValuesKey, k)
		}
		values[k] = v
	}
	return values, nil
}
