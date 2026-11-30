package report

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// Review opus2r, bug: Words, which Sayf and every detail built from an error use, says a
// wrapped Said as "as said above" alone, dropping its wrapper's own words ("docker inspect:"),
// while SayErr since f527bab keeps them: one error, said two ways by the two helpers.
func TestWordsKeepsAWrappersWords(t *testing.T) {
	t.Parallel()
	said := &Said{Lines: "devopsy: error: refused", Err: errors.New("exit status 2")}
	var out bytes.Buffer
	l := New(&out, false, 0)
	if got, want := l.Words(fmt.Errorf("docker inspect: %w", said)), "docker inspect: as said above"; got != want {
		t.Errorf("Words: %q, want %q", got, want)
	}
	out.Reset()
	l.Sayf(WarnLevel, "could not list: %v", fmt.Errorf("docker inspect: %w", said))
	if want := "devopsy: error: refused\ndevopsy: warning: could not list: docker inspect: as said above\n"; out.String() != want {
		t.Errorf("Sayf:\n%s\nwant:\n%s", out.String(), want)
	}
}

// Review opus2r, bug: a Said with no lines (the door exiting 2, doorAskRefused, with nothing on
// its stderr: a Go panic's exit is 2 too) wrapped is said "as said above" with nothing said
// above, the words glued to the wrapper's ("as said abovethe door: ..."), since
// strings.Replace of an empty string inserts at the start.
func TestSayErrEmptySaidSaysNoAbove(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	New(&out, false, 0).Fail(fmt.Errorf("the door: %w: nothing changed", &Said{Err: errors.New("exit status 2")}))
	if strings.Contains(out.String(), "as said above") || !strings.Contains(out.String(), "the door") {
		t.Errorf("an empty Said wrapped:\n%s", out.String())
	}
}
