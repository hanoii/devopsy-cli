package door

import (
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// A compose word's line names its flags by the table's names, never a value, and the services
// of the file it names: exec's and run's first word alone, the command's words past it never.
func TestComposeWords(t *testing.T) {
	t.Parallel()
	svc := func(s string) bool { return s == "web" || s == "db" }
	for _, c := range []struct {
		argv            []string
		flags, services []string
	}{
		{[]string{"up", "-d", "--wait-timeout", "30", "web", "db", "web"}, []string{"-d", "--wait-timeout"}, []string{"web", "db"}},
		{[]string{"down", "--volumes"}, []string{"--volumes"}, nil},
		{[]string{"exec", "-e", "db=1", "-T", "web", "db", "-d"}, []string{"-e", "-T"}, []string{"web"}},
		{[]string{"run", "--rm", "nope", "web"}, []string{"--rm"}, nil},
		{[]string{"restart", "-t=5", "nope", "db"}, []string{"-t"}, []string{"db"}},
	} {
		flags, services := ComposeWords(c.argv, svc)
		if !slices.Equal(flags, c.flags) || !slices.Equal(services, c.services) {
			t.Errorf("%q: flags %q, services %q; want %q, %q", c.argv, flags, services, c.flags, c.services)
		}
	}
}

// Every action the door serves that writes a line is classed once in activity's table, as one
// that starts or one that stops: compose's verbs but the reads, every request's class and every
// util container's form but the reads. One no entry names is a start (refused when its line is
// not taken), so a verb or a form added with no entry fails here rather than be let through.
func TestEveryActionIsClassed(t *testing.T) {
	t.Parallel()
	var lines []activity.Line
	for v := range Verbs {
		if !slices.Contains(ReadVerbs, v) {
			lines = append(lines, activity.Line{Kind: activity.KindCompose, Verb: v})
		}
	}
	for _, f := range forms(Known{}) {
		if !slices.Contains(activity.DoorReadForms, f.name) {
			lines = append(lines, activity.Line{Kind: activity.KindDoorRequest, What: activity.DoorFormClass(f.name)})
		}
	}
	for _, c := range []string{activity.DoorRemoved, activity.DoorImageRemoved, activity.DoorClaimsDropped, activity.DoorVolumeMade,
		activity.DoorHoldTagged, activity.DoorUtilBuilt, activity.DoorRelay, activity.DoorServed, activity.DoorStream, activity.DoorFormClass("removal")} {
		lines = append(lines, activity.Line{Kind: activity.KindDoorRequest, What: c})
	}
	lines = append(lines, activity.Line{Kind: activity.KindImageFetch}, activity.Line{Kind: activity.KindSyncKeyAdded})
	for _, l := range lines {
		if !activity.DoorClassed(l) {
			t.Errorf("not classed as a start or a stop: %s %s%s", l.Kind, l.Verb, l.What)
		}
	}
	if activity.DoorGateOf(activity.Line{Kind: activity.KindCompose, Verb: "frobnicate"}) != activity.DoorStarts {
		t.Error("an action no entry names is not taken as a start")
	}
}

// Every spelling of a stop's, a down's, an rm's and a kill's flags the door takes (CheckVerb: each
// flag alone, a value after it or after its "=", any order, a cluster the table names) is classed
// as compose would run it, by the line its site writes (ComposeWords) and the gate
// (activity.DoorGateOf): a time typed on a stop or a down, a kill's signal, and an rm that stops
// under a file whose service holds a pre_stop hook are starts; the rest, with no hook, stops. A
// spelling the door does not take (a cluster it does not name, a long form it does not list, a
// value glued to a short flag) is refused before any line.
func TestEverySpellingOfAStopIsClassed(t *testing.T) {
	t.Parallel()
	// Each flag of a verb spelled as the door takes it: alone, its value after it, or after "=".
	spell := func(verb, flag string) [][]string {
		if Verbs[verb][flag] == 0 {
			return [][]string{{flag}}
		}
		return [][]string{{flag, "5"}, {flag + "=5"}, {flag, "-1"}, {flag + "=-1"}}
	}
	starts := func(verb string, flags []string, hook bool) bool {
		has := func(fs ...string) bool {
			return slices.ContainsFunc(flags, func(f string) bool { return slices.Contains(fs, f) })
		}
		switch verb {
		case "stop", "down":
			return hook || has("-t", "--timeout")
		case "rm":
			return hook && has("-s", "-fs", "-fsv")
		case "kill":
			return has("-s")
		}
		return true
	}
	for _, verb := range []string{"stop", "down", "rm", "kill"} {
		var names []string
		for f := range Verbs[verb] {
			names = append(names, f)
		}
		slices.Sort(names)
		// Every flag alone, every pair in both orders.
		var argvs [][]string
		for _, a := range names {
			for _, sa := range spell(verb, a) {
				argvs = append(argvs, append([]string{verb}, sa...))
				for _, b := range names {
					if a == b {
						continue
					}
					for _, sb := range spell(verb, b) {
						argvs = append(argvs, slices.Concat([]string{verb}, sa, sb))
					}
				}
			}
		}
		argvs = append(argvs, []string{verb})
		for _, argv := range argvs {
			if err := testPolicy.CheckVerb(argv); err != nil {
				if strings.Contains(err.Error(), "--rmi takes only local") {
					continue
				}
				t.Errorf("%q refused: %v", argv, err)
				continue
			}
			flags, _ := ComposeWords(argv, func(string) bool { return false })
			for _, hook := range []bool{false, true} {
				l := activity.Line{Kind: activity.KindCompose, Verb: verb, Flags: flags}
				var facts []string
				if hook {
					facts = append(facts, activity.DoorPreStop)
				}
				got := activity.DoorGateOf(l, facts...) == activity.DoorStarts
				if want := starts(verb, flags, hook); got != want {
					t.Errorf("%q, a hook %v: classed a start %v, want %v", argv, hook, got, want)
				}
			}
		}
	}
	// Spellings compose takes that the door does not: refused, so no line and no gate.
	for _, argv := range [][]string{
		{"rm", "-sf"}, {"rm", "-vs"}, {"rm", "-sv"}, {"rm", "-vfs"}, {"rm", "--stop"}, {"rm", "-s=true"}, {"rm", "--force"},
		{"stop", "-t5"}, {"stop", "--time", "5"}, {"down", "-vt", "5"}, {"down", "-t5"},
		{"kill", "--signal", "HUP"}, {"kill", "-sHUP"}, {"kill", "--signal=HUP"},
	} {
		if err := testPolicy.CheckVerb(argv); err == nil {
			t.Errorf("%q taken, whose stop the table does not class", argv)
		}
	}
}
