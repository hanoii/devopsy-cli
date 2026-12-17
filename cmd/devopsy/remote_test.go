package main

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// A server named alone where an environment is needed gets its --server-info hint only when
// the name reaches a host: a login, a domain or an address in it, a host ssh's config names
// (ssh -G gives another hostname, in lowercase whatever was typed), or one the resolver
// finds; a typo of an environment's (@prd, @Prod) reaches none.
func TestServerResolves(t *testing.T) {
	t.Parallel()
	// ssh -G as OpenSSH answers it: a config's Host its HostName, any other name in lowercase.
	effective := func(name string) (map[string]string, error) {
		if name == "vm1" {
			return map[string]string{"hostname": "192.0.2.1"}, nil
		}
		low := []byte(name)
		for i, c := range low {
			if 'A' <= c && c <= 'Z' {
				low[i] = c + 'a' - 'A'
			}
		}
		return map[string]string{"hostname": string(low)}, nil
	}
	lookup := func(_ context.Context, name string) ([]string, error) {
		if name == "mail" {
			return []string{"192.0.2.2"}, nil
		}
		return nil, errors.New("no such host")
	}
	for name, want := range map[string]bool{"devopsy@vm9": true, "vm9.example.com": true, "vm1": true, "mail": true, "prd": false, "Prod": false} {
		if got := serverResolves(name, effective, lookup); got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}

// A server's stream that is no terminal (a dump into a file, typed at a terminal) lands as it
// was: it is painted only when color is forced (remote.ColorForced), never for stderr's colors.
func TestADumpIntoAFileAtATerminalLandsAsItWas(t *testing.T) {
	t.Parallel()
	path, err := exec.LookPath("script")
	if err != nil || runtime.GOOS != "linux" {
		t.Skip("needs util-linux's script")
	}
	s := newSyncSetup(t)
	const dump = "devopsy: error: a line of the dump\n Container shop-prod-db-1 Started\nplain\n"
	write(t, filepath.Join(s.dot, "commands", "dump"), "#!/bin/sh\n## Description: a dump on stdout\nprintf '%s' "+remote.Quote(dump)+"\n", 0o755)
	s.releaseProd(nil)
	file := filepath.Join(t.TempDir(), "dump")
	cmd := exec.Command(path, "-qec", remote.Quote(binary)+" @prod dump >"+remote.Quote(file), "/dev/null")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "NO_COLOR=", "FORCE_COLOR=")
	cmd.Stdin = strings.NewReader("")
	out, _ := cmd.CombinedOutput()
	if got := readString(file); got != dump {
		t.Errorf("a dump into a file, typed at a terminal:\n%q\nwant:\n%q\nthe terminal: %q", got, dump, out)
	}
}

// A release reads git before any session and before its local before steps: in a repository
// where git fails it refuses whatever its mode, in git's words, never with build mode's git init;
// build mode refuses a project its repository ignores, naming that repository.
func TestReleaseRefusesWhatGitCannotDescribe(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, mode string
		// repo makes the project's repository, given the project and the directory above it.
		repo   func(t *testing.T, project, above string)
		want   string
		noInit bool
	}{
		{"image mode, git failing", "image", brokenGit, "git status failed in ", true},
		{"build mode, git failing", "build", brokenGit, "git ls-files failed in ", true},
		{"build mode, ignored by an outer repository", "build", func(t *testing.T, project, above string) {
			testfile.Git(t, above, "init", "-q")
			write(t, filepath.Join(above, ".gitignore"), "/*\n!/.gitignore\n", 0o644)
			testfile.Git(t, above, "add", ".gitignore")
			testfile.Git(t, above, "commit", "-qm", "c")
		}, " is in the repository ", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newSyncSetup(t)
			ran := filepath.Join(s.project, "ran")
			write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: "+c.mode+"\nenvironments:\n  prod: {release: {before: [local: mark], run: deploy}}\n", 0o644)
			write(t, filepath.Join(s.dot, "commands", "mark"), "#!/bin/sh\n## Run: local\n: >"+ran+"\n", 0o755)
			c.repo(t, s.project, filepath.Dir(s.project))
			out, code := s.run(nil, "@prod", "--release")
			_, ssh := s.logs()
			if code != 1 || !strings.Contains(out, "devopsy: error: ") || !strings.Contains(out, c.want) || !strings.Contains(out, "nothing changed") || ssh != "" || fileExists(ran) {
				t.Errorf("refused (%d), sessions %q, a local step ran: %v:\n%s", code, ssh, fileExists(ran), out)
			}
			if strings.Contains(out, "$ git init") == c.noInit {
				t.Errorf("git init offered: %v:\n%s", !c.noInit, out)
			}
			if !c.noInit && !strings.Contains(out, "devopsy: error: build mode uploads the files git lists, and "+s.project+" is in the repository "+filepath.Dir(s.project)+", which ignores it") {
				t.Errorf("the repository not named:\n%s", out)
			}
		})
	}
}

// brokenGit makes project a repository where git fails, at any uid: its .git a file naming a
// directory that is gone, as a worktree copied elsewhere leaves.
func brokenGit(t *testing.T, project, _ string) {
	write(t, filepath.Join(project, ".git"), "gitdir: "+filepath.Join(project, "gone")+"\n", 0o644)
}
