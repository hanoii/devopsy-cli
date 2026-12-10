package report

import "strings"

// Placeholder is a value devopsy cannot know where a command it offers needs it (no address
// known, a file only its reader names): Word, one lowercase word in braces, stands for it in
// the command, and Named says what goes in its place. Braces because a placeholder copied
// unchanged then reaches devopsy as typed in every shell (an angle bracket is a redirection, a
// square one a glob), and no name devopsy takes holds one: devopsy refuses an address holding
// a brace, naming the placeholder (PlaceholderIn).
type Placeholder struct {
	Word, Named string
	// address is how it stands after @ in place of an address, Word when "" (a server's
	// placeholder takes the colon a server named alone takes).
	address string
}

// The placeholders a command devopsy offers may hold, each only for a value devopsy cannot
// know.
var (
	EnvironmentPlaceholder = Placeholder{Word: "{environment}", Named: "the environment's address"}
	ServerPlaceholder      = Placeholder{Word: "{server}", Named: "the server's address", address: "{server}:"}
	DeployUserPlaceholder  = Placeholder{Word: "{deploy-user}", Named: "the deploy user's login"}
	HostPlaceholder        = Placeholder{Word: "{host}", Named: "the server's host"}
	// The rest are values only the reader names, never an address.
	ProjectPlaceholder       = Placeholder{Word: "{project}", Named: "the project's name"}
	PublicKeyFilePlaceholder = Placeholder{Word: "{public-key-file}", Named: "the public key file"}
	ServicePlaceholder       = Placeholder{Word: "{service}", Named: "the service's name"}
	CommandPlaceholder       = Placeholder{Word: "{command}", Named: "the command"}
	TimeServerPlaceholder    = Placeholder{Word: "{time-server}", Named: "a time server's host"}
)

// Placeholders are all of them, for PlaceholderIn and Naming.
var Placeholders = []Placeholder{EnvironmentPlaceholder, ServerPlaceholder, DeployUserPlaceholder, HostPlaceholder, ProjectPlaceholder, PublicKeyFilePlaceholder, ServicePlaceholder, CommandPlaceholder, TimeServerPlaceholder}

// InPlace says what goes in p's place, for a text that names it.
func (p Placeholder) InPlace() string { return p.Named + " in place of " + p.Word }

// Or is address, the one known, else p as it stands in its place after @.
func (p Placeholder) Or(address string) string {
	if address != "" {
		return address
	}
	if p.address != "" {
		return p.address
	}
	return p.Word
}

// PlaceholderIn is the first of Placeholders s holds, false for none.
func PlaceholderIn(s string) (Placeholder, bool) {
	for _, p := range Placeholders {
		if strings.Contains(s, p.Word) {
			return p, true
		}
	}
	return Placeholder{}, false
}

// Naming is text naming what goes in the place of each placeholder what holds (a command, or a
// line to write that text shows), text as it is when it holds none: a text ending with a colon
// keeps it after the names, and an empty one is the names alone.
func Naming(text, what string) string {
	var named []string
	for _, p := range Placeholders {
		if strings.Contains(what, p.Word) {
			named = append(named, p.InPlace())
		}
	}
	if len(named) == 0 {
		return text
	}
	with := "with " + strings.Join(named, " and ")
	t, colon := strings.CutSuffix(text, ":")
	if t != "" {
		with = t + ", " + with
	}
	if colon || text == "" {
		with += ":"
	}
	return with
}

// Offer is kind (Fix or Hint) offering cmds under text, the one way a command devopsy offers
// says it: commands holding placeholders have text name what goes in the place of each
// (Naming), so a command is offered whether or not devopsy knows every value it takes.
func Offer(kind func(string, ...string) Remedy, text string, cmds ...string) Remedy {
	return kind(Naming(text, strings.Join(cmds, "\n")), cmds...)
}
