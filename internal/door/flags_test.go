package door

import (
	"slices"
	"testing"
)

// A compose word's line names its flags by the table's names, never a value, and the services
// of the file it names: exec's and run's first word alone, the command's words past it never.
func TestComposeWords(t *testing.T) {
	t.Parallel()
	svc := func(s string) bool { return s == "web" || s == "db" }
	for _, c := range []struct {
		argv            []string
		flags, services []string
	}{
		{[]string{"up", "-d", "--wait-timeout", "30", "web", "db", "web"}, []string{"-d", "--wait-timeout"}, []string{"web", "db"}},
		{[]string{"down", "--volumes"}, []string{"--volumes"}, nil},
		{[]string{"exec", "-e", "db=1", "-T", "web", "db", "-d"}, []string{"-e", "-T"}, []string{"web"}},
		{[]string{"run", "--rm", "nope", "web"}, []string{"--rm"}, nil},
		{[]string{"restart", "-t=5", "nope", "db"}, []string{"-t"}, []string{"db"}},
	} {
		flags, services := ComposeWords(c.argv, svc)
		if !slices.Equal(flags, c.flags) || !slices.Equal(services, c.services) {
			t.Errorf("%q: flags %q, services %q; want %q, %q", c.argv, flags, services, c.flags, c.services)
		}
	}
}
