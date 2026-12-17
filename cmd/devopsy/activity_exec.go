package main

import (
	"os"
	"slices"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// The lines devopsy writes for what it execs and reads on a target (internals/activity.md, "The
// nested marker" and "What devopsy runs"): a devopsy that runs under another (remote.NestedEnv)
// writes none, so a script's own compose calls and a project command's inner calls add nothing
// to the log, while what was typed at a target or in a host shell writes its line.

// nested is whether this devopsy runs under another: remote.NestedEnv in its environment as it
// started (takeNested), never a project's file, which loads after it.
var nested bool

// takeNested reads whether this devopsy is nested, first thing, from its process environment
// alone, then marks its own environment, so everything it starts or execs (a hook, a
// capability, a project command, compose) runs nested with no site doing anything. The caller's
// environment wins over a .env, a target's variables and the env capability's output, which
// load after it.
func takeNested() {
	nested = os.Getenv(remote.NestedEnv) != ""
	os.Setenv(remote.NestedEnv, "1")
}

// handNested is env for a devopsy this one starts with the operator's own words as its words (a
// step's devopsy: runStep, runInPlace): the nesting this devopsy found, not the one it set. A
// script's call is marked, so its step's devopsy is nested; a hidden flag typed at a target or
// in a host shell is not, and the words it runs write their lines.
func handNested(env []string) []string {
	if nested {
		return env
	}
	return slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, remote.NestedEnv+"=") })
}
