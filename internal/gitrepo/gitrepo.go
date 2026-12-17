// Package gitrepo is every call devopsy makes to git on the operator's machine, and the words for
// a commit: a release's files and record, and --context-hash.
//
// Rules: internals/releases.md.
package gitrepo

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// Repo is git's view of a directory, through one environment: every call runs the git that
// environment's PATH finds, with that environment, in the directory.
type Repo struct {
	dir     string
	environ []string
}

// At is dir's Repo, git run with environ: found in its PATH, never the process's.
func At(dir string, environ []string) Repo {
	return Repo{dir: dir, environ: environ}
}

// Dir is the directory git runs in.
func (r Repo) Dir() string { return r.dir }

// In reports whether the directory is in a repository: a .git (a directory, or a file as a
// worktree's or a submodule's) in it or a parent, or GIT_DIR set. Outside one git never runs. The
// walk follows the directory's physical path, its links resolved, as git run in it does (getcwd):
// a project reached through a link has the parents git sees, never those of the path as written.
// It is no copy of git's own discovery: an empty or invalid .git directory,
// GIT_CEILING_DIRECTORIES, a filesystem boundary and a relative GIT_DIR from a subdirectory each
// make a repository here where git then fails, in its own words.
func (r Repo) In() bool {
	if getenv(r.environ, "GIT_DIR") != "" {
		return true
	}
	// A path that cannot be resolved (gone, unreadable) is walked as written.
	dir, err := filepath.EvalSymlinks(r.dir)
	if err != nil {
		dir = r.dir
	}
	if dir, err = filepath.Abs(dir); err != nil {
		return false
	}
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// getenv is name's value in environ, the last one when set twice, as exec passes it.
func getenv(environ []string, name string) string {
	v := ""
	for _, kv := range environ {
		if val, ok := strings.CutPrefix(kv, name+"="); ok {
			v = val
		}
	}
	return v
}

// Error is git failing, or not found: what it said on stderr, and its exit code, -1 when it did
// not run. Its words are one message of devopsy's, git's stderr its details (Unwrap).
type Error struct {
	Code    int
	Stderr  string
	failure *report.Failure
}

func (e *Error) Error() string { return e.failure.Error() }
func (e *Error) Unwrap() error { return e.failure }

// Output is git's stdout for args, run with --no-optional-locks (describing a checkout never
// writes its index), or an *Error.
func (r Repo) Output(args ...string) ([]byte, error) { return r.run(args) }

// Lookup runs a lookup whose exit 1 means no (for example rev-parse --verify --quiet): git's
// stdout and true on exit 0, false on exit 1 whatever git wrote on stderr (its warnings of the
// operator's config, GIT_TRACE), an *Error on anything else.
func (r Repo) Lookup(args ...string) ([]byte, bool, error) {
	out, err := r.run(args)
	var e *Error
	switch {
	case err == nil:
		return out, true, nil
	case errors.As(err, &e) && e.Code == 1:
		return nil, false, nil
	}
	return nil, false, err
}

// Has is Lookup's answer alone.
func (r Repo) Has(args ...string) (bool, error) {
	_, ok, err := r.Lookup(args...)
	return ok, err
}

// Object is what HEAD's commit holds at a path: its id and git's type for it (blob, tree, or
// commit for a submodule).
type Object struct{ ID, Type string }

// HeadHolds is the object HEAD's commit holds at path, relative to the directory ("." for the
// directory itself), and false when it holds none there; git failing is an error, never a no.
// A path is ls-tree's entry for it, which lists nothing where HEAD holds nothing and fails on a
// tree on the way git cannot read (a corrupt repository, a partial clone that cannot fetch). The
// directory itself is asked of rev-parse first, since only it holds the top of an empty first
// commit, where ls-tree lists nothing; rev-parse says no, exit 1 and silent, for both a directory
// HEAD does not hold and a tree it cannot read, so its no is confirmed by ls-tree.
func (r Repo) HeadHolds(path string) (Object, bool, error) {
	if path == "." {
		out, held, err := r.Lookup("rev-parse", "--verify", "--quiet", "HEAD:./")
		if err != nil || held {
			return Object{ID: strings.TrimSpace(string(out)), Type: "tree"}, held, err
		}
	}
	// Named, a path lists as its own entry; the directory itself lists its entries.
	listed, err := r.Output("ls-tree", "-z", "HEAD", "--", path)
	if err != nil || len(listed) == 0 {
		return Object{}, false, err
	}
	if path == "." {
		return Object{Type: "tree"}, true, nil
	}
	entry, _, _ := strings.Cut(string(listed), "\x00")
	meta, _, _ := strings.Cut(entry, "\t")
	fields := strings.Fields(meta)
	if len(fields) != 3 {
		return Object{}, false, &Error{Code: -1, failure: &report.Failure{Msg: "git ls-tree listed an entry devopsy cannot read in " + r.dir, Details: []string{entry}}}
	}
	return Object{ID: fields[2], Type: fields[1]}, true, nil
}

func (r Repo) run(args []string) ([]byte, error) {
	if !r.In() {
		return nil, &Error{Code: -1, failure: &report.Failure{Msg: r.dir + " is in no git repository"}}
	}
	git, ok := LookPath("git", r.environ)
	if !ok {
		return nil, &Error{Code: -1, failure: &report.Failure{Msg: "git is not in PATH, and " + r.dir + " is in a git repository"}}
	}
	cmd := exec.Command(git, append([]string{"--no-optional-locks"}, args...)...)
	cmd.Dir = r.dir
	cmd.Env = r.environ
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		return out, nil
	}
	e := &Error{Code: -1, Stderr: stderr.String()}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		e.Code = exit.ExitCode()
	}
	details := lines(e.Stderr)
	if len(details) == 0 {
		details = []string{err.Error()}
	}
	e.failure = &report.Failure{Msg: "git " + args[0] + " failed in " + r.dir, Details: details}
	return nil, e
}

// lines are text's lines that hold something, trimmed.
func lines(text string) []string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// LookPath is name in environ's PATH, an executable file, and whether it is there: a caller with
// a fallback (docker's, the bare name) keeps its own, and git's caller fails without it, since
// exec.Command would find the process's own.
func LookPath(name string, environ []string) (string, bool) {
	for _, dir := range filepath.SplitList(getenv(environ, "PATH")) {
		if fi, err := os.Stat(filepath.Join(dir, name)); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return filepath.Join(dir, name), true
		}
	}
	return "", false
}

// Short is a commit's first 10 characters, as devopsy names a commit wherever it shows one.
func Short(commit string) string {
	if len(commit) > 10 {
		return commit[:10]
	}
	return commit
}
