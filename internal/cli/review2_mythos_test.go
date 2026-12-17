package cli

import (
	"slices"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Bug (review 2, Mythos): ReadCompose reads a cluster of short flags past an =. pflag takes
// what follows a letter's = as that letter's value, whatever the letter takes (-d=t is
// --detach=true), and the cluster ends there; ReadCompose.flag walks on through the value's
// letters, and one of them that takes a value for the verb (the t of -d=t for up, the e of
// -d=false for exec) swallows the next word. Compose 5.5.0 starts the project for
// `up -d=t --no-attach --dry-run` (checked by the containers left: --dry-run is --no-attach's
// value), where devopsy reads --no-attach as -t's value and --dry-run as compose's: no start
// gate, no start lock and no line for a real start, which the reading before this one (dryRun's
// own walk) took right. The same reading takes `up -d=t --no-attach --help`, a real start, for
// help, run with no line, and exec's service for -e's value.
func TestReview2MythosShortClusterEndsAtEquals(t *testing.T) {
	t.Parallel()
	root := project(t, "p", map[string]string{"compose.yaml": minimalCompose})
	plan, err := build(root, []string{"up", "-d=t", "--no-attach", "--dry-run"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Starts {
		t.Errorf("up -d=t --no-attach --dry-run: Starts false, where compose starts the project")
	}
	if plan.Did == nil || plan.Did.Kind != activity.KindCompose || plan.Did.Verb != "up" {
		t.Errorf("up -d=t --no-attach --dry-run: Did %+v, want compose's up", plan.Did)
	}
	if c := ReadCompose([]string{"up", "-d=t", "--no-attach", "--help"}); c.Help {
		t.Errorf("up -d=t --no-attach --help: read as help, where compose starts the project: %+v", c)
	}
	if c := ReadCompose([]string{"exec", "-d=false", "web", "sh"}); !slices.Equal(c.Operands, []int{2}) {
		t.Errorf("exec -d=false web sh: operands at %v, want web alone (2)", c.Operands)
	}
	// The control: a letter that takes a value keeps what follows its =, and the next word.
	if c := ReadCompose([]string{"up", "-t=5", "--no-attach", "--dry-run"}); c.DryRun {
		t.Errorf("up -t=5 --no-attach --dry-run: read as a dry run: %+v", c)
	}
}

// Bug (review 2, Mythos): run takes --volumes and --labels as --volume and --label in compose
// 5.5.0 (normalizeRunFlags in run.go), each with a value, and ComposeValueFlags["run"] lacks
// both, as it lacks build's hidden --progress: the value is read as a word of compose's.
// `run --rm --labels --dry-run=true web true` runs the container in compose (checked: the
// label is --dry-run=true), where devopsy reads a dry run: no start gate and no line. A value
// that is no flag is read as the service, so `run --volumes /srv:/x web ls` names no service.
func TestReview2MythosRunAliasedValueFlags(t *testing.T) {
	t.Parallel()
	root := project(t, "p", map[string]string{"compose.yaml": minimalCompose})
	plan, err := build(root, []string{"run", "--rm", "--labels", "--dry-run=true", "web", "true"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Starts || plan.Did == nil {
		t.Errorf("run --rm --labels --dry-run=true web true: Starts %v, Did %+v, where compose runs web", plan.Starts, plan.Did)
	}
	if c := ReadCompose([]string{"run", "--volumes", "/srv:/x", "web", "ls"}); !slices.Equal(c.Operands, []int{3}) {
		t.Errorf("run --volumes /srv:/x web ls: operands at %v, want web alone (3)", c.Operands)
	}
}

// Bug (review 2, Mythos): a listing flag of config's written off still reads as a listing.
// Compose 5.5.0 prints the whole resolved config, its values included, for
// `config --quiet=false`, `config --services=false` and `config -q=false` (checked), and
// configShown goes by the flag's name alone, so the read's line says no value was shown. The
// reader keeps a bool flag's own value for --dry-run only.
func TestReview2MythosConfigListingWrittenOff(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"config", "--quiet=false"}, {"config", "--services=false"}, {"config", "-q=false"}} {
		if d := composeDid(args); d == nil || d.Kind != activity.KindRead || !d.Shown {
			t.Errorf("%v: %+v, want a read with its values shown", args, d)
		}
	}
	// The control: the listing itself shows none.
	if d := composeDid([]string{"config", "--services"}); d == nil || d.Shown {
		t.Errorf("config --services: %+v", d)
	}
}
