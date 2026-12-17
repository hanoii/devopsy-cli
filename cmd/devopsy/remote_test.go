package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/gitrepo"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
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

// gitSetup is a sync setup whose project is a git repository with one commit, its environment
// prod released by mode with the local before step step, a project command (name: script), and
// prod's env lines in env.
func gitSetup(t *testing.T, mode, step, script, env string) *syncSetup {
	t.Helper()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: "+mode+"\nenvironments:\n  prod: {release: {before: [local: "+step+"], run: deploy}"+env+"}\n", 0o644)
	write(t, filepath.Join(s.dot, "commands", step), "#!/bin/sh\n## Run: local\nset -e\ncd \"$DEVOPSY_PROJECT_DIR/..\"\n"+script+"\n", 0o755)
	testfile.Git(t, s.project, "init", "-q")
	testfile.Git(t, s.project, "add", "-A")
	testfile.Git(t, s.project, "commit", "-qm", "first")
	return s
}

// releaseRecord is the record of prod's current release, and that release's directory.
func (s *syncSetup) releaseRecord() (remote.Record, string) {
	s.t.Helper()
	rel := filepath.Join(s.root, "shop", "prod", s.current("prod"))
	var r remote.Record
	if err := json.Unmarshal([]byte(readString(filepath.Join(rel, remote.RecordFile))), &r); err != nil {
		s.t.Fatalf("prod's record: %v", err)
	}
	return r, rel
}

// head is the commit HEAD names in dir.
func head(t *testing.T, dir string) string {
	return strings.TrimSpace(testfile.Git(t, dir, "rev-parse", "HEAD"))
}

// A release reads git again after its local before steps: one that moved the project's commit
// is warned of, in the saved log too, and the release goes on, recorded under the commit its
// steps were given, dirty, its words naming DEVOPSY_RELEASE_COMMIT only by the value the
// release gives it, a pin's.
func TestReleaseBeforeStepsMovingTheCommit(t *testing.T) {
	t.Parallel()
	commit := "echo bump >>bump.txt && git add -A && git commit -qm bump"
	for _, c := range []struct {
		name, env string
		// unborn: the repository has no commit before the step.
		unborn bool
	}{
		{"a step that commits", "", false},
		{"a first commit", "", true},
		{"a pinned release", ", env: {DEVOPSY_RELEASE_COMMIT: pinned}", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := gitSetup(t, "image", "bump", commit, c.env)
			first := head(t, s.project)
			if c.unborn {
				first = ""
				os.RemoveAll(filepath.Join(s.project, ".git"))
				testfile.Git(t, s.project, "init", "-q")
			}
			out, code := s.run(testfile.GitIdentity, "@prod", "--release")
			if code != 0 {
				t.Fatalf("the release (%d):\n%s", code, out)
			}
			now := head(t, s.project)
			want := "devopsy: warning: the local before steps moved the project's commit from " + cmp.Or(gitrepo.Short(first), "none") + " to " + gitrepo.Short(now) + ": "
			if !strings.Contains(out, want) {
				t.Errorf("no warning %q:\n%s", want, out)
			}
			r, rel := s.releaseRecord()
			if r.Commit != first || r.Dirty != (first != "") {
				t.Errorf("recorded %+v, want commit %q", r, first)
			}
			if log := readString(filepath.Join(rel, remote.LogFile)); !strings.Contains(log, "moved the project's commit") {
				t.Errorf("the warning not in the saved log:\n%s", log)
			}
			if first != "" && strings.Contains(out, "DEVOPSY_RELEASE_COMMIT="+gitrepo.Short(first)) == (c.env != "") {
				t.Errorf("DEVOPSY_RELEASE_COMMIT named wrong:\n%s", out)
			}
		})
	}
}

// What the local before steps leave is read again, nothing said when the project's commit stays:
// a step that switches branch and commits keeps the first branch; an outer repository's HEAD
// moving with nothing of the project is no move; a step that leaves the tree dirty shows in the
// record; build mode uploads a file a step makes.
func TestReleaseBeforeStepsReadAgain(t *testing.T) {
	t.Parallel()
	t.Run("a branch switched", func(t *testing.T) {
		t.Parallel()
		s := gitSetup(t, "image", "bump", "git checkout -qb other && echo bump >>bump.txt && git add -A && git commit -qm bump", "")
		branch := strings.TrimSpace(testfile.Git(t, s.project, "symbolic-ref", "--short", "HEAD"))
		if out, code := s.run(testfile.GitIdentity, "@prod", "--release"); code != 0 {
			t.Fatalf("the release (%d):\n%s", code, out)
		}
		if r, _ := s.releaseRecord(); r.Branch != branch {
			t.Errorf("recorded %+v, want branch %s", r, branch)
		}
	})
	t.Run("an outer repository's commit", func(t *testing.T) {
		t.Parallel()
		s := gitSetup(t, "image", "bump", "cd .. && echo bump >>bump.txt && git add -A && git commit -qm bump", "")
		// The project is in a repository above it whose commits never hold it.
		outer := filepath.Dir(s.project)
		os.RemoveAll(filepath.Join(s.project, ".git"))
		testfile.Git(t, outer, "init", "-q")
		write(t, filepath.Join(outer, ".gitignore"), "/*\n!/.gitignore\n!/bump.txt\n", 0o644)
		testfile.Git(t, outer, "add", ".gitignore")
		testfile.Git(t, outer, "commit", "-qm", "c")
		out, code := s.run(testfile.GitIdentity, "@prod", "--release")
		if code != 0 || strings.Contains(out, "moved the project's commit") {
			t.Fatalf("the release (%d):\n%s", code, out)
		}
		if r, _ := s.releaseRecord(); r.Commit != "" || r.Dirty {
			t.Errorf("recorded %+v", r)
		}
	})
	t.Run("a tree left dirty", func(t *testing.T) {
		t.Parallel()
		s := gitSetup(t, "image", "touch", "echo x >made.txt", "")
		out, code := s.run(nil, "@prod", "--release")
		if code != 0 || strings.Contains(out, "moved the project's commit") {
			t.Fatalf("the release (%d):\n%s", code, out)
		}
		if r, _ := s.releaseRecord(); r.Commit != head(t, s.project) || !r.Dirty {
			t.Errorf("recorded %+v", r)
		}
	})
	t.Run("a file made in build mode", func(t *testing.T) {
		t.Parallel()
		s := gitSetup(t, "build", "touch", "echo x >made.txt", "")
		if out, code := s.run(nil, "@prod", "--release"); code != 0 {
			t.Fatalf("the release (%d):\n%s", code, out)
		}
		if _, rel := s.releaseRecord(); !fileExists(filepath.Join(rel, remote.CodeDir, "made.txt")) {
			t.Error("the file the step made was not uploaded")
		}
	})
}

// A local before step that leaves git failing refuses the release as a failed step does, before
// anything is written on a server: no inherited variables, no upload.
func TestReleaseBeforeStepBreakingGit(t *testing.T) {
	t.Parallel()
	s := gitSetup(t, "image", "break", "rm -rf .git && echo \"gitdir: $PWD/gone\" >.git", "")
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {}\n  dev: {parent: prod, release: {before: [local: break], run: deploy}}\n", 0o644)
	testfile.Git(t, s.project, "add", "-A")
	testfile.Git(t, s.project, "commit", "-qm", "dev")
	s.releaseProd(nil)
	out, code := s.run(nil, "@dev", "--release")
	if code != 1 || !strings.Contains(out, "devopsy: error: git status failed in ") || !strings.Contains(out, "nothing changed on @dev") {
		t.Errorf("refused (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	if fileExists(filepath.Join(dev, "releases")) || fileExists(filepath.Join(dev, "shared", remote.InheritFile)) {
		t.Errorf("written on the server: %v", readString(filepath.Join(dev, "shared", remote.InheritFile)))
	}
}

// A release whose compose files read DEVOPSY_RELEASE_COMMIT and that has none to give them (no
// repository, or no commit of its repository holding the project) is refused before any session
// and before its local before steps, any mode; a pin in the environment's env goes on.
func TestReleaseReadingTheCommitNeedsOne(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, env string
		// outer makes the directory above the project a repository that ignores it.
		outer bool
		code  int
	}{
		{"no repository", "", false, 1},
		{"ignored by an outer repository", "", true, 1},
		{"pinned", ", env: {DEVOPSY_RELEASE_COMMIT: pinned}", false, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newSyncSetup(t)
			ran := filepath.Join(s.project, "ran")
			write(t, filepath.Join(s.dot, "compose.yaml"), "services:\n  app:\n    image: x:${DEVOPSY_RELEASE_COMMIT:-local}\n  db:\n    image: y\n", 0o644)
			write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\nenvironments:\n  prod: {release: {before: [local: mark], run: deploy}"+c.env+"}\n", 0o644)
			write(t, filepath.Join(s.dot, "commands", "mark"), "#!/bin/sh\n## Run: local\n: >"+ran+"\n", 0o755)
			if c.outer {
				above := filepath.Dir(s.project)
				testfile.Git(t, above, "init", "-q")
				write(t, filepath.Join(above, ".gitignore"), "/*\n!/.gitignore\n", 0o644)
				testfile.Git(t, above, "add", ".gitignore")
				testfile.Git(t, above, "commit", "-qm", "c")
			}
			out, code := s.run(nil, "@prod", "--release")
			_, ssh := s.logs()
			if code != c.code || fileExists(ran) != (c.code == 0) {
				t.Fatalf("(%d), a local step ran: %v:\n%s", code, fileExists(ran), out)
			}
			if c.code == 0 {
				return
			}
			if ssh != "" || !strings.Contains(out, "devopsy: error: the compose files read DEVOPSY_RELEASE_COMMIT, and the release has no commit to give it: nothing changed\n") {
				t.Errorf("sessions %q:\n%s", ssh, out)
			}
		})
	}
}

// In image mode, changes outside .devopsy/ are said to go unreleased, beside the commit the
// release's images come from: a pin's when pinned.
func TestReleaseImageModeWarningNamesThePin(t *testing.T) {
	t.Parallel()
	s := gitSetup(t, "image", "noop", ":", ", env: {DEVOPSY_RELEASE_COMMIT: pinned}")
	write(t, filepath.Join(s.project, "index.php"), "<?php\n", 0o644)
	out, code := s.run(nil, "@prod", "--release")
	if code != 0 || !strings.Contains(out, "devopsy: warning: uncommitted changes outside .devopsy/ are not released in image mode: images come from the registry (DEVOPSY_RELEASE_COMMIT=pinned)\n") {
		t.Errorf("(%d):\n%s", code, out)
	}
}

// The refusal of a release reading the commit with none offers the ways out where the project
// stands in git: in no repository, making it one; in its own repository with no commit yet,
// committing; in an outer repository, a repository of its own first, then keeping it in the
// outer one, which it names; and in each, setting the commit in the environment's env, last.
func TestCommitlessSaysWhereTheProjectStands(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// repo makes the project's repository, given the project and the directory above it.
		repo func(t *testing.T, project, above string)
		// init: the first fix offers git init; top: a fix names the outer repository.
		init, top bool
		fixes     int
	}{
		{"no repository", func(*testing.T, string, string) {}, true, false, 2},
		{"its own, no commit yet", func(t *testing.T, project, _ string) { testfile.Git(t, project, "init", "-q") }, false, false, 2},
		{"an outer repository", func(t *testing.T, _, above string) {
			testfile.Git(t, above, "init", "-q")
			write(t, filepath.Join(above, ".gitignore"), "/*\n!/.gitignore\n", 0o644)
			testfile.Git(t, above, "add", ".gitignore")
			testfile.Git(t, above, "commit", "-qm", "c")
		}, true, true, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			above, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			project := filepath.Join(above, "app")
			write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
			c.repo(t, project, above)
			target := &remote.Target{Name: "prod", File: filepath.Join(project, ".devopsy", "config.yaml")}
			fixes := report.Remedies(commitless(target, gitrepo.At(project, testfile.GitEnv(os.Environ()))))
			if len(fixes) != c.fixes {
				t.Fatalf("fixes %+v, want %d", fixes, c.fixes)
			}
			if init := slices.Equal(fixes[0].Cmds, []string{"git init " + project}); init != c.init {
				t.Errorf("git init offered first: %v: %+v", init, fixes)
			}
			if c.top && (!strings.Contains(fixes[1].Text, above+" ") || len(fixes[1].Cmds) != 0) {
				t.Errorf("the outer repository %s not the second fix: %+v", above, fixes)
			}
			if last := fixes[len(fixes)-1]; !strings.Contains(last.Text, remote.TargetCommitLine) || !strings.Contains(last.Text, target.File) {
				t.Errorf("setting the commit not the last fix: %+v", fixes)
			}
		})
	}
}
