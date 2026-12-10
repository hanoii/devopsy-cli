package report

import "strings"

// Placeholder is a value devopsy cannot know where a command it offers needs it (no address
// known): Word, one lowercase word in braces, stands for it in the command, and Named says what
// goes in its place. Braces because a placeholder copied unchanged then reaches devopsy as
// typed in every shell (an angle bracket is a redirection, a square one a glob), and no name
// devopsy takes holds one: devopsy refuses an address holding a brace, naming the placeholder
// (PlaceholderIn).
type Placeholder struct{ Word, Named string }

// The placeholders a command devopsy offers may hold, one per command.
var (
	EnvironmentPlaceholder = Placeholder{"{environment}", "the environment's address"}
	ChildPlaceholder       = Placeholder{"{child}", "the child environment's address"}
	ServerPlaceholder      = Placeholder{"{server}", "the server's address"}
	DeployUserPlaceholder  = Placeholder{"{deploy-user}", "the deploy user's login"}
)

// Placeholders are all of them, for PlaceholderIn.
var Placeholders = []Placeholder{EnvironmentPlaceholder, ChildPlaceholder, ServerPlaceholder, DeployUserPlaceholder}

// PlaceholderIn is the first of Placeholders s holds, false for none.
func PlaceholderIn(s string) (Placeholder, bool) {
	for _, p := range Placeholders {
		if strings.Contains(s, p.Word) {
			return p, true
		}
	}
	return Placeholder{}, false
}
