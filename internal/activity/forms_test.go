package activity

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/compose-spec/compose-go/v2/schema"
	"github.com/hanoii/devopsy-cli/internal/sources"
)

// stepSites are where a script or a Go operation names an end's step: a script's phase
// (act_ph), a snapshot take's step, its phase its word (remote.SnapshotScript's step and
// stepOf), a step act_result or not_live names, a sync's (sync_step), a post-switch failure's
// (act_fs), a Go operation's phase constant, a step past the switch that starts what was stopped
// (startedStep's third argument).
var stepSites = regexp.MustCompile(`\bact_ph=([a-z]+)|\bstep(?:Of)?\("([a-z]+)"|\bact_result failed ([a-z]+)|\bsync_step=([a-z]+)|\bact_fs=([a-z]+)|\bnot_live [^ \n]+ "[^"\n]*" ([a-z]+)|\bphase[A-Z][A-Za-z]* *= *"([a-z]+)"|\bstartedStep\([^,\n]+,[^,\n]+, "([a-z-]+)"`)

// Steps is the closed list of every step a formed end carries, the scripts' and the phase
// constants of the Go operations, and only those: a step added to a script without it would be
// dropped from its end (Formed), and one listed but named nowhere is a form nothing needs.
func TestStepsAreWhatAFormedEndNames(t *testing.T) {
	t.Parallel()
	var found []string
	for _, f := range sources.Go(t, false) {
		for _, m := range stepSites.FindAllSubmatch(f.Data, -1) {
			for _, g := range m[1:] {
				if len(g) > 0 && !slices.Contains(found, string(g)) {
					found = append(found, string(g))
				}
			}
		}
	}
	for _, s := range found {
		if !slices.Contains(Steps, s) {
			t.Errorf("step %q is named but not in Steps", s)
		}
	}
	for _, s := range Steps {
		if !slices.Contains(found, s) {
			t.Errorf("Steps lists %q, which nothing names", s)
		}
	}
}

// Every field of a line has a form (Forms): a field added later is held to one before any
// writer takes it from words it did not make.
func TestEveryFieldHasAForm(t *testing.T) {
	t.Parallel()
	ty := reflect.TypeFor[Line]()
	for i := range ty.NumField() {
		if key := JSONKey(ty.Field(i)); key == "" || Forms[key].drop == nil {
			t.Errorf("Line.%s (%q) has no form", ty.Field(i).Name, key)
		}
	}
	if len(Forms) != ty.NumField() {
		t.Errorf("%d forms for %d fields: a form names no field", len(Forms), ty.NumField())
	}
}

// A field off its form is dropped and the rest kept: a step, a place and a mark one of their
// lists, a release an id, a name a name, a list's names each and at most MaxList, every name it
// drops counted, a number in its range, words on one line within their cap.
func TestFormedDropsWhatIsOffItsForm(t *testing.T) {
	t.Parallel()
	exit, bad := 3, 300
	many := make([]string, MaxList+5)
	for i := range many {
		many[i] = "web" + strings.Repeat("x", i)
	}
	in := Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultFailed, Step: "run", Exit: &exit, StepExit: &bad,
		At: "somewhere", Env: "shop/prod", Release: "20261201120000", Prev: "yesterday", Mark: MarkCopy,
		Changed: append([]string{"a b", "$(x)"}, many...), Down: []string{"web", "db;rm"}, Comment: "a\nb",
		Asked: "--release", Code: "W9999", Pid: 1, Boot: "not-a-boot", By: "ci@example.com", Run: "http://example.com/run"}
	l := Formed(in)
	switch {
	case l.Step != "run", l.Exit == nil || *l.Exit != 3, l.StepExit != nil, l.At != "", l.Env != "shop/prod", l.Release != "20261201120000",
		l.Prev != "", l.Mark != MarkCopy, len(l.Changed) != MaxList, l.More != 7, !slices.Equal(l.Down, []string{"web"}), l.DownMore != 1,
		l.Comment != "", l.Asked != "--release", l.Code != "", l.Pid != 0, l.Boot != "", l.By != "ci@example.com", l.Run != "":
		t.Errorf("formed:\n%+v", l)
	}
	if !Fits("step", "run") || Fits("step", "anything") || Fits("exit", "1") || !Fits("env", "shop/eu/prod") || Fits("env", "shop/a/b/c") {
		t.Error("Fits reads a field's form otherwise than Formed")
	}
}

// An env is an environment's directory form, <project>/[<instance>/]<environment>, or a level's,
// <project>/ or <project>/<instance>/: a project's name alone is neither, and a line's env of it
// is dropped (Formed).
func TestAProjectsNameAloneIsNoEnv(t *testing.T) {
	t.Parallel()
	if EnvForm("shop") {
		t.Error(`EnvForm("shop") takes a project's name alone`)
	}
	if l := Formed(Line{Kind: KindRelease, Phase: PhaseStart, Env: "shop"}); l.Env != "" {
		t.Errorf("a release's env %q kept", l.Env)
	}
}

// One line is one line formed, each field in its form: a list past MaxList keeps its first
// names and counts the rest in its count, and the count stays within its own form (listCount)
// whatever order the forms are applied in, in a line cut to a door's cap too (Encode at
// MaxDoorLine, whose cuts count a list they drop).
func TestOneLineIsOneLineWhateverTheFormsOrder(t *testing.T) {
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
			l := Formed(c.ask)
			if n := c.count(l); !slices.Contains(counts, n) {
				counts = append(counts, n)
			}
		}
		slices.Sort(counts)
		if len(counts) != 1 || counts[0] < 0 || counts[0] > listCount {
			t.Errorf("%s: one line formed 300 times counts %v more, want one count, within %d", c.name, counts, listCount)
		}
	}
	// A line past the door's cap: its list is dropped and counted (shrink), within the count's form.
	long := make([]string, MaxList)
	for i := range long {
		long[i] = fmt.Sprintf("v%02d", i) + strings.Repeat("x", wordMax-3)
	}
	l := Formed(Line{Kind: KindPruned, Phase: PhaseNote, Env: "shop/prod", Changed: long, More: listCount})
	if len(l.Changed) != MaxList || l.More != listCount {
		t.Fatalf("a list of MaxList names and a count at its most: %d names, %d more", len(l.Changed), l.More)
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
func TestAServicesNameIsComposes(t *testing.T) {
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

// A list of services a script writes (a release's services left down, those started again)
// keeps every service compose takes by name, its schema's ^[a-zA-Z0-9._-]+$, or counts the one
// it cannot keep: a line never says fewer services were left down than were.
func TestAServicesListLosesNoServiceComposeTakes(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"_worker", ".cache", "-x"} {
		down := Formed(Line{Kind: KindLeftDown, Phase: PhaseNote, Env: "shop/prod", Down: []string{"app", name}})
		if len(down.Down)+down.DownMore != 2 {
			t.Errorf("services app and %s left down: the line says %v and %d more", name, down.Down, down.DownMore)
		}
		up := Formed(Line{Kind: KindStartedAgain, Phase: PhaseNote, Env: "shop/prod", Changed: []string{"app", name}})
		if len(up.Changed)+up.More != 2 {
			t.Errorf("services app and %s started again: the line says %v and %d more", name, up.Changed, up.More)
		}
	}
}
