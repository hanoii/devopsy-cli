package report

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// Review opus3r: a Failure's cause (Failure.Err) is said once, after its details, when its
// message does not hold it; a Wrapf's, whose message holds it, is not said again; a Wrapf's
// fixes come before the caller's (more); a Said under a Failure's Err passes its lines on once,
// the cause's detail "as said above". 875c1a5 added Failure.Err and Wrapf with no test of what
// SayErr makes of them.
func TestFailureErrSaidOnce(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	l := New(&out, false, 0)
	l.Fail(&Failure{Msg: "W0010: the record cannot be read", Details: []string{"first"}, Err: errors.New("the file holds none")})
	if want := "devopsy: error: W0010: the record cannot be read\ndevopsy: | first\ndevopsy: | the file holds none\n"; out.String() != want {
		t.Errorf("a Failure's Err:\n%s\nwant:\n%s", out.String(), want)
	}
	out.Reset()
	l.Fail(Wrapf([]Remedy{Fix("own fix")}, "removed x's keys, but %w", errors.New("its processes could not be ended")), Fix("caller's fix"))
	if want := "devopsy: error: removed x's keys, but its processes could not be ended\ndevopsy: | to fix it, do one of these:\ndevopsy: | 1. own fix\ndevopsy: | 2. caller's fix\n"; out.String() != want {
		t.Errorf("a Wrapf:\n%s\nwant:\n%s", out.String(), want)
	}
	out.Reset()
	said := &Said{Lines: "devopsy: error: refused", Err: errors.New("exit status 2")}
	l.Fail(&Failure{Msg: "the door's settings do not read", Err: said})
	if want := "devopsy: error: refused\ndevopsy: error: the door's settings do not read\ndevopsy: | as said above\n"; out.String() != want {
		t.Errorf("a Said under a Failure's Err:\n%s\nwant:\n%s", out.String(), want)
	}
	out.Reset()
	l.Fail(Wrapf(nil, "%w: nothing pruned", said))
	if want := "devopsy: error: refused\ndevopsy: error: as said above: nothing pruned\n"; out.String() != want {
		t.Errorf("a Said under a Wrapf:\n%s\nwant:\n%s", out.String(), want)
	}
}

// Review opus3r, bug (latent): a Failure whose message is a Said's lines alone (Wrapf with "%w",
// as applySetup's said is) is taken for "those lines alone" by SayErr, which returns after
// passing them on: the Failure's own fixes and details, and the caller's (more), are never
// said. Since 875c1a5 a Failure can carry a Said (Failure.Unwrap); applySetup's
// report.Wrapf(nil, "%w", err) then adds a hint and a detail of its own. Fix at the cause:
// return early only when nothing else (details, remedies, more, Also) is left to say.
func TestWrapfOfASaidKeepsItsFixes(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	said := &Said{Lines: "devopsy: error: refused", Err: errors.New("exit status 2")}
	f := Wrapf([]Remedy{Hint("what Docker said, as root:", "journalctl -u docker.service")}, "%w", said)
	f.Details = []string{"nothing was flagged for a reboot"}
	New(&out, false, 0).Fail(f)
	if !strings.Contains(out.String(), "journalctl -u docker.service") || !strings.Contains(out.String(), "nothing was flagged for a reboot") {
		t.Errorf("a Wrapf of a Said lost its own fixes and details:\n%s", out.String())
	}
}
