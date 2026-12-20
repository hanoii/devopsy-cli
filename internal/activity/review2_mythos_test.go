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
// Found in review 2, fixed: Formed ranged over Forms, a map, so a list's form and its count's
// ran in either order, and shrink added a list it dropped to a count already at its form's most.
// Formed now runs in one order (formOrder), and list and shrink count through addCounted.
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
// Found in review 2, fixed: ServiceName took no name that starts with "_", "." or "-", each of
// which compose takes, so a release that left a service _db down ended with no service named.
// It is now compose's pattern; --forward keeps its own check (forwardService).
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

// Steps holds every step a formed end can carry (TestStepsAreWhatAFormedEndNames): the scripts'
// and the Go operations' a project user's devopsy asks the door to write, whose claims are
// formed. A Go operation's own end is written unformed, so a step it names by a word of its own
// may be off the list only in an operation no claim carries (the server's --gc, a project
// user's add, removal and destroy, each NeverAsked); one named in any other operation would be
// dropped from its claim.
//
// Found in review 2: the list's comment and rule promised every step a Go operation names, which
// it never held; the promise is narrowed to what a formed end carries.
func TestReview2MythosStepsAreEveryStepAGoOperationNames(t *testing.T) {
	t.Parallel()
	// The operations no claim carries, by the file that names their steps.
	unasked := map[string][]string{
		"cmd/devopsy/gc.go":           {KindGC},
		"cmd/devopsy/projectusers.go": {KindProjectUserAdd, KindProjectUserRemove},
		"cmd/devopsy/userdestroy.go":  {KindProjectUserDestroy},
	}
	for file, kinds := range unasked {
		for _, k := range kinds {
			if !slices.Contains(NeverAsked, k) {
				t.Errorf("%s names steps off Steps, but its kind %s is asked by a project user", file, k)
			}
		}
	}
	found := 0
	for _, f := range sources.Go(t, false) {
		var named []string
		for _, m := range goStepSites.FindAllSubmatch(f.Data, -1) {
			for _, g := range m[1:] {
				if len(g) > 0 {
					named = append(named, string(g))
				}
			}
		}
		for _, m := range goStepLists.FindAllSubmatch(f.Data, -1) {
			for _, w := range strings.Split(string(m[1]), ",") {
				named = append(named, strings.Trim(strings.TrimSpace(w), `"`))
			}
		}
		found += len(named)
		for _, step := range named {
			if _, ok := unasked[f.Path]; !ok && !Fits("step", step) {
				t.Errorf("%s names step %q, off Steps, in an operation a claim may carry", f.Path, step)
			}
		}
	}
	if found < 5 {
		t.Fatalf("the Go operations' steps found: %d, the sites moved", found)
	}
}
