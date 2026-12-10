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
}
