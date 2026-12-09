package door

import (
	"maps"
	"testing"
)

// The values the client hands over come out of the rendered file before anything reads it,
// each a variable's name and a string, never compose's settings (COMPOSE_*, which compose reads
// from a file of variables), Docker's (DOCKER_*) or a value no environment holds (a NUL).
func TestTakeEnvValues(t *testing.T) {
	t.Parallel()
	file := map[string]any{"name": "shop-prod", EnvValuesKey: map[string]any{"A": "1", "_B2": ""}}
	got, err := TakeEnvValues(file)
	if err != nil || !maps.Equal(got, map[string]string{"A": "1", "_B2": ""}) {
		t.Errorf("took %q (%v)", got, err)
	}
	if _, left := file[EnvValuesKey]; left {
		t.Errorf("the values are still in the file: %v", file)
	}
	if got, err := TakeEnvValues(map[string]any{"name": "shop-prod"}); err != nil || got != nil {
		t.Errorf("a file with no values: %q (%v)", got, err)
	}
	for name, values := range map[string]any{
		"no map":           []any{"A=1"},
		"null":             nil,
		"a number":         map[string]any{"A": 1},
		"a name with =":    map[string]any{"A=B": "1"},
		"a name of digits": map[string]any{"1A": "1"},
		"an empty name":    map[string]any{"": "1"},
		"compose's own":    map[string]any{"COMPOSE_PROFILES": "x"},
		"Docker's own":     map[string]any{"DOCKER_HOST": "tcp://x"},
		"a NUL":            map[string]any{"A": "a\x00b"},
	} {
		if got, err := TakeEnvValues(map[string]any{EnvValuesKey: values}); err == nil {
			t.Errorf("%s: took %q", name, got)
		}
	}
}

// A name compose sets in its project's environment by itself, whatever the door's environment
// holds, is refused as one the door's environment sets is: compose 5.5 sets PWD there from its
// working directory when its own environment has none (toProjectOptions), before it reads a
// file of variables, which never overrides a name already set.
// BUG: TakeEnvValues and EnvFile take a PWD handed over, since the door's environment (PATH,
// HOME, DOCKER_CONFIG) has none, so `run -e PWD` gives the container the door's working
// directory, the deploy user's home, never the caller's value: checked against compose 5.5 by
// `config --environment` under the door's environment with PWD in its file of variables.
func TestEnvFileRefusesANameComposeSetsItself(t *testing.T) {
	t.Parallel()
	env := []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/home/deploy", "DOCKER_CONFIG=/srv/space/docker-empty"}
	values, err := TakeEnvValues(map[string]any{EnvValuesKey: map[string]any{"PWD": "/home/shop/app"}})
	var data []byte
	if err == nil {
		data, err = EnvFile(values, env)
	}
	if err == nil {
		t.Errorf("compose is handed a PWD it reads its own in place of:\n%s", data)
	}
	// The control: a name compose leaves to its files of variables goes through.
	values, err = TakeEnvValues(map[string]any{EnvValuesKey: map[string]any{"APP_KEY": "k"}})
	if err == nil {
		_, err = EnvFile(values, env)
	}
	if err != nil {
		t.Fatalf("the control: a plain name refused: %v", err)
	}
}
