package remote

import (
	"fmt"

	"go.yaml.in/yaml/v3"
)

// maxYAMLNodes bounds a YAML document written out (ReadYAML), in nodes, and the pairs its
// merges read: past it the text is refused, read by nothing. A config has hundreds of nodes,
// and a few aliases one inside the other make millions of a short text, which the decoding
// that follows would walk one by one, as a list of merges naming one mapping again and again
// has every pair of it read each time.
const maxYAMLNodes = 1 << 20

// ReadYAML is the root node of data's first YAML document written out, nil for a text with no
// document: no node under it is an alias (*name) and no mapping holds a merge key (<<), each
// alias being the node its anchor is on and each merge the pairs it brings, as a decode reads
// them. Whatever checks a node's kind, tag, value or keys before decoding it reads the text
// through this, at any depth: on the nodes as written, an alias has its anchor's name for a
// value and no kind or keys of its own, and a merged key is no key of its mapping, so a check
// would pass what the decode then reads otherwise.
//
// A merge keeps the decoder's precedence: a mapping's own keys win wherever its << is
// written, then its merges in the order written, the first of a list first, each merged
// mapping written out the same way before it is brought. Keys are told by their text, as
// names, where the decoder tells them by what each decodes to, another way for each type
// decoded into. The two part only for a key that is no string as written: an own key wins
// here over a merged one of the same text in every decode (1 over 1, "1" over 1), and keys
// of two texts are two keys (0x1 and 1), which a decode into anything reads as one, the
// merged value last. A key written as an alias of a << is a key named <<, as the decoder
// reads it, and a key named << a merge brings is dropped, as the decoder holds the merge
// key itself among the keys.
//
// The nodes are shared, never copied, so the tree takes no more room than the text. It is
// refused past maxYAMLNodes (the decoder's own bound counts aliases, and none is left for
// it), and in the decoder's words for each, an anchor that holds itself, a merge of what is
// no mapping (a list by alias among them), a second << in one mapping (a key named << beside
// the merge key too) and a merged mapping that holds a key twice. It may refuse a text the
// decoder takes: past its own bound, for a key a mapping holds both in place and by alias,
// and for any of these under a pair a merge then drops. A scalar tagged !!binary is refused
// too (errBinary): it decodes to what its text encodes, so a check of the text would pass
// another value than the one read.
func ReadYAML(data []byte) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 {
		return nil, nil
	}
	w := writtenOut{out: map[*yaml.Node]*yaml.Node{}, open: map[*yaml.Node]bool{}, sizes: map[*yaml.Node]int{}, named: map[*yaml.Node]*yaml.Node{}, unique: map[*yaml.Node]bool{}}
	root, err := w.node(doc.Content[0])
	if err != nil {
		return nil, err
	}
	if w.size(root) > maxYAMLNodes {
		return nil, errTooManyNodes
	}
	return root, nil
}

// errTooManyNodes is ReadYAML's refusal of a text past maxYAMLNodes.
var errTooManyNodes = fmt.Errorf("yaml: too large: more than %d nodes once aliases (*name) and merges (<<) are expanded", maxYAMLNodes)

// errBinary is ReadYAML's refusal of a node tagged !!binary, n, a value or a key.
func errBinary(n *yaml.Node) error {
	return fmt.Errorf("yaml: line %d: !!binary is not accepted: write the decoded value, without the tag", n.Line)
}

// errTwice is the decoder's refusal of a key a mapping holds twice, again and first.
func errTwice(again, first *yaml.Node) error {
	return fmt.Errorf("yaml: line %d: mapping key %q already defined at line %d", again.Line, again.Value, first.Line)
}

// errMergeWants is the decoder's refusal of a merge of what is no mapping, at the merge key.
func errMergeWants(key *yaml.Node) error {
	return fmt.Errorf("yaml: line %d: map merge requires map or sequence of maps as the value", key.Line)
}

// writtenOut is one ReadYAML's pass: each node read and what stands for it (out), the nodes
// it is inside of (open), each node's size written out (sizes), the key named << standing
// for each anchored << a key is an alias of (named), the merged mappings found to hold no
// key twice (unique) and the pairs its merges read so far (read).
type writtenOut struct {
	out    map[*yaml.Node]*yaml.Node
	open   map[*yaml.Node]bool
	sizes  map[*yaml.Node]int
	named  map[*yaml.Node]*yaml.Node
	unique map[*yaml.Node]bool
	read   int
}

// node is what stands for n: the node an alias's anchor is on, else n itself with its own
// nodes replaced alike and, for a mapping, its merges brought (mapping). A node is read
// once, whatever names it.
func (w *writtenOut) node(n *yaml.Node) (*yaml.Node, error) {
	if to, ok := w.out[n]; ok {
		return to, nil
	}
	if n.Kind == yaml.AliasNode && n.Alias != nil {
		if w.open[n.Alias] {
			return nil, fmt.Errorf("yaml: line %d: anchor '%s' value contains itself", n.Line, n.Value)
		}
		to, err := w.node(n.Alias)
		if err != nil {
			return nil, err
		}
		w.out[n] = to
		return to, nil
	}
	if n.Tag != "" && n.ShortTag() == "!!binary" {
		return nil, errBinary(n)
	}
	w.open[n] = true
	defer delete(w.open, n)
	if n.Kind == yaml.MappingNode {
		if err := w.mapping(n); err != nil {
			return nil, err
		}
	} else {
		for i, c := range n.Content {
			to, err := w.node(c)
			if err != nil {
				return nil, err
			}
			n.Content[i] = to
		}
	}
	w.out[n] = n
	return n, nil
}

// mapping writes the mapping n's own nodes out and brings its merge (merge). What the decoder
// tells on the nodes as written is told before an alias becomes its anchor's node: the merge
// key (a key written as an alias of a << is a key named <<, namedMerge), a key named <<
// beside it, which is one key twice, and a merge by alias of what is no mapping, a list of
// mappings included, which only a list written in place may be.
func (w *writtenOut) mapping(n *yaml.Node) error {
	at, named := -1, -1
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i]
		if k.Kind != yaml.ScalarNode || k.Value != "<<" {
			continue
		}
		first := max(at, named)
		if isMergeKey(k) {
			at = i
		} else {
			named = i
		}
		if first >= 0 && at >= 0 {
			return errTwice(k, n.Content[first])
		}
	}
	if at >= 0 {
		if from := n.Content[at+1]; from.Kind == yaml.AliasNode && from.Alias != nil && from.Alias.Kind != yaml.MappingNode {
			return errMergeWants(n.Content[at])
		}
	}
	for i, c := range n.Content {
		to, err := w.node(c)
		if err != nil {
			return err
		}
		if i%2 == 0 && c.Kind == yaml.AliasNode && isMergeKey(to) {
			to = w.namedMerge(to, c)
		}
		n.Content[i] = to
	}
	if at < 0 {
		return nil
	}
	return w.merge(n, at)
}

// isMergeKey says whether k, a mapping's key as written, is a merge key, as the decoder tells
// one: a plain << (quoted, it is a key named <<).
func isMergeKey(k *yaml.Node) bool {
	return k.Kind == yaml.ScalarNode && k.Value == "<<" && (k.Tag == "" || k.Tag == "!" || k.Tag == "!!merge" || k.Tag == "tag:yaml.org,2002:merge")
}

// namedMerge is the key named << that stands for anchored, a plain << a key is written as an
// alias of (at): a string, which no decode of the tree takes for a merge key.
func (w *writtenOut) namedMerge(anchored, at *yaml.Node) *yaml.Node {
	if k, ok := w.named[anchored]; ok {
		return k
	}
	k := &yaml.Node{Kind: yaml.ScalarNode, Style: yaml.DoubleQuotedStyle, Tag: "!!str", Value: "<<", Line: at.Line, Column: at.Column}
	w.named[anchored] = k
	return k
}

// merge replaces the merge key at n.Content[at] and its value, a mapping or a list of
// mappings, written out already, by the pairs they bring: n's own pairs first, then each
// merged mapping's whose key n does not hold yet, in the order written. Keys are told by
// their text (ReadYAML), and << is held from the start, as the decoder holds the merge key.
// Every pair read counts against maxYAMLNodes, brought or not.
func (w *writtenOut) merge(n *yaml.Node, at int) error {
	from := n.Content[at+1]
	maps := []*yaml.Node{from}
	if from.Kind == yaml.SequenceNode {
		maps = from.Content
	}
	pairs := make([]*yaml.Node, 0, len(n.Content)-2)
	pairs = append(pairs, n.Content[:at]...)
	pairs = append(pairs, n.Content[at+2:]...)
	held := map[string]bool{"<<": true}
	for i := 0; i+1 < len(pairs); i += 2 {
		if k := pairs[i]; k.Kind == yaml.ScalarNode {
			held[k.Value] = true
		}
	}
	for _, m := range maps {
		if m.Kind != yaml.MappingNode {
			return errMergeWants(n.Content[at])
		}
		if err := w.holdsNoKeyTwice(m); err != nil {
			return err
		}
		// m's keys are held once all of them are read: none of them is twice in m.
		var keys []string
		for i := 0; i+1 < len(m.Content); i += 2 {
			if w.read++; w.read > maxYAMLNodes {
				return errTooManyNodes
			}
			k := m.Content[i]
			if k.Kind == yaml.ScalarNode {
				if held[k.Value] {
					continue
				}
				keys = append(keys, k.Value)
			}
			pairs = append(pairs, k, m.Content[i+1])
		}
		for _, k := range keys {
			held[k] = true
		}
	}
	n.Content = pairs
	return nil
}

// holdsNoKeyTwice refuses a merged mapping m, written out, that holds a key twice, as the
// decoder does where it reads m: the pairs a merge drops would take the second with them.
func (w *writtenOut) holdsNoKeyTwice(m *yaml.Node) error {
	if w.unique[m] {
		return nil
	}
	first := make(map[string]*yaml.Node, len(m.Content)/2)
	for i := 0; i+1 < len(m.Content); i += 2 {
		k := m.Content[i]
		if k.Kind != yaml.ScalarNode {
			continue
		}
		if f, ok := first[k.Value]; ok {
			return errTwice(k, f)
		}
		first[k.Value] = k
	}
	w.unique[m] = true
	return nil
}

// size is the nodes of n written out, each counted wherever it stands, and maxYAMLNodes+1
// for any more.
func (w *writtenOut) size(n *yaml.Node) int {
	if s, ok := w.sizes[n]; ok {
		return s
	}
	s := 1
	for _, c := range n.Content {
		if s += w.size(c); s > maxYAMLNodes {
			s = maxYAMLNodes + 1
			break
		}
	}
	w.sizes[n] = s
	return s
}

// DecodeYAML decodes data's first YAML document into out through ReadYAML, a text with no
// document leaving out as it is: for a decode whose result holds nodes (yaml.Node), which a
// plain yaml.Unmarshal would hand over as written.
func DecodeYAML(data []byte, out any) error {
	root, err := ReadYAML(data)
	if err != nil || root == nil {
		return err
	}
	return root.Decode(out)
}
