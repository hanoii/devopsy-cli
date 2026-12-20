package activity

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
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
