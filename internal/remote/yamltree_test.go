package remote

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// A text written out (ReadYAML) decodes to what the YAML library decodes the text itself to,
// into names and into anything: a mapping's own keys win over a merged one's wherever its <<
// is written, the first of a list of merges wins over the next, a merged mapping's own keys
// over what it merges in turn, and an alias is the node its anchor is on, as a value, a key
// or a whole section. No node of the tree is an alias or a merge key, at any depth.
func TestReadYAMLDecodesAsTheLibrary(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"no alias, no merge":             "a: {b: 1, c: [x, y]}\nd: ~\n",
		"own over merged, << first":      "base: &b {A: merged, B: merged}\na: {<<: *b, A: own}\n",
		"own over merged, << last":       "base: &b {A: merged, B: merged}\na: {A: own, <<: *b}\n",
		"own over merged, << between":    "base: &b {A: merged, B: merged}\na: {A: own, <<: *b, C: own}\n",
		"a merge written in place":       "a: {A: own, <<: {A: merged, B: merged}}\n",
		"a list of merges, first wins":   "x: &x {A: x, B: x}\ny: &y {B: y, C: y}\na: {<<: [*x, *y]}\nb: {<<: [*y, *x]}\n",
		"a list of merges under own":     "x: &x {A: x, B: x}\ny: &y {B: y, C: y}\na: {<<: [*x, *y], B: own}\n",
		"a list holding one in place":    "x: &x {A: x}\na: {<<: [{A: place, B: place}, *x]}\n",
		"nested merges":                  "x: &x {A: x, B: x, C: x}\ny: &y {<<: *x, B: y}\na: {<<: *y, C: own}\n",
		"nested merges in a list":        "x: &x {A: x, B: x}\ny: &y {<<: *x, B: y}\nz: &z {A: z, D: z}\na: {<<: [*z, *y]}\nb: {<<: [*y, *z]}\n",
		"a merge three deep":             "x: &x {A: x}\ny: &y {<<: *x, B: y}\nz: &z {<<: *y, C: z}\na: {<<: *z}\n",
		"an alias of a scalar":           "a: {A: &v one}\nb: {A: *v, B: *v}\n",
		"an alias of a mapping":          "a: &a {A: one, B: {C: two}}\nb: *a\nc: {d: *a}\n",
		"an alias of a list":             "a: &a [x, y]\nb: {c: *a, d: [*a, *a]}\n",
		"an alias as a key":              "a: {A: &k B}\nb: {*k : one}\n",
		"an alias inside an anchor":      "a: &a {A: &v one}\nb: &b {x: *a, y: *v}\nc: *b\n",
		"a null by alias":                "a: {A: &n ~}\nb: {A: *n, B: two}\n",
		"a null a merge brings":          "a: &a {A: ~}\nb: {<<: *a, B: two}\n",
		"a null over a merged value":     "a: &a {A: one}\nb: {<<: *a, A: ~}\n",
		"a quoted << is a key":           "a: {\"<<\": {A: one}, B: two}\n",
		"a merged mapping used as value": "a: &a {<<: {A: one}, B: two}\nb: {c: *a, <<: *a}\n",
	} {
		var want, got any
		if err := yaml.Unmarshal([]byte(text), &want); err != nil {
			t.Errorf("%s: the library: %v", name, err)
			continue
		}
		root, err := ReadYAML([]byte(text))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if err := root.Decode(&got); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: written out it decodes to %v (%v), the text to %v", name, got, err, want)
		}
		// Into names too, as a config's sections are decoded, where every value is one.
		var wantNames, gotNames map[string]map[string]string
		if yaml.Unmarshal([]byte(text), &wantNames) == nil {
			if err := root.Decode(&gotNames); err != nil || !reflect.DeepEqual(gotNames, wantNames) {
				t.Errorf("%s: written out it decodes into names as %v (%v), the text as %v", name, gotNames, err, wantNames)
			}
		}
		seen := map[*yaml.Node]bool{}
		var walk func(n *yaml.Node)
		walk = func(n *yaml.Node) {
			if seen[n] {
				return
			}
			seen[n] = true
			if n.Kind == yaml.AliasNode {
				t.Errorf("%s: an alias left in the tree, *%s at line %d", name, n.Value, n.Line)
			}
			for i, c := range n.Content {
				if n.Kind == yaml.MappingNode && i%2 == 0 && c.Tag == "!!merge" {
					t.Errorf("%s: a merge key left in the tree, at line %d", name, c.Line)
				}
				walk(c)
			}
		}
		walk(root)
	}
	// A text with no document has no root, and decodes to nothing.
	for _, text := range []string{"", "# a comment alone\n"} {
		if root, err := ReadYAML([]byte(text)); root != nil || err != nil {
			t.Errorf("%q: a root %v (%v), want none", text, root, err)
		}
	}
}

// An own key wins over a merged one whatever the key is. The library decodes a key that is no
// string as written (a number, true) two ways, the merged value winning in a decode into
// names and the own one in any other; written out, the own one wins in both.
func TestReadYAMLOwnKeyWinsWhateverItIs(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"a: {1: own, <<: {1: merged}}\n", "a: {true: own, <<: {true: merged}}\n", "a: {<<: {A: merged}, A: own}\n"} {
		var got map[string]map[string]string
		if err := DecodeYAML([]byte(text), &got); err != nil || len(got["a"]) != 1 || !strings.Contains(fmt.Sprint(got["a"]), "own") {
			t.Errorf("%s: %v (%v), want the own value alone", strings.TrimSpace(text), got, err)
		}
	}
}

// What the library refuses of aliases and merges while it decodes is refused where the text is
// written out, which leaves the decode none to refuse: an anchor that holds itself, a merge
// of what is no mapping, a second << in one mapping. And a text whose aliases or merges make
// more of it than maxYAMLNodes is refused before anything walks it, the nodes shared until
// then: a few lines of aliases one inside the other, or of mappings each merging the one
// before.
func TestReadYAMLRefuses(t *testing.T) {
	t.Parallel()
	laughs := "a0: &a0 [x, x, x, x, x, x, x, x, x, x]\n"
	for i := 1; i < 9; i++ {
		laughs += fmt.Sprintf("a%d: &a%d [*a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d]\n", i, i, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1)
	}
	chain := "m0: &m0 {k0: x}\n"
	for i := 1; i < 1600; i++ {
		chain += fmt.Sprintf("m%d: &m%d {<<: *m%d, k%d: x}\n", i, i, i-1, i)
	}
	for name, c := range map[string]struct{ text, want string }{
		"an anchor holding itself":         {"a: &a {b: {c: *a}}\n", "anchor 'a' value contains itself"},
		"an anchor holding itself by list": {"a: &a [x, *a]\n", "anchor 'a' value contains itself"},
		"a merge of a scalar":              {"a: {<<: x, b: 1}\n", "map merge requires map or sequence of maps"},
		"a merge of a list of scalars":     {"a: {<<: [x, y]}\n", "map merge requires map or sequence of maps"},
		"a merge by alias of a list":       {"l: &l [x]\na: {<<: *l}\n", "map merge requires map or sequence of maps"},
		"two merges in one mapping":        {"a: {<<: {b: 1}, <<: {c: 2}}\n", `mapping key "<<" already defined`},
		"aliases one inside the other":     {laughs, "more than"},
		"mappings each merging the last":   {chain, "more than"},
	} {
		if _, err := ReadYAML([]byte(c.text)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error holding %q", name, err, c.want)
		}
		// The control: the library refuses it too, so written out refuses nothing new.
		var v any
		if err := yaml.Unmarshal([]byte(c.text), &v); err == nil {
			t.Errorf("%s: the library's own decode takes it", name)
		}
	}
	// Under the bound, the same shapes are read.
	if _, err := ReadYAML([]byte(strings.Join(strings.SplitAfter(laughs, "\n")[:4], ""))); err != nil {
		t.Errorf("aliases three deep: %v", err)
	}
}
