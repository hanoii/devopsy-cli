package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

// The door's reads (--door-read): a project user's file the deploy user reads on its behalf.

// doorReadNone is a read's exit when the file it reads is not there (cat, take): a reader that
// takes no file for none tells it from a read that failed.
const doorReadNone = 3

// runDoorRead is what the door asks of a project's tree, run as that project's
// user: it reads only what that user could already.
func runDoorRead(args []string) int {
	if len(args) < 2 {
		return 2
	}
	if _, _, err := doorEnvironment(); err != nil {
		return 1
	}
	path := args[1]
	switch args[0] {
	case "take", "cat":
		f, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			return doorReadNone
		}
		if err != nil {
			return 1
		}
		defer f.Close()
		if _, err := io.Copy(os.Stdout, f); err != nil {
			return 1
		}
		if args[0] == "take" && os.Remove(path) != nil {
			return 1
		}
		return 0
	case "write":
		// A FIFO or a file of this user's: never made here.
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return 1
		}
		defer f.Close()
		if _, err := io.Copy(f, os.Stdin); err != nil {
			return 1
		}
		return 0
	case "real":
		out, err := exec.Command("realpath", "-m", "--", path).Output()
		if err != nil {
			return 1
		}
		os.Stdout.Write(out)
		return 0
	case "environments":
		// --server-info's, of this user's tree: as the deploy user would list them, but by this
		// user's rights. None when a directory of it fails to read: a list in part would read as
		// the rest gone, its uid claims stale.
		envs, err := projectEnvironments(filepath.Dir(path), path)
		if err != nil || json.NewEncoder(os.Stdout).Encode(envs) != nil {
			return 1
		}
		return 0
	case "records":
		// --activity's, as the deploy user lists its own open operations (openRecords): those
		// of this user's environments and its destroys, by this user's rights.
		for _, line := range ownOpenRecords(path) {
			fmt.Println(line)
		}
		return 0
	case "cut":
		// The start after a shutdown's: what an operation cut in this user's environment left
		// there, or one under way (envCut), "" for nothing.
		kind, err := envCut(path)
		if err != nil {
			return failErr(err)
		}
		os.Stdout.WriteString(kind + "\n")
		return 0
	case "isdir":
		if fi, err := os.Stat(path); err == nil && fi.IsDir() {
			return 0
		}
		return 1
	case "tar":
		return doorReadRun(exec.Command("tar", "-C", filepath.Dir(path), "-cf", "-", "--", filepath.Base(path)), true)
	case "collect":
		if len(args) != 3 {
			return 2
		}
		if os.MkdirAll(args[2], 0o755) != nil {
			return 1
		}
		return doorReadRun(exec.Command("cp", "-RP", "--reflink=auto", "--no-preserve=ownership", "--", path+"/.", args[2]+"/"), false)
	case "copy":
		// Into a directory of the door's, open to this user for now: a reflink where the
		// filesystem has them, so an import is not on disk twice.
		if len(args) != 3 {
			return 2
		}
		return doorReadRun(exec.Command("cp", "--reflink=auto", "--no-preserve=mode,ownership", "--", path, args[2]), false)
	case "remove":
		if os.RemoveAll(path) != nil {
			return 1
		}
		return 0
	}
	return 2
}

func doorReadRun(c *exec.Cmd, output bool) int {
	if output {
		c.Stdout = os.Stdout
	}
	c.Stderr = os.Stderr
	if c.Run() != nil {
		return 1
	}
	return 0
}
