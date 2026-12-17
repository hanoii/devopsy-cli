package main

import (
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// A --vars edit through a session writes its one line on the environment, or its level's for
// --vars-project, naming its keys and never a value; a read writes a read line, shown for get
// and list --show, a masked list and a shown one two keys of the counter, a get and a list
// --show one.
func TestActivityOfVars(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	last := func(args ...string) activity.Line {
		t.Helper()
		before := len(activityLines(t, host))
		out, code := s.run([]string{"LOG_LEVEL=s3cret-level"}, args...)
		ls := activityLines(t, host)[before:]
		if code != 0 || len(ls) == 0 {
			t.Fatalf("%v (%d): lines %+v\n%s", args, code, ls, out)
		}
		return ls[len(ls)-1]
	}
	if l := last("@prod", "--vars", "set", "LOG_LEVEL"); l.Kind != activity.KindVarsSet || l.Phase != activity.PhaseEnd || l.Result != activity.ResultOK || l.Env != "shop/prod" || strings.Join(l.Changed, " ") != "LOG_LEVEL" {
		t.Errorf("--vars set's line: %+v", l)
	}
	if l := last("@prod", "--vars", "set", "LOG_LEVEL"); len(l.Changed) != 0 || strings.Join(l.Same, " ") != "LOG_LEVEL" || l.Msg != "nothing changed: LOG_LEVEL left as it was" {
		t.Errorf("--vars set again's line: %+v", l)
	}
	if l := last("@prod", "--vars-project", "set", "LOG_LEVEL"); l.Kind != activity.KindVarsSet || l.Env != "shop/" {
		t.Errorf("--vars-project set's line: %+v", l)
	}
	for _, c := range []struct {
		args  []string
		shown bool
	}{{[]string{"--vars"}, false}, {[]string{"--vars", "get", "LOG_LEVEL"}, true}} {
		l := last(append([]string{"@prod"}, c.args...)...)
		if l.Kind != activity.KindRead || l.What != activity.ReadVars || l.Env != "shop/prod" || l.Shown != c.shown {
			t.Errorf("%v's read: %+v", c.args, l)
		}
	}
	before := len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--vars", "list", "--show"); code != 0 || len(activityLines(t, host)) != before {
		t.Errorf("list --show after a get in the hour (%d): %+v\n%s", code, activityLines(t, host)[before:], out)
	}
	if l := last("@prod", "--vars", "unset", "LOG_LEVEL", "NO_KEY"); l.Kind != activity.KindVarsUnset || strings.Join(l.Changed, " ") != "LOG_LEVEL" || strings.Join(l.Same, " ") != "NO_KEY" {
		t.Errorf("--vars unset's line: %+v", l)
	}
	if strings.Contains(readString(host+activity.Path), "s3cret") {
		t.Error("a value in the log")
	}
}
