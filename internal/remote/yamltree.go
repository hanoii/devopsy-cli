package remote

import (
	"fmt"

	"go.yaml.in/yaml/v3"
)

// maxYAMLNodes bounds a YAML document written out (ReadYAML), in nodes, and the pairs its
// merges bring: past it the text is refused, read by nothing. A config has hundreds of nodes,
// and a few aliases one inside the other make millions of a short text, which the decoding
// that follows would walk one by one.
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
// mapping written out the same way before it is brought. The nodes are shared, never copied,
// so the tree takes no more room than the text, and it is refused past maxYAMLNodes
// (the decoder's own bound counts aliases, and none is left for it), as is an anchor that
// holds itself, a merge of what is no mapping, and a second << in one mapping, in the
// decoder's words for each.
func ReadYAML(data []byte) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 {
		return nil, nil
	}
	w := writtenOut{out: map[*yaml.Node]*yaml.Node{}, open: map[*yaml.Node]bool{}, sizes: map[*yaml.Node]int{}}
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
var errTooManyNodes = fmt.Errorf("yaml: the aliases (*name) and merges (<<), written out, make more than %d nodes", maxYAMLNodes)

// writtenOut is one ReadYAML's pass: each node read and what stands for it (out), the nodes
// it is inside of (open), each node's size written out (sizes) and the pairs its merges
// brought so far (brought).
type writtenOut struct {
	out     map[*yaml.Node]*yaml.Node
	open    map[*yaml.Node]bool
	sizes   map[*yaml.Node]int
	brought int
}

// node is what stands for n: the node an alias's anchor is on, else n itself with its own
// nodes replaced alike and, for a mapping, its merges brought (merge). A node is read once,
// whatever names it.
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
	w.open[n] = true
	defer delete(w.open, n)
	// A merge key is told as written, before an alias among the keys becomes its scalar: the
	// decoder takes a key written as an alias of << for a key named <<.
	var merges []int
	for i, c := range n.Content {
		if n.Kind == yaml.MappingNode && i%2 == 0 && isMergeKey(c) {
			merges = append(merges, i)
			continue
		}
		to, err := w.node(c)
		if err != nil {
			return nil, err
		}
		n.Content[i] = to
	}
	if len(merges) > 1 {
		return nil, fmt.Errorf("yaml: line %d: mapping key \"<<\" already defined at line %d", n.Content[merges[1]].Line, n.Content[merges[0]].Line)
	}
	if len(merges) == 1 {
		if err := w.merge(n, merges[0]); err != nil {
			return nil, err
		}
	}
	w.out[n] = n
	return n, nil
}

// isMergeKey says whether k, a mapping's key as written, is a merge key, as the decoder tells
// one: a plain << (quoted, it is a key named <<).
func isMergeKey(k *yaml.Node) bool {
	return k.Kind == yaml.ScalarNode && k.Value == "<<" && (k.Tag == "" || k.Tag == "!" || k.Tag == "!!merge" || k.Tag == "tag:yaml.org,2002:merge")
}

// merge replaces the merge key at n.Content[at] and its value, a mapping or a list of
// mappings, written out already, by the pairs they bring: n's own pairs first, then each
// merged mapping's whose key n does not hold yet, in the order written. Keys are told by
// their text, as a decode into names tells them.
func (w *writtenOut) merge(n *yaml.Node, at int) error {
	from := n.Content[at+1]
	maps := []*yaml.Node{from}
	if from.Kind == yaml.SequenceNode {
		maps = from.Content
	}
	pairs := make([]*yaml.Node, 0, len(n.Content)-2)
	pairs = append(pairs, n.Content[:at]...)
	pairs = append(pairs, n.Content[at+2:]...)
	held := map[string]bool{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if k := pairs[i]; k.Kind == yaml.ScalarNode {
			held[k.Value] = true
		}
	}
	for _, m := range maps {
		if m.Kind != yaml.MappingNode {
			return fmt.Errorf("yaml: line %d: map merge requires map or sequence of maps as the value", n.Content[at].Line)
		}
		// m's keys are held once all of them are brought: a key m itself writes twice
		// stays twice, for the decode to refuse as it does where m is written.
		var keys []string
		for i := 0; i+1 < len(m.Content); i += 2 {
			k := m.Content[i]
			if k.Kind == yaml.ScalarNode && held[k.Value] {
				continue
			}
			if w.brought++; w.brought > maxYAMLNodes {
				return errTooManyNodes
			}
			pairs = append(pairs, k, m.Content[i+1])
			if k.Kind == yaml.ScalarNode {
				keys = append(keys, k.Value)
			}
		}
		for _, k := range keys {
			held[k] = true
		}
	}
	n.Content = pairs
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
