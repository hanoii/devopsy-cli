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
// where git fails it refuses whatever its mode, in git's words (its remedies:
// TestFilesBuildModeRefusals); build mode's refusal of a project its repository ignores comes
// through with its remedies, git init among them.
func TestReleaseRefusesWhatGitCannotDescribe(t *testing.T) {
	t.Parallel()
	broken := func(t *testing.T, project, _ string) { testfile.GitBroken(t, project) }
	for _, c := range []struct {
		name, mode string
		// repo makes the project's repository, given the project and the directory above it.
		repo func(t *testing.T, project, above string)
		// want is said; "" when the remedy alone tells the refusal.
		want string
		// init: git init is offered.
		init bool
	}{
		{"image mode, git failing", "image", broken, "git status failed in ", false},
		{"build mode, git failing", "build", broken, "git ls-files failed in ", false},
		{"build mode, ignored by an outer repository", "build", func(t *testing.T, _, above string) { testfile.GitAllowlist(t, above) }, "", true},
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
			if c.init && !strings.Contains(out, "$ git init "+s.project+"\n") {
				t.Errorf("git init %s not offered:\n%s", s.project, out)
			}
		})
	}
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
// release gives it, a pin's whole, and none without a commit, whatever the steps left changed.
func TestReleaseBeforeStepsMovingTheCommit(t *testing.T) {
	t.Parallel()
	commit := "echo bump >>bump.txt && git add -A && git commit -qm bump"
	for _, c := range []struct {
		name, env string
		// unborn: the repository has no commit before the step, which leaves a change outside
		// .devopsy/.
		unborn bool
	}{
		{"a step that commits", "", false},
		{"a first commit", "", true},
		{"a pinned release", ", env: {DEVOPSY_RELEASE_COMMIT: " + longPin + "}", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			script := commit
			if c.unborn {
				script += " && echo x >index.php"
			}
			s := gitSetup(t, "image", "bump", script, c.env)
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
			want := []string{"devopsy: warning: the local before steps changed the project's commit: it was " + cmp.Or(gitrepo.Short(first), "none") + ", now " + gitrepo.Short(now)}
			if got := warnings(out); !slices.Equal(got, want) {
				t.Errorf("warnings %q, want %q:\n%s", got, want, out)
			}
			r, rel := s.releaseRecord()
			if r.Commit != first || r.Dirty != (first != "") {
				t.Errorf("recorded %+v, want commit %q", r, first)
			}
			if log := readString(filepath.Join(rel, remote.LogFile)); !strings.Contains(log, "changed the project's commit") {
				t.Errorf("the warning not in the saved log:\n%s", log)
			}
			// The images named: the release's DEVOPSY_RELEASE_COMMIT, a pin's when pinned, none
			// without a commit.
			images := gitrepo.Short(first)
			if c.env != "" {
				images = longPin
			}
			if images != "" && !strings.Contains(out, "DEVOPSY_RELEASE_COMMIT="+images+"\n") {
				t.Errorf("DEVOPSY_RELEASE_COMMIT=%s not named:\n%s", images, out)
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
		testfile.GitAllowlist(t, outer, "bump.txt")
		out, code := s.run(testfile.GitIdentity, "@prod", "--release")
		if code != 0 || len(warnings(out)) != 0 {
			t.Fatalf("the release (%d), warnings %q:\n%s", code, warnings(out), out)
		}
		if r, _ := s.releaseRecord(); r.Commit != "" || r.Dirty {
			t.Errorf("recorded %+v", r)
		}
	})
	t.Run("a tree left dirty", func(t *testing.T) {
		t.Parallel()
		// Inside .devopsy/, which image mode uploads: no change goes unreleased.
		s := gitSetup(t, "image", "touch", "echo x >.devopsy/made.txt", "")
		out, code := s.run(nil, "@prod", "--release")
		if code != 0 || len(warnings(out)) != 0 {
			t.Fatalf("the release (%d), warnings %q:\n%s", code, warnings(out), out)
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

// longPin is a pinned DEVOPSY_RELEASE_COMMIT longer than a commit's short form: a pin is any
// value the env sets, named whole wherever the release names it.
const longPin = "release-2026-12-17"

// warnings are the lines devopsy said at the warning level in out.
func warnings(out string) []string {
	var w []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, report.Line(report.WarnLevel, "")) {
			w = append(w, l)
		}
	}
	return w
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
				testfile.GitAllowlist(t, filepath.Dir(s.project))
			}
			out, code := s.run(nil, "@prod", "--release")
			_, ssh := s.logs()
			if code != c.code || fileExists(ran) != (c.code == 0) {
				t.Fatalf("(%d), a local step ran: %v:\n%s", code, fileExists(ran), out)
			}
			if c.code == 0 {
				return
			}
			if ssh != "" || !strings.Contains(out, "devopsy: error: the compose files read DEVOPSY_RELEASE_COMMIT, and this release has no commit: nothing changed\n") {
				t.Errorf("sessions %q:\n%s", ssh, out)
			}
		})
	}
}

// An environment's env setting DEVOPSY_RELEASE_COMMIT empty is no pin: the release gives the
// record's commit, written once in devopsy-target.env, which the server reads.
func TestReleaseEmptyCommitInEnvIsNoPin(t *testing.T) {
	t.Parallel()
	s := gitSetup(t, "image", "noop", ":", ", env: {DEVOPSY_RELEASE_COMMIT: ''}")
	if out, code := s.run(nil, "@prod", "--release"); code != 0 {
		t.Fatalf("the release (%d):\n%s", code, out)
	}
	_, rel := s.releaseRecord()
	env := readString(filepath.Join(rel, remote.TargetEnvFile))
	var last string
	for _, l := range strings.Split(env, "\n") {
		if v, ok := strings.CutPrefix(l, remote.TargetCommitLine+"="); ok {
			last = v
		}
	}
	if strings.Trim(last, `'"`) != head(t, s.project) {
		t.Errorf("the server's DEVOPSY_RELEASE_COMMIT is %q, want %s:\n%s", last, head(t, s.project), env)
	}
}

// In image mode, changes outside .devopsy/ are said to go unreleased, beside the commit the
// release's images come from, a pin's whole when pinned, whether git was read once (no local
// before step) or again after the steps.
func TestReleaseImageModeWarningNamesTheImagesCommit(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, env string
		// steps: the environment has a local before step.
		steps bool
	}{
		{"read once", "", false},
		{"read again, pinned", ", env: {DEVOPSY_RELEASE_COMMIT: " + longPin + "}", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := gitSetup(t, "image", "noop", ":", c.env)
			if !c.steps {
				write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\nenvironments:\n  prod: {release: {run: deploy}}\n", 0o644)
				testfile.Git(t, s.project, "commit", "-qam", "no steps")
			}
			images := gitrepo.Short(head(t, s.project))
			if c.env != "" {
				images = longPin
			}
			write(t, filepath.Join(s.project, "index.php"), "<?php\n", 0o644)
			out, code := s.run(nil, "@prod", "--release")
			if code != 0 || !strings.Contains(out, "devopsy: warning: uncommitted changes outside .devopsy/ are not released in image mode: images come from the registry (DEVOPSY_RELEASE_COMMIT="+images+")\n") {
				t.Errorf("(%d):\n%s", code, out)
			}
		})
	}
}

// The refusal of a release reading the commit with none offers the ways out where the project
// stands in git: in no repository, making it one; in its own repository with no commit yet,
// committing; in an outer repository that ignores it, a repository of its own first, then keeping
// it in the outer one, which it names; in an outer repository that does not ignore it (never
// added, only staged, no commit yet), committing it there first, then a repository of its own;
// and in each, setting the commit in the environment's env, last.
func TestCommitlessSaysWhereTheProjectStands(t *testing.T) {
	t.Parallel()
	outer := func(add ...string) func(t *testing.T, project, above string) {
		return func(t *testing.T, _, above string) {
			testfile.Git(t, above, "init", "-q")
			if len(add) > 0 {
				testfile.Git(t, above, append([]string{"add"}, add...)...)
			}
		}
	}
	for _, c := range []struct {
		name string
		// repo makes the project's repository, given the project and the directory above it.
		repo func(t *testing.T, project, above string)
		// fixes are the fixes offered, in order: init offers git init, top names the outer
		// repository, commit neither, pin sets the commit.
		fixes []string
	}{
		{"no repository", func(*testing.T, string, string) {}, []string{"init", "pin"}},
		{"its own, no commit yet", func(t *testing.T, project, _ string) { testfile.Git(t, project, "init", "-q") }, []string{"commit", "pin"}},
		{"an outer repository ignoring it", func(t *testing.T, _, above string) { testfile.GitAllowlist(t, above) }, []string{"init", "top", "pin"}},
		{"an outer repository, never added", func(t *testing.T, _, above string) {
			testfile.Git(t, above, "init", "-q")
			write(t, filepath.Join(above, "other.txt"), "x\n", 0o644)
			testfile.Git(t, above, "add", "other.txt")
			testfile.Git(t, above, "commit", "-qm", "other")
		}, []string{"top", "init", "pin"}},
		{"an outer repository, only staged", outer("app"), []string{"top", "init", "pin"}},
		{"an outer repository with no commit yet", outer(), []string{"top", "init", "pin"}},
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
			var kinds []string
			for _, f := range fixes {
				switch {
				case slices.Equal(f.Cmds, []string{"git init " + project}):
					kinds = append(kinds, "init")
				case len(f.Cmds) != 0:
					kinds = append(kinds, "command")
				case strings.Contains(f.Text, remote.TargetCommitLine) && strings.Contains(f.Text, target.File):
					kinds = append(kinds, "pin")
				case strings.Contains(strings.ReplaceAll(f.Text, project, ""), above):
					kinds = append(kinds, "top")
				default:
					kinds = append(kinds, "commit")
				}
			}
			if !slices.Equal(kinds, c.fixes) {
				t.Errorf("fixes %v, want %v: %+v", kinds, c.fixes, fixes)
			}
		})
	}
}

// The refusal's fix that sets the commit names the environment's key in its config as written:
// a pattern's (pr-*) for an environment that matched it (@pr-12).
func TestCommitlessNamesTheEnvironmentsKeyAsWritten(t *testing.T) {
	t.Parallel()
	project := filepath.Join(t.TempDir(), "app")
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	target := &remote.Target{Name: "pr-12", Pattern: "pr-*", File: filepath.Join(project, ".devopsy", "config.yaml")}
	fixes := report.Remedies(commitless(target, gitrepo.At(project, testfile.GitEnv(os.Environ()))))
	if len(fixes) == 0 {
		t.Fatal("no fix offered")
	}
	if last := fixes[len(fixes)-1]; !strings.Contains(last.Text, "pr-*") {
		t.Errorf("the fix that sets the commit names no key of %s: %q, want its environments: key, pr-*", target.File, last.Text)
	}
}
