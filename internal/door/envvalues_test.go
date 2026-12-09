package door

import (
	"maps"
	"testing"
)

// The values the client hands over come out of the rendered file before anything reads it,
// each a variable's name and a string, never one compose behind the door would read elsewhere
// first (a name its environment sets, PWD, which compose 5.5 sets itself from where it runs,
// toProjectOptions), compose's settings (COMPOSE_*, which compose reads from a file of
// variables), Docker's (DOCKER_*) or a value no environment holds (a NUL).
func TestTakeEnvValues(t *testing.T) {
	t.Parallel()
	env := []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/home/deploy"}
	file := map[string]any{"name": "shop-prod", EnvValuesKey: map[string]any{"A": "1", "_B2": "", "APP_KEY": "k"}}
	got, err := TakeEnvValues(file, env)
	if err != nil || !maps.Equal(got, map[string]string{"A": "1", "_B2": "", "APP_KEY": "k"}) {
		t.Errorf("took %q (%v)", got, err)
	}
	if _, left := file[EnvValuesKey]; left {
		t.Errorf("the values are still in the file: %v", file)
	}
	if got, err := TakeEnvValues(map[string]any{"name": "shop-prod"}, env); err != nil || got != nil {
		t.Errorf("a file with no values: %q (%v)", got, err)
	}
	for name, values := range map[string]any{
		"no map":                []any{"A=1"},
		"null":                  nil,
		"a number":              map[string]any{"A": 1},
		"a name with =":         map[string]any{"A=B": "1"},
		"a name of digits":      map[string]any{"1A": "1"},
		"an empty name":         map[string]any{"": "1"},
		"compose's own":         map[string]any{"COMPOSE_PROFILES": "x"},
		"Docker's own":          map[string]any{"DOCKER_HOST": "tcp://x"},
		"a NUL":                 map[string]any{"A": "a\x00b"},
		"the door's own":        map[string]any{"PATH": "/evil"},
		"one compose sets":      map[string]any{"PWD": "/home/shop/app"},
		"one of several, alone": map[string]any{"A": "1", "HOME": "/x"},
	} {
		if got, err := TakeEnvValues(map[string]any{EnvValuesKey: values}, env); err == nil {
			t.Errorf("%s: took %q", name, got)
		}
	}
}
