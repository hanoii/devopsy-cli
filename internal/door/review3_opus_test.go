package door

import (
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Review 3 (Opus): every spelling of a stop's, a down's, an rm's and a kill's flags the door
// takes (CheckVerb: each flag alone, a value after it or after its "=", any order, a cluster
// the table names) is classed as compose would run it, by the line its site writes
// (ComposeWords) and the gate (activity.DoorGateOf): a time typed on a stop or a down, a kill's
// signal, and an rm that stops under a file whose service holds a pre_stop hook are starts; the
// rest, with no hook, stops. A spelling the door does not take (a cluster it does not name, a
// long form it does not list, a value glued to a short flag) is refused before any line.
func TestReview3OpusEverySpellingOfAStopIsClassed(t *testing.T) {
	t.Parallel()
	// Each flag of a verb spelled as the door takes it: alone, its value after it, or after "=".
	spell := func(verb, flag string) [][]string {
		if Verbs[verb][flag] == 0 {
			return [][]string{{flag}}
		}
		return [][]string{{flag, "5"}, {flag + "=5"}, {flag, "-1"}, {flag + "=-1"}}
	}
	starts := func(verb string, flags []string, hook bool) bool {
		has := func(fs ...string) bool { return slices.ContainsFunc(flags, func(f string) bool { return slices.Contains(fs, f) }) }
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
