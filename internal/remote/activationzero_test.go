package remote

import "testing"

// Review finding (not fixed yet): an activation built without a kind is a release. The kinds
// count from iota, so kindRelease is activationKind's zero value, and an activation whose kind
// was never set (a new constructor, or a test building one, which may not name a kind outside
// activationkind.go) gets a release's answer at every byKind, silently, where byKind panics on
// any other value that is no kind (kindByWord's -1). Every kind is set by its constructor, so
// a kind left unset must answer for none.
func TestActivationKindUnsetAnswersForNone(t *testing.T) {
	t.Parallel()
	var a activation
	defer func() {
		if recover() == nil {
			t.Errorf("an activation with no kind set answers as a %q: the zero value is a kind, so a kind left unset is a release's", a.kind.word())
		}
	}()
	_ = a.kind.word()
}
