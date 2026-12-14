package remote

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// BUG (review round 3): a key written as an alias of an anchored plain << is left in the
// written out tree as a merge key. ReadYAML tells a merge key as written, where the alias is
// no merge (the library decodes it as a key named <<), then puts the anchor's node in the
// alias's place: a scalar << tagged !!merge at a key's place, which every decode of the tree
// takes for a merge. So the tree holds a merge after all, it decodes to another thing than
// the text does, and a check that reads the mapping's keys sees one key, <<, where the decode
// reads the pairs under it.
func TestReadYAMLAliasOfAMergeKey(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"an alias of << written as a value": "a: {x: &m <<}\nb: {*m : {A: one}, B: two}\n",
		"an alias of a merge key":           "a: {&m <<: {Z: z}}\nb: {*m : {A: one}, B: two}\n",
	} {
		var want any
		if err := yaml.Unmarshal([]byte(text), &want); err != nil {
			t.Fatalf("%s: the library: %v", name, err)
		}
		root, err := ReadYAML([]byte(text))
		if err != nil {
			// Refusing the text is a way out too: nothing then reads it two ways.
			continue
		}
		var got any
		if err := root.Decode(&got); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: written out it decodes to %v (%v), the text to %v", name, got, err, want)
		}
		seen := map[*yaml.Node]bool{}
		var walk func(n *yaml.Node)
		walk = func(n *yaml.Node) {
			if seen[n] {
				return
			}
			seen[n] = true
			for i, c := range n.Content {
				if n.Kind == yaml.MappingNode && i%2 == 0 && c.Tag == "!!merge" {
					t.Errorf("%s: a merge key left in the tree, at line %d", name, c.Line)
				}
				walk(c)
			}
		}
		walk(root)
	}
}

// BUG (review round 3): what the merge key left in the tree (TestReadYAMLAliasOfAMergeKey)
// lets through in a config, each of them what reading it written out was to end. Under an
// env: the null key check and the nulls read one key, <<, and the decode merges what is
// under it: A: ~ there sets A empty where A: ~ removes it, and a null key there is dropped
// with its value without a word. Under environments: a null key is dropped with its
// environment alike.
func TestConfigAliasOfAMergeKey(t *testing.T) {
	t.Parallel()
	parse := func(config string) (*configFile, error) {
		return parseConfigFile("config.yaml", []byte("project: app\n"+config), false)
	}
	// The control: the same pairs under a merge key in place.
	f, err := parse("environments:\n  prod: {env: {<<: {A: ~, B: two}}}\n")
	if err != nil {
		t.Fatal(err)
	}
	if tg := f.environments["prod"]; len(tg.Env) != 1 || tg.Env["B"] != "two" || !tg.nulls["env.A"] {
		t.Fatalf("A: ~ in a map env merges: env %q, nulls %v", tg.Env, tg.nulls)
	}
	// Either the text is refused, a key named << being no variable's name, or A is removed.
	f, err = parse("defaults:\n  &m <<: {mode: image}\nenvironments:\n  prod: {env: {*m : {A: ~, B: two}}}\n")
	if err == nil {
		if tg := f.environments["prod"]; tg.Env["B"] == "two" && !tg.nulls["env.A"] {
			_, set := tg.Env["A"]
			t.Errorf("A: ~ under an alias of <<: env %q (A set: %v), nulls %v: the pairs are merged, and A is not removed", tg.Env, set, tg.nulls)
		}
	}
	for name, config := range map[string]string{
		"an env":       "defaults:\n  &m <<: {mode: image}\nenvironments:\n  prod: {env: {*m : {~: x}, B: two}}\n",
		"environments": "defaults:\n  &m <<: {mode: image}\nenvironments:\n  prod: {}\n  *m : {~: {mode: image}}\n",
		"instances":    "defaults:\n  &m <<: {mode: image}\ninstances:\n  *m : {~: {env: {A: b}}}\nenvironments:\n  prod: {}\n",
	} {
		if _, err := parse(config); err == nil {
			t.Errorf("a null key under an alias of <<, in %s: read without a word, the key and what it holds dropped", name)
		}
	}
}

// BUG (review round 3): a scalar tagged !!binary is checked as its text and decoded as what
// the text encodes, so the check of an inherit: item passes a name it never saw. The item
// Q09NUE9TRV9GSUxF is a variable's name to the check, and decodes to COMPOSE_FILE, a name a
// tool on the host reads itself, which inherit: refuses in place; UEFUSCBY decodes to
// "PATH X", no variable's name. The tree is written out for aliases and merges alone: a tag
// that makes a scalar's value another than its text is left for each check to miss.
func TestConfigBinaryScalarIsCheckedAsItDecodes(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ item, decoded string }{
		"a tool's variable":     {"Q09NUE9TRV9GSUxF", "COMPOSE_FILE"},
		"no name of a variable": {"UEFUSCBY", "PATH X"},
	} {
		// The control: the name in place is refused.
		if _, err := parseConfigFile("config.yaml", []byte("project: app\nenvironments:\n  prod: {inherit: [\""+c.decoded+"\"]}\n"), false); err == nil {
			t.Fatalf("%s: inherit: [%q] in place is read", name, c.decoded)
		}
		f, err := parseConfigFile("config.yaml", []byte("project: app\nenvironments:\n  prod: {inherit: [!!binary "+c.item+"]}\n"), false)
		if err != nil {
			continue
		}
		if in := f.environments["prod"].Inherit; len(in) != 1 || in[0] != c.item {
			t.Errorf("%s: inherit: [!!binary %s] passes its check and is read as %q", name, c.item, in)
		}
	}
	// A key alike: KEY: ~ removes KEY, and the same key tagged !!binary sets it empty, the
	// nulls naming the text and the env the name it encodes.
	f, err := parseConfigFile("config.yaml", []byte("project: app\nenvironments:\n  prod: {env: {!!binary S0VZ: ~}}\n"), false)
	if err == nil {
		tg := f.environments["prod"]
		if _, set := tg.Env["KEY"]; set && !tg.nulls["env.KEY"] {
			t.Errorf("env: {!!binary S0VZ: ~}: env %q, nulls %v: KEY set empty, its null read under another name", tg.Env, tg.nulls)
		}
	}
}

// BUG (review round 3): the bound counts the pairs a merge brings, never the pairs it reads.
// A mapping merged again and again (<<: [*m, *m, ...]) brings its keys once and has every one
// of them read at each merge after, so a short text costs keys times merges with nothing
// counted: 50,000 keys merged 50,000 times, 689 KB, took 38 s to write out, and 100,000 by
// 100,000, 1.4 MB, 3 min 27 s (2026-12-14, 2 CPUs), each a text the library refuses for its
// aliases. A project user's own config, up to 1 MiB, is read so by the deploy user's devopsy
// (a destroy's listing, SnapshotsRootIn). Telling a mapping merged twice apart would not
// bound it: mappings apart that hold the same keys are each read whole too.
func TestReadYAMLBoundsThePairsAMergeReads(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	b.WriteString("m: &m {")
	for i := range 1500 {
		fmt.Fprintf(&b, "k%d: 1, ", i)
	}
	b.WriteString("}\na: {<<: [" + strings.Repeat("*m, ", 1500) + "]}\n")
	if _, err := ReadYAML([]byte(b.String())); err == nil {
		t.Errorf("1500 keys merged 1500 times, %d pairs read past the bound of %d nodes: written out without a word", 1500*1500, maxYAMLNodes)
	}
}

// BUG (review round 3): a merge by alias of a list of mappings (<<: *l, l a list) is written
// out, where the library refuses it as it refuses any merge of what is no mapping written in
// place: ReadYAML reads the alias as its list before it tells what the merge names, so it
// takes a text the library's own decode refuses.
func TestReadYAMLMergeByAliasOfAListOfMappings(t *testing.T) {
	t.Parallel()
	const text = "l: &l [{A: one}]\na: {<<: *l}\n"
	var v any
	if err := yaml.Unmarshal([]byte(text), &v); err == nil {
		t.Fatalf("the library's own decode takes it: %v", v)
	}
	if _, err := ReadYAML([]byte(text)); err == nil {
		t.Errorf("<<: *l, l a list of mappings: written out, where the library refuses it")
	}
}
