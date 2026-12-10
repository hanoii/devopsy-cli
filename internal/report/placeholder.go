package report

import "strings"

// Placeholder is a value devopsy cannot know where a command it offers needs it (no address
// known, a file only its reader names): Word, one lowercase word in braces, stands for it in
// the command, and Named says what goes in its place. Braces because a placeholder copied
// unchanged then reaches devopsy as typed in every shell (an angle bracket is a redirection, a
// square one a glob), and no name devopsy takes holds one: devopsy refuses an address holding
// a brace, naming the placeholder (PlaceholderIn).
type Placeholder struct{ Word, Named string }

// The placeholders a command devopsy offers may hold, one per command where it can.
var (
	EnvironmentPlaceholder = Placeholder{"{environment}", "the environment's address"}
	ChildPlaceholder       = Placeholder{"{child}", "the child environment's address"}
	ServerPlaceholder      = Placeholder{"{server}", "the server's address"}
	DeployUserPlaceholder  = Placeholder{"{deploy-user}", "the deploy user's login"}
	HostPlaceholder        = Placeholder{"{host}", "the server's host"}
	// The rest are values only the reader names, never an address.
	PublicKeyFilePlaceholder = Placeholder{"{public-key-file}", "the public key file"}
	ServicePlaceholder       = Placeholder{"{service}", "the service's name"}
	CommandPlaceholder       = Placeholder{"{command}", "the command"}
)

// Placeholders are all of them, for PlaceholderIn.
var Placeholders = []Placeholder{EnvironmentPlaceholder, ChildPlaceholder, ServerPlaceholder, DeployUserPlaceholder, HostPlaceholder, PublicKeyFilePlaceholder, ServicePlaceholder, CommandPlaceholder}

// PlaceholderIn is the first of Placeholders s holds, false for none.
func PlaceholderIn(s string) (Placeholder, bool) {
	for _, p := range Placeholders {
		if strings.Contains(s, p.Word) {
			return p, true
		}
	}
	return Placeholder{}, false
}

// Offer is kind (Fix or Hint) offering cmds under text, the one way a command devopsy offers
// says it: commands holding placeholders have text name what goes in the place of each, so a
// command is offered whether or not devopsy knows every value it takes.
func Offer(kind func(string, ...string) Remedy, text string, cmds ...string) Remedy {
	all := strings.Join(cmds, "\n")
	var named []string
	for _, p := range Placeholders {
		if strings.Contains(all, p.Word) {
			named = append(named, p.Named+" in place of "+p.Word)
		}
	}
	if len(named) > 0 {
		with := "with " + strings.Join(named, " and ") + ":"
		if t := strings.TrimSuffix(text, ":"); t != "" {
			with = t + ", " + with
		}
		text = with
	}
	return kind(text, cmds...)
}
