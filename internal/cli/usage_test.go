package cli

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// A flag's usage is its help's forms of that flag, the address typed in their place, or
// without one the forms that need none; a subcommand narrows them to its own; a flag with
// no help has its rows in Flags.
func TestFlagUsage(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		flag, sub, address string
		want               []string
	}{
		{"--reload", "", "vm1:prod", []string{"devopsy @vm1:prod --reload"}},
		{"--reload", "", "", []string{"devopsy --reload"}},
		{"--destroy", "", "", []string{"devopsy --destroy [--yes]"}},
		{"--destroy", "", "prod", []string{"devopsy @prod --destroy [--yes] [--purge]"}},
		{"--status", "", "", []string{"devopsy --status [--json | --borders | --no-borders]"}},
		{"--status", "", "prod", []string{"devopsy @prod --status [--json | --borders | --no-borders]"}},
		// The forms of the flag itself, its help's first form's words where it says [...].
		{"--release-sync", "", "prod", []string{"devopsy @prod --release-sync [--accept-image <service>,...] [--yes]"}},
		{"--vars-instance", "", "prod", []string{"devopsy @prod --vars-instance [--show | get <KEY> | set [--show] <KEY>... | unset <KEY>...]"}},
		// A subcommand's own form; one no form starts keeps them all.
		{"--snapshots", "export", "prod", []string{"devopsy @prod --snapshots export <id> > <file>"}},
		{"--releases", "remove", "prod", []string{"devopsy @prod --releases remove <id>|failed... [--yes]"}},
		{"--releases", "drop", "prod", []string{"devopsy @prod --releases [--borders | --no-borders]", "devopsy @prod --releases remove <id>|failed... [--yes]"}},
		// A form wrapped onto further lines is one line.
		{"--project-users", "", "vm1:", []string{"devopsy @vm1: --project-users [list | add <project> | remove <project> [--destroy [--yes]] | setup [<directory>] [--yes]]"}},
		// The same form under two addresses is said once.
		{"--shell-host", "", "vm1", []string{"devopsy @vm1 --shell-host [--root]"}},
		// A flag that needs an address, said without one, keeps its placeholder.
		{"--sync", "", "", []string{"devopsy @<target> --sync [--accept-image <service>,...] [--yes]"}},
		// A server's own forms take the server's address, a session's (on a server) included.
		{"--server-info", "", "vm1:", []string{"devopsy @vm1: --server-info [--json | --borders | --no-borders]"}},
		// No help: its row.
		{"--completion", "", "", []string{"devopsy --completion <shell>"}},
		{"--upgrade", "", "", []string{"devopsy --upgrade [<vX.Y.Z>]"}},
		{"--no-such-flag", "", "", nil},
	} {
		if got := FlagUsage(c.flag, c.sub, c.address, c.address); !slices.Equal(got, c.want) {
			t.Errorf("%s %s @%s:\n got %q\nwant %q", c.flag, c.sub, c.address, got, c.want)
		}
	} // A flag that runs without an address has a usage without one, its help's or its row's.
	for _, f := range LocalFlags() {
		for _, u := range FlagUsage(f.Name, "", "", "") {
			if strings.Contains(u, "@<") {
				t.Errorf("%s without an address: %s", f.Name, u)
			}
		}
	}
}

// A usage error names the word refused, else what is missing, its usage as details, then
// the caller's; a flag with no usage of its own takes the one given; it exits UsageCode.
func TestUsageErrorErr(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		u    UsageError
		msg  string
		want []string
	}{
		{UsageError{Flag: "--reload", Word: "--yes", Address: "prod"}, "--reload takes no --yes", []string{"usage: devopsy @prod --reload"}},
		{UsageError{Flag: "--export", Needs: "<service>"}, "--export needs <service>", []string{"usage: devopsy --export <service>"}},
		{UsageError{Flag: "--vars get", Word: "a", Address: "prod", Details: []string{"why"}}, "--vars get takes no a", []string{"usage: devopsy @prod --vars [--show | get <KEY> | set [--show] <KEY>... | unset <KEY>...]", "why"}},
		{UsageError{Flag: "--hidden-step", Word: "x", Usage: "--hidden-step <id>"}, "--hidden-step takes no x", []string{"usage: devopsy --hidden-step <id>"}},
		{UsageError{Flag: "--hidden-step", Word: "x"}, "--hidden-step takes no x", nil},
	} {
		err := c.u.Err()
		var e *ExitError
		if !errors.As(err, &e) || e.Code != UsageCode || err.Error() != c.msg || !slices.Equal(report.Details(err), c.want) {
			t.Errorf("%+v: %v %q %q", c.u, err, err.Error(), report.Details(err))
		}
	}
}

// WordsError names the first word a flag does not take, else the ones it misses, and the
// words to type it went through after the flag.
func TestWordsError(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		args  []string
		names []string
		msg   string
	}{
		{nil, []string{"stopped", "<id>", "<release>"}, "--step needs stopped <id> <release>"},
		{[]string{"stopped", "1"}, []string{"stopped", "<id>", "<release>"}, "--step stopped needs <release>"},
		{[]string{"stopped", "1", "2", "3"}, []string{"stopped", "<id>", "<release>"}, "--step stopped takes no 3"},
		{[]string{"stop"}, []string{"stopped", "<id>"}, "--step takes no stop"},
		{[]string{"-x"}, []string{"<service>"}, "--step takes no -x"},
		{[]string{"a", "b"}, []string{"<service>"}, "--step takes no b"},
		{[]string{"live", "1", "2"}, []string{"live|done", "<release>"}, "--step live takes no 2"},
		{[]string{"x", "y", "z"}, []string{"<s>", "<r>", "[no-code]"}, "--step takes no z"},
		{[]string{"x", "y", "no-code", "w"}, []string{"<s>", "<r>", "[no-code]"}, "--step takes no w"},
		{[]string{"remove"}, []string{"remove", "<id>..."}, "--step remove needs <id>..."},
		// A flag where the rest is taken, else the last.
		{[]string{"remove", "1", "-x"}, []string{"remove", "<id>..."}, "--step remove takes no -x"},
		{[]string{"remove", "1", "2"}, []string{"remove", "<id>..."}, "--step remove takes no 2"},
		// The words fit, and the caller found one wrong: the last.
		{[]string{"act", "soon"}, []string{"act", "<seconds>"}, "--step act takes no soon"},
	} {
		u := WordsError("--step", c.args, c.names...)
		if got := u.Err().Error(); got != c.msg || u.Usage != "--step "+strings.Join(c.names, " ") {
			t.Errorf("%q against %q: %q (usage %q), want %q", c.args, c.names, got, u.Usage, c.msg)
		}
	}
}

// A flag with help takes --help right after it, or after its later words up to a --; a flag
// that hands its words on (--shell) only right after it; one with no help never.
func TestHelpAsked(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]bool{
		"--vars --help":                        true,
		"--vars set A -h":                      true,
		"--snapshots restore 1 -h":             true,
		"--vars":                               false,
		"--vars set A":                         false,
		"--vars -- --help":                     false,
		"--shell --help":                       true,
		"--shell app --help":                   false,
		"--shell -- ls --help":                 false,
		"--completion --help":                  true,
		"--ssh-option A=b @prod --vars --help": false,
		"--capability x --help":                false,
	} {
		if got := HelpAsked(strings.Fields(args)); got != want {
			t.Errorf("%s: %v, want %v", args, got, want)
		}
	}
}

// Every flag of Flags has help, whose Usage lines are its usage in a usage error: but -v and
// --help, which main takes before any flag's help (devopsy -v --help is devopsy's help). Its
// Usage lines name every option its Args does (--[no-]x as --x and --no-x): the two are written
// apart. Each help's lines but its synopsis fit 80 columns, as the bare help's do (TestUsage).
func TestEveryFlagHasHelp(t *testing.T) {
	t.Parallel()
	option := regexp.MustCompile(`--(\[no-\])?[a-z][a-z-]*`)
	for _, f := range flagsWhere(func(Scope) bool { return true }) {
		help, ok := RemoteCommandHelp[f.Name]
		if !ok && f.Name != "-v" && f.Name != "--help" {
			t.Errorf("%s has no help", f.Name)
		}
		// Its usage: the lines up to the first blank one.
		usage, _, _ := strings.Cut(help, "\n\n")
		for _, o := range option.FindAllString(f.Args, -1) {
			for _, want := range slices.Compact([]string{strings.Replace(o, "[no-]", "", 1), strings.Replace(o, "[no-]", "no-", 1)}) {
				if ok && !regexp.MustCompile(regexp.QuoteMeta(want)+`([^a-z-]|$)`).MatchString(usage) {
					t.Errorf("%s's help never names %s in its usage, which its Args (%q) do", f.Name, want, f.Args)
				}
			}
		}
	}
	for name, help := range RemoteCommandHelp {
		for _, l := range strings.Split(help, "\n") {
			// A synopsis is one line, as a usage error says it.
			if len(l) > 80 && !strings.HasPrefix(l, "Usage: ") && !strings.HasPrefix(l, "       devopsy ") {
				t.Errorf("%s's help, over 80 columns: %q", name, l)
			}
		}
	}
}

// --vars' help writes each of its options as its usage does, a placeholder in <>, and its two
// lists, laid out as one grid, start every description at one column, past the widest option,
// every line within 80 columns.
func TestVarsHelpOptions(t *testing.T) {
	t.Parallel()
	help := RemoteCommandHelp["--vars"]
	option := regexp.MustCompile(`^ {2,4}(--\S+(?: \S+)*?)( {2,})\S`)
	column := 0
	var typed []string
	for _, l := range strings.Split(help, "\n") {
		if len(l) > 80 && !strings.HasPrefix(l, "Usage: ") {
			t.Errorf("over 80 columns: %q", l)
		}
		m := option.FindStringSubmatchIndex(l)
		if m == nil || strings.HasPrefix(l, "  devopsy ") {
			continue
		}
		typed = append(typed, l[m[2]:m[3]])
		if at := m[5]; column == 0 {
			column = at
		} else if at != column {
			t.Errorf("a description at column %d, the others at %d: %q", at, column, l)
		}
	}
	for _, want := range []string{"--vars-instance", "--vars-project", "--vars [--show]", "--vars get <KEY>", "--vars set <KEY>...", "--show", "--vars unset <KEY>..."} {
		if !slices.Contains(typed, want) {
			t.Errorf("no option %q among %q", want, typed)
		}
	}
}

// Help writes a placeholder in <> (`[<service>]`, `<KEY>...`), a repeated one too (`[<args>...]`):
// one notation for what is never a literal word, so none is written bare, in the bare help,
// --debug's or a remote command's.
func TestHelpWritesRepeatedPlaceholdersInAngles(t *testing.T) {
	t.Parallel()
	bare := regexp.MustCompile(`\[[a-z][a-z ]*\.\.\.\]`)
	helps := map[string]string{"devopsy --help": Usage(""), "--debug --help": DebugHelp}
	for flag, h := range RemoteCommandHelp {
		helps[flag] = h
	}
	for name, h := range helps {
		for _, m := range bare.FindAllString(h, -1) {
			t.Errorf("%s writes the placeholder %s bare", name, m)
		}
	}
}
