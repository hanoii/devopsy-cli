package activity

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/sources"
)

// stepSites are where a script or a Go operation names an end's step: a script's phase
// (act_ph), a snapshot take's step, its phase its word (remote.SnapshotScript's step and
// stepOf), a step act_result or not_live names, a sync's (sync_step), a post-switch failure's
// (act_fs), a Go operation's phase constant, a step past the switch that starts what was stopped
// (startedStep's third argument).
var stepSites = regexp.MustCompile(`\bact_ph=([a-z]+)|\bstep(?:Of)?\("([a-z]+)"|\bact_result failed ([a-z]+)|\bsync_step=([a-z]+)|\bact_fs=([a-z]+)|\bnot_live [^ \n]+ "[^"\n]*" ([a-z]+)|\bphase[A-Z][A-Za-z]* *= *"([a-z]+)"|\bstartedStep\([^,\n]+,[^,\n]+, "([a-z-]+)"`)

// Steps is the closed list of every step a formed end carries, the scripts' and the phase
// constants of the Go operations a claim may carry, and only those: a step added to a script
// without it would be dropped from its end (Formed), and one listed but named nowhere would let
// an ask claim a step nothing has.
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
		Changed: append([]string{"a b", "$(x)"}, many...), Down: []string{"web", "db;rm"}, Held: "a\nb",
		Asked: "--release", Code: "W9999", Pid: 1, Boot: "not-a-boot", By: "ci@example.com", Run: "http://example.com/run"}
	l := Formed(in)
	switch {
	case l.Step != "run", l.Exit == nil || *l.Exit != 3, l.StepExit != nil, l.At != "", l.Env != "shop/prod", l.Release != "20261201120000",
		l.Prev != "", l.Mark != MarkCopy, len(l.Changed) != MaxList, l.More != 7, !slices.Equal(l.Down, []string{"web"}), l.DownMore != 1,
		l.Held != "", l.Asked != "--release", l.Code != "", l.Pid != 0, l.Boot != "", l.By != "ci@example.com", l.Run != "":
		t.Errorf("formed:\n%+v", l)
	}
	if !Fits("step", "run") || Fits("step", "anything") || Fits("exit", "1") || !Fits("env", "shop/eu/prod") || Fits("env", "shop/a/b/c") {
		t.Error("Fits reads a field's form otherwise than Formed")
	}
}
