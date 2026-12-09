package door

import "testing"

// A login is a project user's by its name alone: devopsy- and a name a project takes, never
// devopsy itself, an empty project or one devopsy would refuse.
func TestIsProjectUser(t *testing.T) {
	t.Parallel()
	for login, want := range map[string]bool{
		"devopsy-shop":    true,
		"devopsy-shop-2":  true,
		"devopsy":         false,
		"devopsy-":        false,
		"devopsy-Shop":    false,
		"devopsy--shop":   false,
		"devopsy-shop-":   false,
		"deploy":          false,
		"me-devopsy-shop": false,
	} {
		if got := IsProjectUser(login); got != want {
			t.Errorf("%q: %v", login, got)
		}
	}
}
