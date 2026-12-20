package activity

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/compose-spec/compose-go/v2/schema"

	"github.com/hanoii/devopsy-cli/internal/sources"
)

// One ask is one line, each field in its form: a list past MaxList keeps its first names and
// counts the rest in its count, and the count stays within its own form (listCount) whatever
// order the forms are applied in, in the line the door then writes too (Encode at MaxDoorLine,
// whose cuts count a list they drop).
//
// Found in review 2 (a bug, kept failing until fixed): Formed ranges over Forms, a map, so a
// list's form and its count's run in either order, and the same ask is built with a count of 0
// (the list's form first, then the count's, which drops what the list added) or with one past
// its form (the count's first); and shrink adds a list it drops to a count already at its
// form's most. Either way a line the door wrote holds a field off its form, and one ask is two
// lines.
func TestReview2MythosOneAskIsOneLineWhateverTheFormsOrder(t *testing.T) {
	t.Parallel()
	names := make([]string, MaxList+5)
	for i := range names {
		names[i] = fmt.Sprintf("v%d", i)
	}
	for _, c := range []struct {
		name  string
		ask   Line
		count func(Line) int
	}{
		{"changed and more", Line{Kind: KindPruned, Phase: PhaseNote, Env: "shop/prod", Changed: names, More: listCount}, func(l Line) int { return l.More }},
		{"same and same_more", Line{Kind: KindVarsSet, Phase: PhaseEnd, Result: ResultOK, Env: "shop/", Same: names, SameMore: listCount}, func(l Line) int { return l.SameMore }},
		{"down and downmore", Line{Kind: KindLeftDown, Phase: PhaseNote, Env: "shop/prod", Down: names, DownMore: listCount}, func(l Line) int { return l.DownMore }},
	} {
		var counts []int
		for range 300 {
			l, err := Claimed(c.ask, "shop")
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if n := c.count(l); !slices.Contains(counts, n) {
				counts = append(counts, n)
			}
		}
		slices.Sort(counts)
		if len(counts) != 1 || counts[0] < 0 || counts[0] > listCount {
			t.Errorf("%s: one ask claimed 300 times counts %v more, want one count, within %d", c.name, counts, listCount)
		}
	}
	// A line past the door's cap: its list is dropped and counted (shrink), within the count's form.
	long := make([]string, MaxList)
	for i := range long {
		long[i] = fmt.Sprintf("v%02d", i) + strings.Repeat("x", wordMax-3)
	}
	l, err := Claimed(Line{Kind: KindPruned, Phase: PhaseNote, Env: "shop/prod", Changed: long, More: listCount}, "shop")
	if err != nil || len(l.Changed) != MaxList || l.More != listCount {
		t.Fatalf("a list of MaxList names and a count at its most: %d names, %d more, %v", len(l.Changed), l.More, err)
	}
	b, err := Encode(l, time.Now(), MaxDoorLine)
	var got Line
	if err != nil || json.Unmarshal(b, &got) != nil {
		t.Fatalf("the door's line: %v\n%s", err, b)
	}
	if got.More < 0 || got.More > listCount {
		t.Errorf("the door's line counts %d more, past its form (%d):\n%s", got.More, listCount, b)
	}
}

// A line's service, down and role take a service's name as compose takes one, by compose's own
// schema (the pattern of a service's key), no more and no less: what a release left down is
// named by the names compose gave the script.
//
// Found in review 2 (a bug, kept failing until fixed): ServiceName takes no name that starts
// with "_", "." or "-", each of which compose takes, and the writer now holds a deploy user's
// own lines to it (Formed in --activity-write's end and note, where main kept down as given): a
// release that left a service _db down ends with no service named, its left-down note's words
// " did not start again".
func TestReview2MythosAServicesNameIsComposes(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"web", "db-1", "9lives", "a.b", "Web_2", "_db", ".cache", "-x", "a b", "a/b", "a:b", "café"} {
		composes := schema.Validate(map[string]any{"services": map[string]any{name: map[string]any{"image": "busybox:1.37"}}}) == nil
		if got := Fits("service", name); got != composes {
			t.Errorf("service %q: the form takes it %v, compose %v", name, got, composes)
		}
		l := Formed(Line{Kind: KindLeftDown, Phase: PhaseNote, Env: "shop/prod", Down: []string{name}})
		if got := slices.Contains(l.Down, name); got != composes {
			t.Errorf("down %q: the form keeps it %v, compose takes it %v", name, got, composes)
		}
	}
}

// goStepSites are where a Go operation names the step its failed end carries (goOp.phase, which
// resultOf makes its end's step) by a word of its own, no phase constant: an assignment, a
// --gc's phase, a removal's part gone (wentPart); goStepLists the lists of such words (a
// destroy's userDestroyStepIDs).
var (
	goStepSites = regexp.MustCompile(`\.phase = (?:true, )?"([a-z-]+)"|\.phase\("([a-z-]+)"\)|\bwentPart\([A-Za-z.]+, "([a-z-]+)"\)`)
	goStepLists = regexp.MustCompile(`\buserDestroyStepIDs = \[\]string\{([^}\n]*)\}`)
)

// Steps is every step an end names, as its comment and the area's rule say (a step off the list
// is dropped by Formed, and Fits takes no other): a Go operation's too, whichever way it names it.
//
// Found in review 2 (a bug, kept failing until fixed): Steps holds the scripts' steps and the
// Go operations' phase constants alone, and TestStepsAreWhatScriptsName finds no step named any
// other way, so the deploy user's own ends name steps the list has not (a --gc's build-cache, a
// project user's add's firewall or user, its destroy's names or host). Nothing drops them only
// because a Go operation's end is not formed yet: the list is not what it says, and the first
// Formed on such an end empties its step.
func TestReview2MythosStepsAreEveryStepAGoOperationNames(t *testing.T) {
	t.Parallel()
	var named []string
	add := func(step string) {
		if step != "" && !slices.Contains(named, step) {
			named = append(named, step)
		}
	}
	for _, f := range sources.Go(t, false) {
		for _, m := range goStepSites.FindAllSubmatch(f.Data, -1) {
			for _, g := range m[1:] {
				add(string(g))
			}
		}
		for _, m := range goStepLists.FindAllSubmatch(f.Data, -1) {
			for _, w := range strings.Split(string(m[1]), ",") {
				add(strings.Trim(strings.TrimSpace(w), `"`))
			}
		}
	}
	if len(named) < 5 {
		t.Fatalf("the Go operations' steps found: %v, the sites moved", named)
	}
	slices.Sort(named)
	var missing []string
	for _, step := range named {
		if !Fits("step", step) {
			missing = append(missing, step)
		}
	}
	if len(missing) > 0 {
		t.Errorf("steps a Go operation's end names that Steps has not: %v", missing)
	}
}
