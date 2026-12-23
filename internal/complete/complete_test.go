package complete

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/howto"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testfile.Write(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// setup creates a project with a deploy command, a .env and targets, plus a
// user-level target, named to sort first: the project's still come first.
func setup(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("DEVOPSY_HOME", home)
	write(t, filepath.Join(home, "config.yaml"), "aliases:\n  a-traefik: {project: traefik, to: \"vm1:main\"}\n", 0o644)
	// ~/.ssh/config's hosts: patterns are none, includes are followed.
	t.Setenv("HOME", home)
	write(t, filepath.Join(home, ".ssh", "config"), "# hosts\nHost vm1 \"vm 2\" *.internal !bad\n  User devopsy\nInclude conf.d/*\nhost=builder1\nMatch all\nHost vm1\n", 0o644)
	write(t, filepath.Join(home, ".ssh", "conf.d", "orb"), "Host orb\n", 0o644)
	root := filepath.Join(t.TempDir(), "app")
	dot := filepath.Join(root, ".devopsy")
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  web:\n    image: busybox\n", 0o644)
	write(t, filepath.Join(dot, ".env"), "# comment\nTOKEN=x\nexport USER_NAME='y'\n", 0o644)
	write(t, filepath.Join(dot, "config.yaml"), "project: app\ninstances: true\nenvironments:\n  prod: {}\n  staging: {}\n", 0o644)
	write(t, filepath.Join(dot, "commands", "deploy"), "#!/bin/sh\n## Description: Roll out\n", 0o755)
	write(t, filepath.Join(dot, "commands", "image"), "#!/bin/sh\n## Run: local\n", 0o755)
	write(t, filepath.Join(dot, "commands", "release"), "#!/bin/sh\n## Run: target\n", 0o755)
	write(t, filepath.Join(dot, "commands", "push"), "#!/bin/sh\n## Run: local\n## Needs: target\n", 0o755)
	return root
}

func values(r Result) []string {
	var out []string
	for _, c := range r.Candidates {
		out = append(out, c.Value)
	}
	return out
}

// delegated is the words docker's completion gets after `compose -f ...`.
func delegated(t *testing.T, r Result) []string {
	t.Helper()
	if r.Delegate == nil {
		return nil
	}
	args := r.Delegate.Args
	if !slices.Equal(args[:3], []string{"docker", "__complete", "compose"}) {
		t.Fatalf("delegate %q", args)
	}
	args = args[3:]
	for len(args) > 1 && args[0] == "-f" {
		args = args[2:]
	}
	return args
}

// Not parallel: its setup sets DEVOPSY_HOME and HOME.
func TestComplete(t *testing.T) {
	root := setup(t)
	cases := []struct {
		words     []string
		want      []string
		delegate  []string
		directive int
	}{
		{[]string{""}, []string{"@prod", "@staging", "@a-traefik", "deploy", "image"}, []string{""}, DirectiveNoFileComp},
		{[]string{"@"}, []string{"@prod", "@staging", "@a-traefik", "@vm1:", "@vm 2:", "@orb:", "@builder1:"}, nil, DirectiveNoFileComp},
		{[]string{"@vm"}, []string{"@vm1:", "@vm 2:"}, nil, DirectiveNoFileComp | DirectiveNoSpace},
		{[]string{"@b"}, []string{"@builder1:"}, nil, DirectiveNoFileComp | DirectiveNoSpace},
		// A server's user keeps its place before the host, as ssh's own completion does.
		{[]string{"@deploy@"}, []string{"@deploy@vm1:", "@deploy@vm 2:", "@deploy@orb:", "@deploy@builder1:"}, nil, DirectiveNoFileComp | DirectiveNoSpace},
		{[]string{"@deploy@vm"}, []string{"@deploy@vm1:", "@deploy@vm 2:"}, nil, DirectiveNoFileComp | DirectiveNoSpace},
		{[]string{"--up"}, []string{"--upgrade"}, []string{"--up"}, DirectiveNoFileComp},
		{[]string{"-v", "@st"}, []string{"@staging"}, nil, DirectiveNoFileComp},
		{[]string{"--ssh-option", "ForwardAgent=yes", "-vv", "--ssh-option", "Port=2222", "@st"}, []string{"@staging"}, nil, DirectiveNoFileComp},
		{[]string{"-v", "--ssh-option", ""}, nil, nil, DirectiveNoFileComp},
		{[]string{"de"}, []string{"deploy"}, []string{"de"}, DirectiveNoFileComp},
		{[]string{"deploy", ""}, nil, nil, 0},
		{[]string{"logs", ""}, nil, []string{"logs", ""}, 0},
		{[]string{"--completion", "z"}, []string{"zsh"}, nil, DirectiveNoFileComp},
		{[]string{"--env", ""}, []string{"--show", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"--status", ""}, []string{"--json", "--borders", "--no-borders", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"--version", ""}, []string{"--json", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"--version", "--json", ""}, nil, nil, DirectiveNoFileComp},
		{[]string{"--server-info", ""}, []string{"--json", "--borders", "--no-borders", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"--server-setup-howto", ""}, append(howto.Names(), "--help"), nil, DirectiveNoFileComp},
		{[]string{"--server-setup-howto", "k"}, []string{"kexec-handover", "kdump"}, nil, DirectiveNoFileComp},
		{[]string{"--server-setup-howto", "processes", ""}, nil, nil, DirectiveNoFileComp},
		{[]string{"--server-setup-howto", "-"}, []string{"--all", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "de"}, []string{"deploy"}, []string{"de"}, DirectiveNoFileComp},
		// Commands by scope: local ones here, target ones after @.
		{[]string{"im"}, []string{"image"}, []string{"im"}, DirectiveNoFileComp},
		{[]string{"rel"}, nil, []string{"rel"}, DirectiveNoFileComp},
		{[]string{"@prod", "im"}, nil, []string{"im"}, DirectiveNoFileComp},
		{[]string{"@prod", "rel"}, []string{"release"}, []string{"rel"}, DirectiveNoFileComp},
		{[]string{"pu"}, nil, []string{"pu"}, DirectiveNoFileComp},
		{[]string{"@prod", "pu"}, []string{"push"}, []string{"pu"}, DirectiveNoFileComp},
		{[]string{"@prod", "--rel"}, []string{"--release", "--release-sync", "--release-no-sync", "--reload", "--releases"}, nil, DirectiveNoFileComp},
		{[]string{"@vm1:"}, []string{"@vm1:prod", "@vm1:staging"}, nil, DirectiveNoFileComp},
		{[]string{"@vm1:b/st"}, []string{"@vm1:b/staging"}, nil, DirectiveNoFileComp},
		{[]string{"@b/"}, []string{"@b/prod", "@b/staging"}, nil, DirectiveNoFileComp},
		{[]string{"@vm1:b/prod", "--sh"}, []string{"--shell", "--shell-host"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--"}, []string{"--release", "--release-sync", "--release-no-sync", "--rollback", "--reload", "--releases", "--log", "--destroy", "--sync", "--reset", "--inherit", "--export", "--import", "--snapshot", "--snapshots", "--env", "--vars", "--vars-instance", "--vars-project", "--status", "--shell", "--forward", "--shell-host", "--environments", "--debug", "--project-users", "--ssh-keys", "--ssh-keys-generate", "--ssh-config", "--server-info", "--activity", "--server-setup", "--gc", "--reboot", "--upgrade", "--match-server-version", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--snapshots", ""}, []string{"restore", "remove", "export", "import", "--borders", "--no-borders", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--snapshots", "restore", "2026", "--"}, []string{"--no-code", "--with-env", "--yes"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--ssh-keys", ""}, []string{"list", "add", "remove", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--project-users", ""}, []string{"list", "add", "remove", "setup", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--project-users", "setup", "/srv/door", "-"}, []string{"--yes"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--project-users", "add", ""}, nil, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--releases", ""}, []string{"remove", "--borders", "--no-borders", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--status", ""}, []string{"--json", "--borders", "--no-borders", "--help"}, nil, DirectiveNoFileComp},
		// --json or --borders, never both.
		{[]string{"@prod", "--status", "--json", ""}, []string{}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--server-info", ""}, []string{"--json", "--borders", "--no-borders", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--server-setup", ""}, []string{"--yes", "--root", "--help"}, nil, DirectiveNoFileComp},
		// --root's directory is the server's: nothing offered for it, the flags again after it.
		{[]string{"@prod", "--server-setup", "--root", ""}, nil, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--server-setup", "--root", "/mnt/vol1", ""}, []string{"--yes"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--gc", ""}, []string{"--dry-run", "--yes", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--reboot", ""}, []string{"--yes", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--gc", "--dry-run", ""}, []string{"--yes"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--releases", "remove", ""}, []string{"failed", "--yes"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--releases", "remove", "2026", "--"}, []string{"--yes"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--ssh-keys", "add", "k.pub", "--"}, []string{"--restricted"}, nil, DirectiveNoFileComp},
		{[]string{"--ssh-keys-generate", "x", "-"}, []string{"--restricted", "--out"}, nil, DirectiveNoFileComp},
		{[]string{"--ssh-keys-generate", "--restricted", "-"}, []string{"--out"}, nil, DirectiveNoFileComp},
		{[]string{"--ssh-keys-generate", "--out", "-"}, nil, nil, DirectiveNoFileComp},
		{[]string{"--activity", "--since", "-"}, nil, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--activity", "--json", "--since", "-"}, nil, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--ssh-keys-generate", "--for", "shop", "-"}, []string{"--restricted", "--out"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--release", ""}, []string{"--accept-image", "--yes", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--release-sync", "--"}, []string{"--accept-image", "--yes", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--release", "deploy", ""}, nil, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--sy"}, []string{"--sync"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--sync", ""}, []string{"--accept-image", "--yes", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--reset", ""}, []string{"--accept-image", "--yes", "--help"}, nil, DirectiveNoFileComp},
		// --export and --import: the service is the user's to type, so nothing to offer before it.
		{[]string{"@prod", "--export", ""}, nil, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--export", "database", ""}, nil, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--import", "database", ""}, []string{"--yes", "--resolved", "--accept-image"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--import", "database", "--yes", ""}, []string{"--resolved", "--accept-image"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--import", "database", "--accept-image", ""}, []string{"web"}, nil, DirectiveNoFileComp},
		{[]string{"--import", ""}, []string{"--yes", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"--export", "-"}, []string{"--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--rollback", "-"}, []string{"--accept-image", "--yes", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--vars", ""}, []string{"get", "set", "unset", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--vars", "set", "TOKEN", ""}, []string{"USER_NAME"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--shell", ""}, []string{"web"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--forward", ""}, []string{"web:"}, nil, DirectiveNoFileComp | DirectiveNoSpace},
		{[]string{"@prod", "--forward", "web:"}, nil, nil, DirectiveNoFileComp},
		// --accept-image takes a service.
		{[]string{"@prod", "--sync", "--accept-image", ""}, []string{"web"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--release", "--accept-image", "web", ""}, []string{"--yes"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--shell-host", ""}, []string{"--root", "--help"}, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--shell-host", "--root", ""}, nil, nil, DirectiveNoFileComp},
		{[]string{"@prod", "--debug", ""}, []string{"env", "capabilities", "labels", "imports"}, nil, DirectiveNoFileComp},
		{[]string{"--shell", "w"}, []string{"web"}, nil, DirectiveNoFileComp},
		{[]string{"--sh"}, []string{"--shell"}, []string{"--sh"}, DirectiveNoFileComp},
		{[]string{"@prod", "logs", ""}, nil, []string{"logs", ""}, 0},
		// A user-level target is another project: no local commands, .env
		// or release.
		{[]string{"@a-traefik", "dep"}, nil, []string{"dep"}, DirectiveNoFileComp},
		{[]string{"@a-traefik", "--vars", "set", ""}, nil, nil, DirectiveNoFileComp},
		{[]string{"@a-traefik", "--release", "--h"}, []string{"--help"}, nil, DirectiveNoFileComp},
	}
	for _, c := range cases {
		r := Complete(root, c.words, os.Environ())
		if got := values(r); !slices.Equal(got, c.want) {
			t.Errorf("%q: candidates %q, want %q", c.words, got, c.want)
		}
		if got := delegated(t, r); !slices.Equal(got, c.delegate) {
			t.Errorf("%q: delegated %q, want %q", c.words, got, c.delegate)
		}
		if r.Directive != c.directive {
			t.Errorf("%q: directive %d, want %d", c.words, r.Directive, c.directive)
		}
	}

	// The project's files go to docker, and of its environment only what devopsy computes:
	// completion runs nothing of the checkout's, and the docker CLI runs every plugin of a
	// DOCKER_CONFIG its .env names. Compose reads that .env itself, for interpolation.
	r := Complete(root, []string{"logs", ""}, os.Environ())
	if !slices.Contains(r.Delegate.Args, filepath.Join(root, ".devopsy", "compose.yaml")) {
		t.Errorf("no compose file in %q", r.Delegate.Args)
	}
	if slices.Contains(r.Delegate.Env, "TOKEN=x") {
		t.Error("the project's .env is in docker's environment: TOKEN=x")
	}
	if !slices.ContainsFunc(r.Delegate.Env, func(kv string) bool { return strings.HasPrefix(kv, "COMPOSE_PROJECT_NAME=") }) {
		t.Error("no project name in docker's environment")
	}

	// Outside a project: user-level targets, and compose without files.
	r = Complete(t.TempDir(), []string{""}, os.Environ())
	if got := values(r); !slices.Equal(got, []string{"@a-traefik"}) {
		t.Errorf("outside a project: %q", got)
	}
	if got := r.Delegate.Args; !slices.Equal(got, []string{"docker", "__complete", "compose", ""}) {
		t.Errorf("outside a project: delegate %q", got)
	}
}

// Every literal word of every flag's usage forms (cli.FlagUsage: a subcommand, an option) is
// offered in its place, in each of the flag's scope forms (without an address, on a target, on
// a server): the words before it typed as the form has them, a placeholder (<...>) as x and an
// optional group left out, then again with each optional group before it given. An option
// typed is not offered again, and --help only right after the flag, where `<flag> -` offers
// it: completion keeps to what each flag takes, as its help says.
//
// Not parallel: its setup sets DEVOPSY_HOME and HOME.
func TestCompleteOffersUsageWords(t *testing.T) {
	root := setup(t)
	forms := map[cli.Scope][]string{cli.Local: {""}, cli.LocalOrTarget: {"", "@prod"}, cli.Target: {"@prod"}, cli.Server: {"@vm1:"}, cli.LocalOrServer: {"", "@vm1:"}}
	for _, g := range cli.Flags {
		for _, f := range g.Flags {
			if cli.RemoteCommandHelp[f.Name] == "" {
				continue // -v and --help, which main takes before any flag's help
			}
			if len(forms[f.Scope]) == 0 {
				t.Errorf("%s: scope %v has no form here", f.Name, f.Scope)
			}
			for _, at := range forms[f.Scope] {
				lead := []string{f.Name}
				if at != "" {
					lead = append([]string{at}, lead...)
				}
				offered := func(words []string) []string {
					return values(Complete(root, append(slices.Clone(lead), words...), os.Environ()))
				}
				if got := offered([]string{"-"}); !slices.Contains(got, "--help") {
					t.Errorf("%q: candidates %q, want --help among them", append(slices.Clone(lead), "-"), got)
				}
				usages := 0
				address := strings.TrimPrefix(at, "@")
				for _, u := range cli.FlagUsage(f.Name, "", address, address) {
					rest, ok := strings.CutPrefix(u, strings.Join(append([]string{"devopsy"}, lead...), " "))
					if !ok || (rest != "" && !strings.HasPrefix(rest, " ")) {
						continue // a form for another address, which FlagUsage keeps when none fits
					}
					usages++
					for _, given := range []bool{false, true} {
						walkUsage(parseUsage(rest), nil, given, func(typed []string, word string) {
							cur := ""
							if strings.HasPrefix(word, "-") {
								cur = "-"
							}
							words := append(slices.Clone(typed), cur)
							got := offered(words)
							if !slices.Contains(got, word) {
								t.Errorf("%q: candidates %q, want %s among them (%s)", append(slices.Clone(lead), words...), got, word, u)
							}
							if f.Passes {
								return // what follows is another command's: --ssh-option's, --shell's
							}
							for _, w := range typed {
								if strings.HasPrefix(w, "-") && slices.Contains(got, w) {
									t.Errorf("%q: candidates %q, %s again", append(slices.Clone(lead), words...), got, w)
								}
							}
							if len(typed) > 0 && slices.Contains(got, "--help") {
								t.Errorf("%q: candidates %q, --help past the flag's first word", append(slices.Clone(lead), words...), got)
							}
						})
					}
				}
				if usages == 0 {
					t.Errorf("%q: no usage form in %q", lead, cli.FlagUsage(f.Name, "", address, address))
				}
			}
		}
	}
}

// usageNode is a word of a usage, one to type or a placeholder (<...>), or a group of
// alternatives, each a sequence: [a | b] optional, a|b within a word one of them.
type usageNode struct {
	word     string
	alts     [][]usageNode
	optional bool
}

// parseUsage parses what follows a flag in its usage, up to a redirection (> <file>).
func parseUsage(s string) []usageNode {
	s, _, _ = strings.Cut(s, " > ")
	s, _, _ = strings.Cut(s, " < ")
	var tokens []string
	word, angle := "", 0
	flush := func() {
		if word != "" {
			tokens = append(tokens, word)
			word = ""
		}
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '<' || c == '>' || angle > 0:
			angle += map[byte]int{'<': 1, '>': -1}[c]
			word += string(c)
		case c == '[' || c == ']':
			flush()
			tokens = append(tokens, string(c))
			if c == ']' && strings.HasPrefix(s[i+1:], "...") {
				i += 3 // a group repeated: its words are the same
			}
		case c == ' ':
			flush()
		default:
			word += string(c)
		}
	}
	flush()
	alts, _ := usageAlts(tokens, 0)
	return alts[0]
}

// usageAlts parses tokens from i up to the ] that closes their group, or the end: its
// alternatives, and the token after it.
func usageAlts(tokens []string, i int) ([][]usageNode, int) {
	alts := [][]usageNode{nil}
	for i < len(tokens) {
		var n usageNode
		switch tok := tokens[i]; tok {
		case "]":
			return alts, i + 1
		case "|":
			alts = append(alts, nil)
			i++
			continue
		case "[":
			n.optional = true
			n.alts, i = usageAlts(tokens, i+1)
		default:
			n.word = tok
			if parts := splitOutside(tok); len(parts) > 1 {
				n = usageNode{}
				for _, p := range parts {
					n.alts = append(n.alts, []usageNode{{word: p}})
				}
			}
			i++
		}
		alts[len(alts)-1] = append(alts[len(alts)-1], n)
	}
	return alts, i
}

// splitOutside splits a word at each | outside <>.
func splitOutside(word string) []string {
	var parts []string
	start, angle := 0, 0
	for i, c := range word {
		switch {
		case c == '<':
			angle++
		case c == '>':
			angle--
		case c == '|' && angle == 0:
			parts = append(parts, word[start:i])
			start = i + 1
		}
	}
	return append(parts, word[start:])
}

// walkUsage calls each with every word to type in seq and the words typed before it, typed
// then what seq has up to it: a placeholder as x, and an optional group given (its first
// alternative) or left out.
func walkUsage(seq []usageNode, typed []string, given bool, each func(typed []string, word string)) {
	for _, n := range seq {
		if n.alts == nil {
			// -- ends the flag's words, offered by none.
			if w := strings.TrimSuffix(n.word, "..."); !strings.Contains(w, "<") && w != "--" {
				each(typed, w)
			}
		}
		for _, alt := range n.alts {
			walkUsage(alt, typed, given, each)
		}
		typed = append(slices.Clone(typed), usageFill(n, given)...)
	}
}

// usageFill is what is typed for n: a placeholder as x, an optional group given or not.
func usageFill(n usageNode, given bool) []string {
	switch {
	case n.alts == nil && strings.Contains(n.word, "<"):
		return []string{"x"}
	case n.alts == nil:
		return []string{strings.TrimSuffix(n.word, "...")}
	case n.optional && !given:
		return nil
	}
	var out []string
	for _, m := range n.alts[0] {
		out = append(out, usageFill(m, given)...)
	}
	return out
}

func TestScripts(t *testing.T) {
	t.Parallel()
	for _, shell := range Shells {
		script := Script(shell)
		if !strings.Contains(script, "devopsy "+Flag) {
			t.Errorf("%s: script does not call devopsy %s", shell, Flag)
		}
		if _, err := exec.LookPath(shell); err != nil {
			continue
		}
		flag := "-n"
		if shell == "fish" {
			flag = "--no-execute"
		}
		cmd := exec.Command(shell, flag)
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", shell, err, out)
		}
	}
	if Script("powershell") != "" {
		t.Error("powershell has a script")
	}
}

// A user-level target with source completes as its source's project, from
// any directory: its commands and its services for --shell.
//
// Not parallel: its setup sets DEVOPSY_HOME and HOME.
func TestCompleteUserTargetSource(t *testing.T) {
	root := setup(t)
	home := os.Getenv("DEVOPSY_HOME")
	write(t, filepath.Join(home, "config.yaml"), "aliases:\n  a-traefik: {source: "+root+", to: \"vm1:prod\"}\n", 0o644)
	elsewhere := t.TempDir()
	for _, c := range []struct {
		words []string
		want  []string
	}{
		{[]string{"@a-traefik", "--shell", ""}, []string{"web"}},
		{[]string{"@a-traefik", "de"}, []string{"deploy"}},
		// Its values never come from the source's .env.
		{[]string{"@a-traefik", "--vars", "set", ""}, nil},
	} {
		r := Complete(elsewhere, c.words, os.Environ())
		if got := values(r); !slices.Equal(got, c.want) {
			t.Errorf("%q: candidates %q, want %q", c.words, got, c.want)
		}
	}
	// Without source, nothing of the project's.
	write(t, filepath.Join(home, "config.yaml"), "aliases:\n  a-traefik: {project: traefik, to: \"vm1:main\"}\n", 0o644)
	if got := values(Complete(elsewhere, []string{"@a-traefik", "--shell", ""}, os.Environ())); len(got) != 0 {
		t.Errorf("without source: %q", got)
	}
}
