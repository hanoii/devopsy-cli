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
