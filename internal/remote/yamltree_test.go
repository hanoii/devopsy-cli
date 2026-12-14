package remote

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// readYAMLTexts are texts ReadYAML takes, each a shape of aliases or merges: the table of
// TestReadYAMLDecodesAsTheLibrary and, with readYAMLRefused, the seeds of its fuzz test.
var readYAMLTexts = map[string]string{
	"no alias, no merge":              "a: {b: 1, c: [x, y]}\nd: ~\n",
	"own over merged, << first":       "base: &b {A: merged, B: merged}\na: {<<: *b, A: own}\n",
	"own over merged, << last":        "base: &b {A: merged, B: merged}\na: {A: own, <<: *b}\n",
	"own over merged, << between":     "base: &b {A: merged, B: merged}\na: {A: own, <<: *b, C: own}\n",
	"a merge written in place":        "a: {A: own, <<: {A: merged, B: merged}}\n",
	"a list of merges, first wins":    "x: &x {A: x, B: x}\ny: &y {B: y, C: y}\na: {<<: [*x, *y]}\nb: {<<: [*y, *x]}\n",
	"a list of merges under own":      "x: &x {A: x, B: x}\ny: &y {B: y, C: y}\na: {<<: [*x, *y], B: own}\n",
	"a list holding one in place":     "x: &x {A: x}\na: {<<: [{A: place, B: place}, *x]}\n",
	"a list naming one mapping twice": "x: &x {A: x}\na: {<<: [*x, *x], B: own}\n",
	"nested merges":                   "x: &x {A: x, B: x, C: x}\ny: &y {<<: *x, B: y}\na: {<<: *y, C: own}\n",
	"nested merges in a list":         "x: &x {A: x, B: x}\ny: &y {<<: *x, B: y}\nz: &z {A: z, D: z}\na: {<<: [*z, *y]}\nb: {<<: [*y, *z]}\n",
	"a merge three deep":              "x: &x {A: x}\ny: &y {<<: *x, B: y}\nz: &z {<<: *y, C: z}\na: {<<: *z}\n",
	"an alias of a scalar":            "a: {A: &v one}\nb: {A: *v, B: *v}\n",
	"an alias of a mapping":           "a: &a {A: one, B: {C: two}}\nb: *a\nc: {d: *a}\n",
	"an alias of a list":              "a: &a [x, y]\nb: {c: *a, d: [*a, *a]}\n",
	"an alias as a key":               "a: {A: &k B}\nb: {*k : one}\n",
	"an alias as a key a merge holds": "a: {A: &k B}\nb: {*k : own, <<: {B: merged, C: merged}}\n",
	"an alias inside an anchor":       "a: &a {A: &v one}\nb: &b {x: *a, y: *v}\nc: *b\n",
	"a null by alias":                 "a: {A: &n ~}\nb: {A: *n, B: two}\n",
	"a null a merge brings":           "a: &a {A: ~}\nb: {<<: *a, B: two}\n",
	"a null over a merged value":      "a: &a {A: one}\nb: {<<: *a, A: ~}\n",
	"a quoted << is a key":            "a: {\"<<\": {A: one}, B: two}\n",
	"a merged mapping used as value":  "a: &a {<<: {A: one}, B: two}\nb: {c: *a, <<: *a}\n",
	// A key written as an alias of an anchored << is a key named <<, never a merge.
	"an alias of a merge key":           "a: {&m <<: {A: one}}\nb: {*m : {B: two}, C: three}\n",
	"an alias of << written as a value": "a: {x: &m <<}\nb: {*m : {A: one}, B: two}\n",
	"an alias of << beside a merge":     "a: {x: &m <<}\nb: {*m : own, <<: {A: one}}\n",
	// A key named << that a merge brings is dropped: the merge key is held among the keys.
	"a quoted << a merge brings":      "a: {<<: {\"<<\": x, A: one}}\n",
	"a quoted << in a list of merges": "m: &m {\"<<\": x, A: one}\na: {<<: [{B: two}, *m]}\n",
}

// readYAMLRefused are texts ReadYAML refuses that the library's own decode refuses too, each
// with words of its refusal.
var readYAMLRefused = map[string]struct{ text, want string }{
	"an anchor holding itself":               {"a: &a {b: {c: *a}}\n", "anchor 'a' value contains itself"},
	"an anchor holding itself by list":       {"a: &a [x, *a]\n", "anchor 'a' value contains itself"},
	"a merge of a scalar":                    {"a: {<<: x, b: 1}\n", "map merge requires map or sequence of maps"},
	"a merge of a list of scalars":           {"a: {<<: [x, y]}\n", "map merge requires map or sequence of maps"},
	"a merge by alias of a list":             {"l: &l [x]\na: {<<: *l}\n", "map merge requires map or sequence of maps"},
	"a merge by alias of a list of mappings": {"l: &l [{A: one}]\na: {<<: *l, B: two}\n", "map merge requires map or sequence of maps"},
	"a merge of a list in a list":            {"a: {<<: [[{A: one}]]}\n", "map merge requires map or sequence of maps"},
	"two merges in one mapping":              {"a: {<<: {b: 1}, <<: {c: 2}}\n", `mapping key "<<" already defined`},
	"a quoted << beside a merge":             {"a: {\"<<\": own, <<: {A: one}}\n", `mapping key "<<" already defined`},
	"a merge beside a quoted <<":             {"a: {<<: {A: one}, \"<<\": own}\n", `mapping key "<<" already defined`},
	"a merged mapping holding a key twice":   {"a: {A: own, <<: {A: one, A: two}}\n", `mapping key "A" already defined`},
}

// A text written out (ReadYAML) decodes to what the YAML library decodes the text itself to,
// into names and into anything: a mapping's own keys win over a merged one's wherever its <<
// is written, the first of a list of merges wins over the next, a merged mapping's own keys
// over what it merges in turn, and an alias is the node its anchor is on, as a value, a key
// or a whole section. No node of the tree is an alias or a merge key, at any depth.
func TestReadYAMLDecodesAsTheLibrary(t *testing.T) {
	t.Parallel()
	for name, text := range readYAMLTexts {
		asTheLibrary(t, name, text, true)
	}
	// A text with no document has no root, and decodes to nothing.
	for _, text := range []string{"", "# a comment alone\n"} {
		if root, err := ReadYAML([]byte(text)); root != nil || err != nil {
			t.Errorf("%q: a root %v (%v), want none", text, root, err)
		}
	}
}

// Any text decodes through ReadYAML as the library decodes it, or is refused: the seeds are
// TestReadYAMLDecodesAsTheLibrary's texts and the refused ones, run by every go test, and
// go test -fuzz FuzzReadYAML ./internal/remote looks for more.
func FuzzReadYAML(f *testing.F) {
	for _, text := range readYAMLTexts {
		f.Add(text)
	}
	for _, c := range readYAMLRefused {
		f.Add(c.text)
	}
	for _, text := range readYAMLByText {
		f.Add(text)
	}
	f.Add("a: {b: !!binary S0VZ}\n")
	f.Add("a0: &a0 [x, x, x]\na1: &a1 [*a0, *a0, *a0]\na2: [*a1, *a1, *a1]\n")
	f.Fuzz(func(t *testing.T, text string) { asTheLibrary(t, "the text", text, false) })
}

// asTheLibrary fails t unless text, read through ReadYAML and through ReadYAMLWithBinary, is
// what the library's own decode of it is, into anything and into names: the same value where
// both take it, and refused where the library refuses it. The tree holds no alias and no
// merge key. With taken, a text the library takes is taken too; without, ReadYAML may refuse
// it, as it says it may. Where a mapping with a merge, or one it merges, has a key that is
// no string as written, the two may differ (keysApart), and the library's own bound on
// aliases is not ReadYAML's.
func asTheLibrary(t *testing.T, name, text string, taken bool) {
	t.Helper()
	readAsTheLibrary(t, name, text, taken, ReadYAML)
	// What ReadYAML refuses for its tag alone is read here as the library reads it.
	readAsTheLibrary(t, name+", !!binary left as written", text, taken, ReadYAMLWithBinary)
}

// readAsTheLibrary is asTheLibrary for one of the two readers, read.
func readAsTheLibrary(t *testing.T, name, text string, taken bool, read func([]byte) (*yaml.Node, error)) {
	t.Helper()
	var doc yaml.Node
	if yaml.Unmarshal([]byte(text), &doc) != nil {
		if _, err := read([]byte(text)); err == nil {
			t.Errorf("%s: no YAML, and read written out: %q", name, text)
		}
		return
	}
	apart := keysApart(&doc)
	root, err := read([]byte(text))
	if err == nil && root != nil {
		seen := map[*yaml.Node]bool{}
		var walk func(n *yaml.Node)
		walk = func(n *yaml.Node) {
			if seen[n] {
				return
			}
			seen[n] = true
			if n.Kind == yaml.AliasNode {
				t.Errorf("%s: an alias left in the tree, *%s at line %d: %q", name, n.Value, n.Line, text)
			}
			for i, c := range n.Content {
				if n.Kind == yaml.MappingNode && i%2 == 0 && isMergeKey(c) {
					t.Errorf("%s: a merge key left in the tree, at line %d: %q", name, c.Line, text)
				}
				walk(c)
			}
		}
		walk(root)
	}
	for into, value := range map[string]func() any{
		"anything": func() any { return new(any) },
		// As a config's sections are decoded, where every value is a name's.
		"names": func() any { return new(map[string]map[string]string) },
	} {
		want, got := value(), value()
		wantErr, gotErr := yaml.Unmarshal([]byte(text), want), err
		if gotErr == nil && root != nil {
			gotErr = root.Decode(got)
		}
		said := func(v any) string { return fmt.Sprintf("%#v", reflect.ValueOf(v).Elem().Interface()) }
		switch {
		case wantErr != nil && gotErr == nil:
			if !apart && !strings.Contains(wantErr.Error(), "excessive aliasing") {
				t.Errorf("%s, into %s: written out it is read as %s, and the library refuses the text (%v): %q", name, into, said(got), wantErr, text)
			}
		case wantErr == nil && gotErr != nil:
			if taken {
				t.Errorf("%s, into %s: %v, and the library reads the text as %s: %q", name, into, gotErr, said(want), text)
			}
		case wantErr == nil && !apart && said(got) != said(want):
			t.Errorf("%s, into %s: written out it decodes to %s, the text to %s: %q", name, into, said(got), said(want), text)
		}
	}
}

// keysApart says whether doc, a text's nodes as written, has a mapping with a merge key, or
// one such a mapping merges, with a key that is no string as written (a number, true, a
// null, a list): ReadYAML tells keys by their text, the library by what each decodes to, and
// only such a key parts the two.
func keysApart(doc *yaml.Node) bool {
	apart, seen := false, map[*yaml.Node]bool{}
	names := func(m *yaml.Node) {
		if m.Kind == yaml.AliasNode && m.Alias != nil {
			m = m.Alias
		}
		for i := 0; m.Kind == yaml.MappingNode && i+1 < len(m.Content); i += 2 {
			k := m.Content[i]
			if k.Kind == yaml.AliasNode && k.Alias != nil {
				k = k.Alias
			}
			if k.Kind != yaml.ScalarNode || k.ShortTag() != "!!str" && (k.Value != "<<" || k.ShortTag() != "!!merge") {
				apart = true
			}
		}
	}
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if seen[n] {
			return
		}
		seen[n] = true
		for i := 0; n.Kind == yaml.MappingNode && i+1 < len(n.Content); i += 2 {
			if !isMergeKey(n.Content[i]) {
				continue
			}
			names(n)
			from := n.Content[i+1]
			names(from)
			for _, m := range from.Content {
				if from.Kind == yaml.SequenceNode {
					names(m)
				}
			}
		}
		if n.Alias != nil {
			walk(n.Alias)
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(doc)
	return apart
}

// readYAMLByText are texts whose merges hold a key that is no string as written, where
// ReadYAML tells keys by their text and the library by what each decodes to.
var readYAMLByText = map[string]string{
	"a number, own and merged":       "a: {1: own, <<: {1: merged}}\n",
	"true, own and merged":           "a: {true: own, <<: {true: merged}}\n",
	"one number written two ways":    "a: {0x1: own, <<: {1: merged}}\n",
	"a number and its text in quote": "a: {\"1\": own, <<: {1: merged}}\n",
}

// A merge's keys are told by their text, as names, whatever each would decode to. For a key
// that is no string as written this parts from the library, which tells keys by what each
// decodes to, and so two ways by what is decoded into: here an own key wins over a merged one
// of the same text in every decode (1 over 1, "1" over 1), and keys of two texts are two keys
// (0x1 and 1), each read by a decode into names, and by a decode into anything as one key
// with the merged value, written last.
func TestReadYAMLTellsAMergesKeysByTheirText(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]struct{ names, anything string }{
		"a number, own and merged":       {`map[1:own]`, `map[1:own]`},
		"true, own and merged":           {`map[true:own]`, `map[true:own]`},
		"one number written two ways":    {`map[0x1:own 1:merged]`, `map[1:merged]`},
		"a number and its text in quote": {`map[1:own]`, `map[1:own]`},
	} {
		text := readYAMLByText[name]
		var names map[string]map[string]string
		if err := DecodeYAML([]byte(text), &names); err != nil || fmt.Sprint(names["a"]) != want.names {
			t.Errorf("%s, into names: %v (%v), want %s", name, names["a"], err, want.names)
		}
		var anything map[string]any
		if err := DecodeYAML([]byte(text), &anything); err != nil || fmt.Sprint(anything["a"]) != want.anything {
			t.Errorf("%s, into anything: %v (%v), want %s", name, anything["a"], err, want.anything)
		}
		if !keysApart(nodesOf(t, text)) {
			t.Errorf("%s: not told as a text whose keys part ReadYAML from the library", name)
		}
	}
}

// nodesOf is text's nodes as written.
func nodesOf(t *testing.T, text string) *yaml.Node {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatal(err)
	}
	return &doc
}

// What the library refuses of aliases and merges while it decodes is refused where the text is
// written out, which leaves the decode none to refuse: an anchor that holds itself, a merge
// of what is no mapping (a list of mappings by alias too, which only a list in place may
// be), a second << in one mapping, a key named << beside the merge key, a merged mapping
// that holds a key twice. And a text whose aliases or merges make more of it than
// maxYAMLNodes, or whose merges read more pairs than that, is refused before anything walks
// it, the nodes shared until then: a few lines of aliases one inside the other, mappings each
// merging the one before, one mapping merged again and again, each refusal saying which of
// the two it is. A mapping of more keys than maxYAMLKeys is refused too, its own or brought
// by its merges: the decoder's check that no key is twice compares each key with every
// other, so a text of one wide mapping, well under maxYAMLNodes, would take minutes to
// decode, and a text devopsy did not write (a project user's config, read by the deploy
// user's devopsy) takes the time of a text its size whatever its shape.
func TestReadYAMLRefuses(t *testing.T) {
	t.Parallel()
	refused := map[string]struct{ text, want string }{}
	for name, c := range readYAMLRefused {
		refused[name] = c
	}
	laughs := "a0: &a0 [x, x, x, x, x, x, x, x, x, x]\n"
	for i := 1; i < 9; i++ {
		laughs += fmt.Sprintf("a%d: &a%d [*a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d]\n", i, i, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1)
	}
	chain := "m0: &m0 {k0: x}\n"
	for i := 1; i < 1600; i++ {
		chain += fmt.Sprintf("m%d: &m%d {<<: *m%d, k%d: x}\n", i, i, i-1, i)
	}
	// Its pairs are brought once and read at every merge: 1100 keys, 1000 times.
	again := "x: &x {"
	for i := range 1100 {
		again += fmt.Sprintf("k%d: 1, ", i)
	}
	again += "}\na: {<<: [" + strings.Repeat("*x, ", 1000) + "]}\n"
	refused["aliases one inside the other"] = struct{ text, want string }{laughs, errTooManyNodes.Error()}
	refused["mappings each merging the last"] = struct{ text, want string }{chain, errTooManyRead.Error()}
	refused["one mapping merged again and again"] = struct{ text, want string }{again, errTooManyRead.Error()}
	for name, c := range refused {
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
	// A scalar tagged !!binary, which the library decodes to what its text encodes, is
	// refused wherever it is, by either form of its tag: a check of the text (a name, a
	// null) would pass another value than the one read. A reader of parts of a text leaves
	// it as written (ReadYAMLWithBinary) and refuses it in those parts: at a node or under
	// it (RefuseBinary), or among a mapping's keys (RefuseBinaryKey).
	for _, text := range []string{"a: !!binary S0VZ\n", "!!binary S0VZ: a\n", "a: [!<tag:yaml.org,2002:binary> S0VZ]\n", "a: &b !!binary S0VZ\nc: *b\n"} {
		if _, err := ReadYAML([]byte(text)); err == nil || !strings.Contains(err.Error(), "!!binary") {
			t.Errorf("%s: %v, want a refusal naming !!binary", strings.TrimSpace(text), err)
		}
		root, err := ReadYAMLWithBinary([]byte(text))
		if err != nil {
			t.Errorf("%s, !!binary left as written: %v", strings.TrimSpace(text), err)
			continue
		}
		if err := RefuseBinary(root); err == nil || err.Error() != errBinary(&yaml.Node{Line: 1}).Error() {
			t.Errorf("%s: under its root, %v, want ReadYAML's refusal", strings.TrimSpace(text), err)
		}
		if err, key := RefuseBinaryKey(root), strings.HasPrefix(text, "!!binary"); (err != nil) != key {
			t.Errorf("%s: among its root's keys, %v, want a refusal %v", strings.TrimSpace(text), err, key)
		}
	}
	if root, err := ReadYAMLWithBinary([]byte("a: {b: c}\nd: [e]\n")); err != nil || RefuseBinary(root) != nil || RefuseBinaryKey(root) != nil || RefuseBinary(nil) != nil || RefuseBinaryKey(nil) != nil {
		t.Errorf("a text with no !!binary, or no node at all, refused for one (%v)", err)
	}
	// A mapping's keys, at the bound and past it: its own, and those its merges bring.
	keys := func(prefix string, n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "%s%d: 1, ", prefix, i)
		}
		return b.String()
	}
	half := maxYAMLKeys / 2
	for name, c := range map[string]struct {
		text  string
		taken bool
	}{
		"a mapping at the bound":                      {"a: {" + keys("k", maxYAMLKeys) + "}\n", true},
		"a mapping past the bound":                    {"a: {" + keys("k", maxYAMLKeys+1) + "}\n", false},
		"the root past the bound":                     {"{" + keys("k", maxYAMLKeys+1) + "}\n", false},
		"a mapping at the bound beside its merge":     {"x: &x {k0: 1}\na: {<<: *x, " + keys("k", maxYAMLKeys) + "}\n", true},
		"merges bringing a mapping to the bound":      {"x: &x {" + keys("k", half) + "}\ny: &y {" + keys("l", half) + "}\na: {<<: [*x, *y]}\n", true},
		"merges bringing a mapping past the bound":    {"x: &x {" + keys("k", half) + "}\ny: &y {" + keys("l", half) + "}\na: {<<: [*x, *y], own: 1}\n", false},
		"merged keys the mapping holds, at the bound": {"x: &x {" + keys("k", half) + "}\na: {<<: [*x, *x], " + keys("k", maxYAMLKeys) + "}\n", true},
	} {
		_, err := ReadYAML([]byte(c.text))
		if c.taken && err != nil {
			t.Errorf("%s: %v, want it read", name, err)
		}
		if want := errTooManyKeys(&yaml.Node{Line: 1}).Error(); !c.taken && (err == nil || !strings.HasSuffix(err.Error(), want[strings.Index(want, "mapping exceeds"):])) {
			t.Errorf("%s: %v, want the refusal of a mapping of too many keys", name, err)
		}
	}
}
