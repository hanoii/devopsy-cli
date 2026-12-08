package main

import (
	"fmt"
	"os"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// runCheckStart implements the hidden CheckStartFlag [images], run in a release on a server
// before what would start it changes anything (a release's switch, a stop): its up rendered as
// `devopsy -- up` would render it (readComposeAsk, composeAsk.render), and judged by the door
// as a start of it would be (the door's judge request), the door's lines passed on as they
// come. Without images the door runs its vets on the file; with images it judges the images'
// own labels of what the up would start, claiming them as a start does, after a fetch. For a
// user with Docker of its own, behind no door, it says nothing and exits 0: its compose meets
// no vet. Its exit is the kind of the door's answer (judgeExit): 0 when a start would pass,
// remote.CheckStartAgain for a refusal of the moment, remote.CheckRefusedExit for any other,
// remote.LockGaveUpExit for a wait of the door's that ran out (its load's ask for the uids
// included), 1 when it could not tell, a sudo or a door that failed with no word of the door's
// said by one error.
func runCheckStart(cwd string, args []string) int {
	if len(args) > 1 || len(args) == 1 && args[0] != "images" {
		return usage(nil, cli.WordsError(remote.CheckStartFlag, args, "[images]"))
	}
	code, _ := checkStart(cwd, len(args) == 1)
	return code
}

// checkStart is runCheckStart's check, with images as its word: its exit, and the error it said,
// marked by its kind (doorMarked) for a caller in process that ends an operation by it
// (resultOf), nil for a start that would pass.
func checkStart(cwd string, images bool) (int, error) {
	if !behindDoor() {
		return 0, nil
	}
	// Built as `devopsy -- up` is, the env capability's variables included: a start's labels
	// come from them (a site's host rule), and a judge of another file would pass what the
	// start then refuses past the switch. Its load asks the door for the release's uids first,
	// a failure there or before the judge a check's (failCheck): a wait that ran out busy, as
	// the judge's.
	plan, err := cli.Build(cwd, []string{"--", "up"}, os.Environ())
	if err != nil {
		return failCheck(err), err
	}
	// The plan is docker compose <globals...> up, as main would exec it.
	a, _, err := readComposeAsk(plan.Args[2:], plan.Env, cwd)
	if err != nil {
		return failCheck(err), err
	}
	f, err := a.render(realDocker(), plan.Env)
	if err != nil {
		err = fmt.Errorf("the compose file does not render: %w", err)
		return failCheck(err), err
	}
	defer os.Remove(f)
	ask := a.door("judge", f)
	if images {
		ask = append(ask, "images")
	}
	// The judge answers by its exit alone, its lines on stderr, passed on as they come; it may
	// wait on the vets, bounded on the door's side, within doorAskWait.
	_, err = doorAnswered(true, maxPath, doorAskWait, ask...)
	code := judgeExit(err)
	if k, ok := exitKind(err); ok {
		err = doorMarked(err, k)
	}
	return code, err
}

// judgeExit is --check-start's exit for how the door's judge ended (err, the run of its sudo),
// one to one with the door's exit for each kind (doorExit), all said already by the door: a
// refusal to fix remote.CheckRefusedExit and one of the moment remote.CheckStartAgain, both 1
// for a caller that does not ask (checkCode); a wait that ran out remote.LockGaveUpExit, nothing
// live changed, run it again, for any caller; what kept the door from telling 1. A sudo or a
// door that ended otherwise (sudo's own failure, a door killed) is said by one error, 1.
func judgeExit(err error) int {
	if err == nil {
		return 0
	}
	if k, ok := exitKind(err); ok {
		return kindCode(k, 1)
	}
	report.Fail(fmt.Errorf("this server's check of what would start did not run: %w", err))
	return 1
}
