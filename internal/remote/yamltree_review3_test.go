package remote

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Bug (review round 3, open): a key written as an alias of an anchored merge key (&m <<, then
// *m as a key) is a key named << to the library, as ReadYAML's own comment says. Written out,
// the alias becomes the node its anchor is on, a plain << tagged !!merge, so the tree holds a
// merge key, and every decode of it merges where the library and the pass read a key: in a
// config, env: {*m : {A: ~}} sets A empty over defaults:' A, as a null a merge brought did
// before ReadYAML, where the library refuses the text (a mapping into a string).
func TestReadYAMLAnAliasOfAMergeKeyStaysAKey(t *testing.T) {
	t.Parallel()
	text := "a: {&m <<: {A: one}}\nb: {*m : {B: two}}\n"
	var want any
	if err := yaml.Unmarshal([]byte(text), &want); err != nil {
		t.Fatalf("the library: %v", err)
	}
	root, err := ReadYAML([]byte(text))
	if err != nil {
		t.Fatalf("written out: %v", err)
	}
	var got any
	if err := root.Decode(&got); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("written out it decodes to %v (%v), the text to %v", got, err, want)
	}
	for _, n := range root.Content {
		for i := 0; n.Kind == yaml.MappingNode && i < len(n.Content); i += 2 {
			if isMergeKey(n.Content[i]) {
				t.Errorf("a merge key left in the tree, at line %d", n.Content[i].Line)
			}
		}
	}
}

// Bug (review round 3, open): maxYAMLNodes bounds the pairs merges bring, never the pairs
// they look at. A list of merges naming one mapping again and again brings its pairs once and
// looks at every one of them each time: k keys and n aliases are n×k steps of the pass, past
// the bound, with nothing brought to count (440 KB, 30000 of each, took 12 s in a probe; the
// time grows with the square of the text). The library refuses the same text as excessive
// aliasing, a bound ReadYAML leaves it nothing to count.
func TestReadYAMLBoundsWhatMergesLookAt(t *testing.T) {
	t.Parallel()
	const keys, aliases = 1100, 1000
	var b strings.Builder
	b.WriteString("x: &x {")
	for i := range keys {
		fmt.Fprintf(&b, "k%d: 1, ", i)
	}
	b.WriteString("}\na: {<<: [" + strings.Repeat("*x, ", aliases) + "]}\n")
	text := []byte(b.String())
	// The control: the library refuses it.
	var v any
	if err := yaml.Unmarshal(text, &v); err == nil || !strings.Contains(err.Error(), "excessive aliasing") {
		t.Fatalf("the library takes it: %v", err)
	}
	if _, err := ReadYAML(text); err == nil {
		t.Errorf("merges looking at %d pairs in a %d-byte text, past the bound of %d: read", keys*aliases, len(text), maxYAMLNodes)
	}
}
