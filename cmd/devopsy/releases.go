package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// runReleases implements devopsy @<target> --releases [--borders |
// --no-borders | remove <id|failed>... [--yes]]: the list (in a box with
// --borders, or by default as bordersDefault says), or releases removed with the images only they
// hold. Ids are exact or a unique prefix, failed is every failed or
// rolled-back release,
// and every word is resolved before anything is asked or removed: one that
// names nothing, or the current release, refuses them all. Asks [y/N] at a
// terminal unless --yes; without one, --yes is required.
func runReleases(t *remote.Target, projectName string, args []string, color bool) int {
	yes := false
	var borders bordersArg
	var words []string
	for _, a := range args {
		switch a {
		case "--yes", "-y":
			yes = true
		case "--borders", "--no-borders":
			if !borders.take(a) {
				return usage(t, cli.UsageError{Flag: "--releases " + borders.given, Word: a})
			}
		default:
			if strings.HasPrefix(a, "-") {
				return usage(t, cli.UsageError{Flag: "--releases", Word: a})
			}
			words = append(words, a)
		}
	}
	switch {
	case len(words) > 0 && words[0] != "remove":
		return usage(t, cli.UsageError{Flag: "--releases", Word: words[0]})
	case len(words) == 1:
		return usage(t, cli.UsageError{Flag: "--releases remove", Needs: "<id|failed>..."})
	case borders.given != "" && len(words) > 0:
		return usage(t, cli.UsageError{Flag: "--releases remove", Word: borders.given})
	}

	var out bytes.Buffer
	code, err := remote.SSH(t, remote.ReleasesScript(t), bytes.NewReader(nil), &out, false)
	if err != nil {
		return failErr(err)
	}
	if code != 0 {
		return code
	}
	if len(words) == 0 {
		boxed, err := borders.on(os.Stdout)
		if err != nil {
			return fail(err.Error())
		}
		fmt.Print(remote.FormatReleases(out.String(), boxed, terminalWidth(os.Stdout)))
		return 0
	}

	releases := remote.ParseReleases(out.String())
	chosen, err := chooseReleases(t, releases, words[1:])
	if err != nil {
		return failErr(err)
	}
	if kept := keptNewer(releases); len(kept) > 0 && slices.Contains(words[1:], "failed") {
		report.Info("failed leaves "+report.JoinAnd(kept)+", INCOMPLETE and newer than the current release: each may be a release between its upload and its activation",
			"to remove one, name it by its id")
	}
	if len(chosen) == 0 {
		report.Info("no failed releases: nothing to remove")
		return 0
	}
	where := t.Host + ":" + t.Path
	if !yes {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return failErr(&report.Failure{
				Msg:      "--releases remove asks first, and there is no terminal to ask at",
				Remedies: []report.Remedy{report.Fix("add --yes:", "devopsy @"+targetRef(t)+" --releases "+strings.Join(args, " ")+" --yes")},
			})
		}
		lines := remote.ReleasesGrid(chosen, false, false).Lines()
		what := "this release"
		if len(chosen) > 1 {
			what = fmt.Sprintf("these %d releases", len(chosen))
		}
		report.Info(fmt.Sprintf("this removes %s from %s, and the images no other release holds: rollbacks cannot go back to them", what, where), lines...)
		if !report.Default().Confirm(stdinReader, "remove "+what+"?") {
			report.Error("nothing removed")
			return 1
		}
	}
	ids := make([]string, len(chosen))
	for i, r := range chosen {
		ids[i] = r.ID
	}
	code, err = remote.SSHContext(remote.WithGate(context.Background()), t, nil, remote.ReleasesRemoveScript(t, projectName, ids, slices.Contains(words[1:], "failed")), strings.NewReader(remote.AckInput), nil, false, nil)
	if err != nil {
		return failErr(err)
	}
	return code
}

// keptNewer are the incomplete releases newer than the current one, which failed leaves:
// one may still be between its upload and its activation.
func keptNewer(releases []remote.Release) []string {
	var kept []string
	for _, r := range releases {
		if r.Current {
			break
		}
		if r.Incomplete {
			kept = append(kept, r.ID)
		}
	}
	return kept
}

// chooseReleases resolves --releases remove's words against the listing,
// newest first and each once: failed is every failed or rolled-back
// release, anything
// else an id or a unique prefix of one. The current release, or a word
// naming none or several, is an error.
func chooseReleases(t *remote.Target, releases []remote.Release, words []string) ([]remote.Release, error) {
	var ids []string
	for _, r := range releases {
		ids = append(ids, r.ID)
	}
	pick := map[string]bool{}
	for _, w := range words {
		if w == "failed" {
			// An incomplete one newer than current may be a release whose
			// activation has not started yet: named by id only.
			older := false
			for _, r := range releases {
				if r.Current {
					older = true
				}
				if (r.Failed || r.RolledBack || (r.Incomplete && older)) && !r.Current {
					pick[r.ID] = true
				}
			}
			continue
		}
		var match []remote.Release
		for _, r := range releases {
			if r.ID == w {
				match = []remote.Release{r}
				break
			}
			if strings.HasPrefix(r.ID, w) {
				match = append(match, r)
			}
		}
		switch {
		case len(match) == 0:
			return nil, &report.Failure{
				Msg:     fmt.Sprintf("@%s has no release %s: nothing removed", targetRef(t), w),
				Details: []string{"its releases: " + strings.Join(ids, " ")},
			}
		case len(match) > 1:
			var m []string
			for _, r := range match {
				m = append(m, r.ID)
			}
			return nil, &report.Failure{
				Msg:      fmt.Sprintf("%s names several releases of @%s: nothing removed", w, targetRef(t)),
				Details:  []string{"it starts " + strings.Join(m, " and ")},
				Remedies: []report.Remedy{report.Fix("give more of the id")},
			}
		case match[0].Current:
			return nil, &report.Failure{
				Msg:     fmt.Sprintf("release %s is the current one of @%s: nothing removed", match[0].ID, targetRef(t)),
				Details: []string{"the release running there stays"},
				Remedies: []report.Remedy{
					report.Fix("release again, then remove it:", "devopsy @"+remote.HintAddress(t)+" --release"),
					report.Fix("roll back, then remove it:", "devopsy @"+remote.HintAddress(t)+" --rollback"),
				},
			}
		}
		pick[match[0].ID] = true
	}
	var chosen []remote.Release
	for _, r := range releases {
		if pick[r.ID] {
			chosen = append(chosen, r)
		}
	}
	return chosen, nil
}

// runReleaseID is the hidden --release-id <releases dir>, which the upload
// runs under the release lock: the new release's id
// (remote.NextReleaseID), on stdout.
func runReleaseID(args []string) int {
	if len(args) != 1 {
		return usage(nil, cli.WordsError(remote.ReleaseIDFlag, args, "<releases dir>"))
	}
	entries, err := os.ReadDir(args[0])
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return failErr(err)
	}
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.Name())
	}
	fmt.Println(remote.NextReleaseID(time.Now(), ids))
	return 0
}
