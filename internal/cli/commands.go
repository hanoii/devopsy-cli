package cli

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// ComposeCommands lists docker compose's commands, from its own completion
// (cobra's protocol: "name<TAB>description" lines, then ":<directive>").
// Compose has no plugins for its commands, so the installed compose is the
// only source of truth. Replaceable in tests.
var ComposeCommands = func(environ []string) ([]string, error) {
	cmd := exec.Command("docker", "__complete", "compose", "")
	cmd.Env = environ
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return parseCompletion(out)
}

// ComposeCommandsCache is where the list is kept between runs: refreshed
// when a word is missing from it, so a compose upgrade's new commands are
// found the first time they are used, and the usual check reads one file.
var ComposeCommandsCache = func() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "devopsy", "compose-commands")
}

// parseCompletion reads cobra's completion output, and refuses anything
// else, like a docker without __complete.
func parseCompletion(out []byte) ([]string, error) {
	var names []string
	directive := false
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, ":") {
			directive = true
			break
		}
		name, _, _ := strings.Cut(line, "\t")
		if name == "" || strings.ContainsAny(name, " []=") {
			return nil, fmt.Errorf("unexpected completion output: %q", line)
		}
		names = append(names, name)
	}
	if !directive || len(names) == 0 {
		return nil, fmt.Errorf("no docker compose commands in its completion output")
	}
	return names, nil
}

// isComposeCommand reports whether word is a docker compose command, with compose's
// commands as it read them (for unknownWord's nearest, so Docker is asked once). When
// compose cannot be asked, it says yes: devopsy then passes the word on, as it always did.
func isComposeCommand(word string, environ []string) (bool, []string) {
	if word == "help" {
		return true, nil
	}
	names, ok := composeCommands(word, environ)
	return !ok || slices.Contains(names, word), names
}

// composeCommands are compose's commands, from the cache when it holds word, else asked
// (and cached); ok is false when compose cannot be asked.
func composeCommands(word string, environ []string) (names []string, ok bool) {
	cache := ComposeCommandsCache()
	if cache != "" {
		if data, err := os.ReadFile(cache); err == nil && slices.Contains(strings.Fields(string(data)), word) {
			return strings.Fields(string(data)), true
		}
	}
	names, err := ComposeCommands(environ)
	if err != nil {
		return nil, false
	}
	if cache != "" {
		if os.MkdirAll(filepath.Dir(cache), 0o755) == nil {
			_ = os.WriteFile(cache, []byte(strings.Join(names, "\n")+"\n"), 0o644)
		}
	}
	return names, true
}

// KnownComposeCommand says whether word is in compose's commands as last cached, Docker never
// asked: what the server's activity log keeps of a compose word (its verb).
func KnownComposeCommand(word string) bool {
	cache := ComposeCommandsCache()
	if word == "" || cache == "" {
		return false
	}
	data, err := os.ReadFile(cache)
	return err == nil && slices.Contains(strings.Fields(string(data)), word)
}

// unknownWord explains a word that is neither a project command nor a
// docker compose command (compose's, isComposeCommand's), with the nearest of them (Nearest).
func unknownWord(word, projectDir string, compose []string) string {
	cmds := CustomCommands(projectDir)
	msg := fmt.Sprintf("%s: not a project command or a docker compose command", word)
	if len(cmds) > 0 {
		msg = fmt.Sprintf("%s: not a project command (%s) or a docker compose command", word, strings.Join(cmds, ", "))
	}
	if n := Nearest(word, append(cmds, compose...)); n != "" {
		msg += fmt.Sprintf(" (did you mean %s?)", n)
	}
	return msg
}

// StepWordError is why a step's word (a release's, a reload's) is neither a project command
// nor a docker compose command, "" when it is one (or compose cannot be asked): a release
// checks it before its upload, where the server would find it only past the switch.
func StepWordError(projectDir, word string, environ []string) string {
	if slices.Contains(CustomCommands(projectDir), word) {
		return ""
	}
	is, compose := isComposeCommand(word, environ)
	if is {
		return ""
	}
	return unknownWord(word, projectDir, compose)
}
