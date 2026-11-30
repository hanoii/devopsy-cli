package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/howto"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// stepsFix is a fix whose command prints a topic's steps (howto.Command): what to set, then
// that the command prints the steps, never "as root" before it, since the command only prints
// and runs as anyone. stepsHint is the same as a hint.
func stepsFix(what string, topic howto.Name) report.Remedy {
	return report.Fix(what+stepsWords, howto.Command(topic))
}

func stepsHint(what string, topic howto.Name) report.Remedy {
	return report.Hint(what+stepsWords, howto.Command(topic))
}

// byHandHint offers a topic's steps as the other way to a fix, said after it: doing what (for
// example "set it up") by hand.
func byHandHint(what string, topic howto.Name) report.Remedy {
	return report.Hint("or "+what+" by hand, with the steps this prints:", howto.Command(topic))
}

// followHint offers a topic's steps as the way to what (for example "to make admin the deploy
// user instead"), alone.
func followHint(what string, topic howto.Name) report.Remedy {
	return report.Hint(what+", follow the steps this prints:", howto.Command(topic))
}

// stepsWords ends the text of a remedy that offers a topic's steps.
const stepsWords = "; this prints the steps:"

// runHowto implements `devopsy --server-setup-howto [<topic>|--all]`: the topics, one topic's
// steps, or every topic with a table of contents, on out, as Markdown that reads plainly. It needs no project, server or Docker, so it runs anywhere, a server
// included, where a fix names it.
func runHowto(args []string, out io.Writer) int {
	switch {
	case len(args) == 0:
		fmt.Fprint(out, howto.List())
		return 0
	case len(args) == 1 && args[0] == howto.AllFlag:
		fmt.Fprint(out, howto.All())
		return 0
	case len(args) > 1 || strings.HasPrefix(args[0], "-"):
		return usage(nil, cli.UsageError{Flag: howto.Flag, Word: args[min(1, len(args)-1)],
			Remedies: []report.Remedy{report.Hint("the topics:", "devopsy "+howto.Flag)}})
	}
	t, ok := howto.Find(args[0])
	if !ok {
		// Its topics are the binary's own: one it has not is the command line's mistake.
		u := cli.UsageError{Flag: howto.Flag, Word: args[0], Remedies: []report.Remedy{report.Hint("the topics:", "devopsy "+howto.Flag)}}
		if n := cli.Nearest(args[0], howto.Names()); n != "" {
			u.Details = []string{"did you mean " + n + "?"}
		}
		return usage(nil, u)
	}
	fmt.Fprint(out, t.Text())
	return 0
}
