package door

import (
	"slices"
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
