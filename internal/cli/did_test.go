package cli

import (
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// What Build says a plan runs (Plan.Did), for the server's activity log: a compose word's verb
// past compose's global flags (an attached value and the hidden --workdir among them), its words
// past its flags and their values (a short flag's = ending its cluster, the hidden and the
// normalized value flags among them), exec's service alone and never its command's --dry-run,
// and the redirecting globals before it by name; none for --dry-run or a word that only reads,
// wait but with --down-project on; config and convert a read with --dry-run too, its values
// shown but when it lists names or validates, by a listing flag that is on; a project command and
// a capability by name, the env capability a read; --shell with its service, interactive with no
// command after --, through the project's own shell capability with none; --env a read, shown
// with --show.
func TestPlanDid(t *testing.T) {
	t.Parallel()
	root := project(t, "app", map[string]string{
		"compose.yaml":           "services:\n  web:\n    image: x\n    labels: {devopsy.shell: \"true\"}\n  db:\n    image: y\n",
		"commands/deploy*":       "#!/bin/sh\n",
		"capabilities/env/vars*": "#!/bin/sh\n",
		"capabilities/x/do*":     "#!/bin/sh\n",
	})
	for _, c := range []struct {
		args string
		want *Did
	}{
		{"up -d web db", &Did{Kind: activity.KindCompose, Verb: "up", Operands: []string{"web", "db"}}},
		{"-- --profile x -p other -f a.yaml --env-file=b exec -u app web sh", &Did{Kind: activity.KindCompose, Verb: "exec", Operands: []string{"web"}, Redirected: []string{"-p", "-f", "--env-file"}}},
		{"-- -pother -fother.yaml --workdir /elsewhere up web", &Did{Kind: activity.KindCompose, Verb: "up", Operands: []string{"web"}, Redirected: []string{"-p", "-f", "--workdir"}}},
		{"-- frobnicate web", &Did{Kind: activity.KindCompose, Verb: "frobnicate", Operands: []string{"web"}}},
		{"exec web tool --dry-run", &Did{Kind: activity.KindCompose, Verb: "exec", Operands: []string{"web"}}},
		{"-- exec -- web tool", &Did{Kind: activity.KindCompose, Verb: "exec", Operands: []string{"web"}}},
		{"pull --parallel web", &Did{Kind: activity.KindCompose, Verb: "pull", Operands: []string{"web"}}},
		{"-- wait --down-project web", &Did{Kind: activity.KindCompose, Verb: "wait", Operands: []string{"web"}}},
		{"up -d=t --no-attach --dry-run", &Did{Kind: activity.KindCompose, Verb: "up"}},
		{"-- -v=f up -d", &Did{Kind: activity.KindCompose, Verb: "up"}},
		{"exec -d=false web sh", &Did{Kind: activity.KindCompose, Verb: "exec", Operands: []string{"web"}}},
		{"build --progress plain web", &Did{Kind: activity.KindCompose, Verb: "build", Operands: []string{"web"}}},
		{"run --volumes /srv:/x web ls", &Did{Kind: activity.KindCompose, Verb: "run", Operands: []string{"web"}}},
		{"-- wait --down-project=false web", nil},
		{"up --dry-run", nil},
		{"--dry-run up", nil},
		{"ps", nil},
		{"logs -f web", nil},
		{"-- wait web", nil},
		{"config", &Did{Kind: activity.KindRead, What: activity.ReadConfig, Shown: true}},
		{"config --dry-run", &Did{Kind: activity.KindRead, What: activity.ReadConfig, Shown: true}},
		{"config --services", &Did{Kind: activity.KindRead, What: activity.ReadConfig}},
		{"config -q", &Did{Kind: activity.KindRead, What: activity.ReadConfig}},
		{"config --quiet=false", &Did{Kind: activity.KindRead, What: activity.ReadConfig, Shown: true}},
		{"config --services=false", &Did{Kind: activity.KindRead, What: activity.ReadConfig, Shown: true}},
		{"config -q=false", &Did{Kind: activity.KindRead, What: activity.ReadConfig, Shown: true}},
		{"-- convert", &Did{Kind: activity.KindRead, What: activity.ReadConfig, Shown: true}},
		{"deploy now", &Did{Kind: activity.KindCommand, Command: "deploy"}},
		{"--capability x do a", &Did{Kind: activity.KindCapability, Command: "x do"}},
		{"--capability env vars", &Did{Kind: activity.KindRead, What: activity.ReadCapability, Shown: true}},
		{"--shell", &Did{Kind: activity.KindShell, Service: "web", Interactive: true}},
		{"--shell db --", &Did{Kind: activity.KindShell, Service: "db", Interactive: true}},
		{"--shell db -- ls /", &Did{Kind: activity.KindShell, Service: "db"}},
	} {
		plan, err := build(root, strings.Fields(c.args), nil)
		if err != nil {
			t.Errorf("%s: %v", c.args, err)
			continue
		}
		if !reflect.DeepEqual(plan.Did, c.want) || plan.Did != nil && plan.Dir != filepath.Join(root, ProjectDirName) {
			t.Errorf("%s: %+v in %s, want %+v", c.args, plan.Did, plan.Dir, c.want)
		}
	}
	for args, shown := range map[string]bool{"--env": false, "--env --show": true} {
		var out *Output
		if _, err := build(root, strings.Fields(args), nil); !errors.As(err, &out) || !reflect.DeepEqual(out.Read, &Did{Kind: activity.KindRead, What: activity.ReadEnv, Shown: shown}) {
			t.Errorf("%s: %v", args, err)
		}
	}
	opened := project(t, "opened", map[string]string{"compose.yaml": minimalCompose, "capabilities/shell/open*": "#!/bin/sh\n"})
	for args, interactive := range map[string]bool{"--shell": true, "--shell -- ls": false} {
		if plan, err := build(opened, strings.Fields(args), nil); err != nil || !reflect.DeepEqual(plan.Did, &Did{Kind: activity.KindShell, Interactive: interactive}) {
			t.Errorf("%s through the shell capability: %+v %v", args, plan, err)
		}
	}
}

// Every verb whose flags devopsy knows is one of compose's verbs as devopsy's table has them: the
// line keeps a verb from that table alone.
func TestComposeVerbsHoldTheFlagsVerbs(t *testing.T) {
	t.Parallel()
	for verb := range ComposeValueFlags {
		if !slices.Contains(ComposeVerbs, verb) {
			t.Errorf("ComposeVerbs lacks %s", verb)
		}
	}
	for _, verb := range append(slices.Clone(ReadOnlyVerbs), startingCommands...) {
		if verb != "help" && !slices.Contains(ComposeVerbs, verb) {
			t.Errorf("ComposeVerbs lacks %s", verb)
		}
	}
}
