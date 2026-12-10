package report

import "testing"

// A command offered holding placeholders has its text name what goes in the place of each,
// after the site's own text or alone when it has none; one with none keeps its text as it is.
func TestOfferNamesItsPlaceholders(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		text string
		cmds []string
		want string
	}{
		{"sync it:", []string{"devopsy @vm1:prod --sync"}, "sync it:"},
		{"sync it:", []string{"devopsy @{environment} --sync"}, "sync it, with the environment's address in place of {environment}:"},
		{"", []string{"devopsy @{server}: --server-setup"}, "with the server's address in place of {server}:"},
		{"add it:", []string{"devopsy @{server}: --ssh-keys add {public-key-file}"}, "add it, with the server's address in place of {server} and the public key file in place of {public-key-file}:"},
		{"fix it by hand:", []string{"devopsy @{environment} up -d app", "devopsy @{environment} --shell app"}, "fix it by hand, with the environment's address in place of {environment}:"},
	} {
		r := Offer(Hint, c.text, c.cmds...)
		if r.Text != c.want || !r.Hint || len(r.Cmds) != len(c.cmds) {
			t.Errorf("%q %q: %+v, want text %q", c.text, c.cmds, r, c.want)
		}
	}
	// A text that shows the line itself (no colon before a command) names its placeholders
	// without one.
	if got := Naming("ssh looks only for ~/.ssh/shop@{host}", "~/.ssh/shop@{host}"); got != "ssh looks only for ~/.ssh/shop@{host}, with the server's host in place of {host}" {
		t.Errorf("no colon: %q", got)
	}
}

// A placeholder stands after @ as its address would, a server's with the colon a server named
// alone takes, and never where the address is known.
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
		if got := c.p.Or(c.address); got != c.want {
			t.Errorf("%s.Or(%q) = %q, want %q", c.p.Word, c.address, got, c.want)
		}
	}
}
