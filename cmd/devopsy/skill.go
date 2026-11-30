package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/skill"
)

// runAISkill implements `devopsy --ai-skill`: the agent skill for using
// devopsy printed, or installed into the project (`install`) or the home
// directory (`install --global`); `--stub` is the short form that sends
// the agent to this command.
func runAISkill(args []string, color bool) int {
	var stub, install, global bool
	for _, a := range args {
		switch a {
		case "--stub":
			stub = true
		case "--global":
			global = true
		case "install":
			install = true
		default:
			return usage(nil, cli.UsageError{Flag: "--ai-skill", Word: a})
		}
	}
	if !install {
		if global {
			return usage(nil, cli.UsageError{Flag: "--ai-skill", Word: "--global", Details: []string{"--global is where install writes it"}})
		}
		fmt.Print(skill.Content(version, stub))
		return 0
	}
	dir, err := os.Getwd()
	switch {
	case global:
		dir, err = os.UserHomeDir()
	case err == nil:
		// The project's directory when in one, as every command finds
		// it: a skill in a subdirectory is one no agent reads.
		if project, perr := cli.FindProjectDir(dir); perr == nil {
			dir = filepath.Dir(project)
		}
	}
	if err != nil {
		return failErr(err)
	}
	path, link, notes, err := skill.Install(dir, version, stub)
	if err != nil {
		return failErr(err)
	}
	if link != "" {
		report.Info("wrote "+path+", linked from "+link, notes...)
	} else {
		report.Info("wrote "+path, notes...)
	}
	return 0
}
