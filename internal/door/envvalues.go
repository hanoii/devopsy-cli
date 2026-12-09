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
// on a command line, in sudo's log or in the door's refusals.
const EnvValuesKey = "x-devopsy-env"

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// TakeEnvValues takes the values the client handed over out of file, before anything reads
// it (CheckFile, a vet): each a variable's name and a string. A name compose reads as its own
// setting from a file of variables (COMPOSE_*), or Docker's (DOCKER_*), is refused, and so is
// a value no environment can hold (a NUL).
func TakeEnvValues(file map[string]any) (map[string]string, error) {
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
		case !ok:
			return nil, refuse("%s: %s: not a string", EnvValuesKey, k)
		case strings.ContainsRune(v, 0):
			return nil, refuse("%s: %s: a value no environment holds", EnvValuesKey, k)
		}
		values[k] = v
	}
	return values, nil
}

// EnvFile is compose's file of variables holding values, for compose run in env, its
// environment: each value double-quoted, its \, ", $ and line breaks escaped, so compose's
// parser gives it back as it is, interpolating nothing. A name env sets is refused: compose
// resolves a name in its environment first, which would give it the door's value.
func EnvFile(values map[string]string, env []string) ([]byte, error) {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(values)) {
		for _, kv := range env {
			if strings.HasPrefix(kv, k+"=") {
				return nil, refuse("%s: the door's own: %s", EnvValuesKey, k)
			}
		}
		b.WriteString(k + "=\"" + envQuoter.Replace(values[k]) + "\"\n")
	}
	return []byte(b.String()), nil
}

var envQuoter = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "\n", `\n`, "\r", `\r`)
