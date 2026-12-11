package report

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"
)

// A command offered holding placeholders has its text name what goes in the place of each its
// site put in, after the site's own text or alone when it has none; one with none keeps its
// text as it is, whatever its words look like: a word of the operator's or a known path that
// reads as a placeholder is never named.
func TestOfferNamesItsPlaceholders(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		text string
		cmds []Offered
		want string
	}{
		{"sync it:", []Offered{Cmd("devopsy @vm1:prod --sync")}, "sync it:"},
		{"sync it:", []Offered{Devopsy("", EnvironmentPlaceholder, "--sync")}, "sync it, with the environment's address in place of {environment}:"},
		{"", []Offered{Devopsy("", ServerPlaceholder, "--server-setup")}, "with the server's address in place of {server}:"},
		{"add it:", []Offered{Devopsy("", ServerPlaceholder, "--ssh-keys add {public-key-file}").Holding(PublicKeyFilePlaceholder)}, "add it, with the server's address in place of {server} and the public key file in place of {public-key-file}:"},
		{"fix it by hand:", []Offered{Devopsy("", EnvironmentPlaceholder, "up -d app"), Devopsy("", EnvironmentPlaceholder, "--shell app")}, "fix it by hand, with the environment's address in place of {environment}:"},
		// The operator's own command, a word of it in braces: theirs, no placeholder.
		{"run it again:", []Offered{Cmd("devopsy @prod fix '{service}'")}, "run it again:"},
	} {
		r := Offer(Hint, c.text, c.cmds...)
		if r.Text != c.want || !r.Hint || len(r.Cmds) != len(c.cmds) || r.Cmds[0] != c.cmds[0].Line {
			t.Errorf("%q %+v: %+v, want text %q", c.text, c.cmds, r, c.want)
		}
	}
	// A text that shows the line itself (no colon before a command) names its placeholders
	// without one.
	if got := Naming("ssh looks only for ~/.ssh/shop@{host}", HostPlaceholder); got != "ssh looks only for ~/.ssh/shop@{host}, with the server's host in place of {host}" {
		t.Errorf("no colon: %q", got)
	}
}

// A placeholder stands after @ as its address would, a server's with the colon a server named
// alone takes, and never where the address is known, where it puts none in.
func TestPlaceholderStandsForAnAddress(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		p             Placeholder
		address, want string
	}{
		{ServerPlaceholder, "", "{server}:"},
		{ServerPlaceholder, "devopsy@vm1:", "devopsy@vm1:"},
		{EnvironmentPlaceholder, "", "{environment}"},
		{EnvironmentPlaceholder, "vm1:prod", "vm1:prod"},
		{HostPlaceholder, "", "{host}"},
	} {
		got, holds := c.p.Or(c.address)
		if got != c.want || slices.Contains(holds, c.p) != (c.address == "") {
			t.Errorf("%s.Or(%q) = %q %v, want %q", c.p.Word, c.address, got, holds, c.want)
		}
	}
}

// Placeholders lists every placeholder declared: PlaceholderIn refuses what a reader copied
// unchanged and PlaceholdersOf carries a refusal's by them, so one left out would reach ssh
// as a server or go unnamed.
func TestPlaceholdersListsEveryOne(t *testing.T) {
	t.Parallel()
	f, err := parser.ParseFile(token.NewFileSet(), "placeholder.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var declared []string
	ast.Inspect(f, func(n ast.Node) bool {
		if v, ok := n.(*ast.ValueSpec); ok && len(v.Values) == len(v.Names) {
			for i, val := range v.Values {
				if l, ok := val.(*ast.CompositeLit); ok {
					if id, ok := l.Type.(*ast.Ident); ok && id.Name == "Placeholder" {
						declared = append(declared, v.Names[i].Name)
					}
				}
			}
		}
		return true
	})
	if len(declared) != len(Placeholders) {
		t.Errorf("%d placeholders declared (%v), %d listed in Placeholders", len(declared), declared, len(Placeholders))
	}
	seen := map[string]bool{}
	for _, p := range Placeholders {
		if seen[p.Word] {
			t.Errorf("%s listed twice", p.Word)
		}
		seen[p.Word] = true
		if got := PlaceholdersOf([]string{p.Word}); len(got) != 1 || got[0] != p {
			t.Errorf("%s is not found by its word: %v", p.Word, got)
		}
	}
}
