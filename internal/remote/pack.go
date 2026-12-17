package remote

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/gitrepo"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// What the operator packs and sends with a release: its files, their tar and the release's
// record.

// excluded reports whether a path, relative to the project root, stays out of
// a release: a .git at any depth (git lists an untracked nested repository as
// one directory, and a submodule as one path, which Files walks whole), and
// server-side state that lives in shared/ instead.
func excluded(rel string) bool {
	rel = filepath.ToSlash(rel)
	switch {
	case slices.Contains(strings.Split(rel, "/"), ".git"):
		return true
	case rel == ".devopsy/.env",
		rel == ".devopsy/"+LocalConfigFile,
		rel == ".devopsy/project.env", rel == ".devopsy/instance.env",
		rel == ".devopsy/"+InheritFile,
		rel == ".devopsy/compose.override.yaml",
		rel == ".devopsy/compose.override.yml",
		rel == ".devopsy/mnt" || strings.HasPrefix(rel, ".devopsy/mnt/"),
		// --import's spool: data, maybe secret, never part of a release.
		strings.HasPrefix(rel, ".devopsy/"+StreamSpoolPrefix):
		return true
	}
	return false
}

// Files lists what a release contains, relative to the project's root (the directory that
// holds .devopsy/, repo's). Image mode: .devopsy/ only. Build mode: the files git tracks or would
// track (gitignore applies), with local changes. A refusal is a report.Failure with its own
// remedies, so a caller adds none, only the outcome.
func Files(repo gitrepo.Repo, mode string) ([]string, error) {
	projectRoot := repo.Dir()
	var files []string
	if mode == ModeBuild {
		if !repo.In() {
			return nil, &report.Failure{Msg: fmt.Sprintf("build mode uploads the files git lists, and %s is in no git repository", projectRoot),
				Remedies: []report.Remedy{GitInitFix("make it one, or release .devopsy/ only and pull images (mode: image):", projectRoot)}}
		}
		out, err := repo.Output("ls-files", "-z", "--cached", "--others", "--exclude-standard")
		if err != nil {
			return nil, err
		}
		for _, f := range strings.Split(string(out), "\x00") {
			if f == "" {
				continue
			}
			// Deleted in the checkout but still in the index.
			if _, err := os.Lstat(filepath.Join(projectRoot, f)); err != nil {
				continue
			}
			files = append(files, f)
		}
		if len(files) == 0 {
			return nil, ignoredProject(repo)
		}
		// .devopsy/ is part of every release, even if gitignored in part.
		files = append(files, ".devopsy")
	} else {
		files = []string{".devopsy"}
	}

	// Expand directories (only .devopsy here) and filter.
	seen := map[string]bool{}
	var out []string
	for _, f := range files {
		err := filepath.WalkDir(filepath.Join(projectRoot, f), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(projectRoot, p)
			if excluded(rel) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() && d.Type()&fs.ModeSymlink == 0 {
				return nil
			}
			if !seen[rel] {
				seen[rel] = true
				out = append(out, rel)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(out)
	return out, nil
}

// GitInitFix is the fix that makes root a git repository, text saying what for: the command
// offered by every refusal that needs one, root quoted when a shell would read it.
func GitInitFix(text, root string) report.Remedy {
	return report.Fix(text, "git init "+QuoteWord(root))
}

// OuterFixes are the fixes for root, a project in the repository top above it whose commit does
// not hold it: making root a repository of its own, and keeping it in top, out of what top
// ignores when ignored says top ignores it, else first (committing it there is the plainer way
// then). commit adds committing the project's files to each, for a refusal that needs a commit.
func OuterFixes(root, top string, ignored, commit bool) []report.Remedy {
	own, there := "make "+root+" a repository of its own:", ""
	if commit {
		own, there = "make "+root+" a repository of its own, then commit its files:", ", then commit its files there"
	}
	if !ignored {
		return []report.Remedy{report.Fix("commit the project's files in " + top), GitInitFix(own, root)}
	}
	return []report.Remedy{GitInitFix(own, root),
		report.Fix("keep " + root + " in " + top + ": take it out of what " + top + " ignores (for example its .gitignore or .git/info/exclude)" + there)}
}

// Size is the bytes of files' (from Files) regular files: what Pack reports
// to its progress function in all.
func Size(projectRoot string, files []string) (int64, error) {
	var n int64
	for _, rel := range files {
		fi, err := os.Lstat(filepath.Join(projectRoot, rel))
		if err != nil {
			return 0, err
		}
		if fi.Mode().IsRegular() {
			n += fi.Size()
		}
	}
	return n, nil
}

// progressReader calls progress with every read's byte count.
type progressReader struct {
	r        io.Reader
	progress func(int64)
}

func (p progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.progress(int64(n))
	}
	return n, err
}

// Pack writes files (from Files) as a gzipped tar to w, keeping symlinks.
// Modes are git's, whatever the checkout's: 0755 for a file with any
// executable bit, else 0644. Why: a release must not depend on who made
// it, and a checkout's modes can be anything git does not track (ddev's
// Mutagen writes 0600 files to the host): a bind-mounted file a container
// reads as another user (10001) failed then. A mode a project needs is
// its image's (COPY --chmod) or its deploy's.
// extra are generated files, path: content, added after the project's.
// progress, when set, gets the bytes of the project's files as they are
// read: through a pipe, what the reader at its end has taken, up to Size.
func Pack(w io.Writer, projectRoot string, files []string, extra map[string][]byte, progress func(int64)) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, rel := range files {
		full := filepath.Join(projectRoot, rel)
		fi, err := os.Lstat(full)
		if err != nil {
			return err
		}
		link := ""
		if fi.Mode()&fs.ModeSymlink != 0 {
			if link, err = os.Readlink(full); err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(fi, link)
		if err != nil {
			return err
		}
		hdr.Name = path.Join(CodeDir, filepath.ToSlash(rel))
		hdr.Uname, hdr.Gname, hdr.Uid, hdr.Gid = "", "", 0, 0
		if fi.Mode().IsRegular() {
			hdr.Mode = 0o644
			if fi.Mode()&0o111 != 0 {
				hdr.Mode = 0o755
			}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			f, err := os.Open(full)
			if err != nil {
				return err
			}
			var r io.Reader = f
			if progress != nil {
				r = progressReader{f, progress}
			}
			_, err = io.Copy(tw, r)
			f.Close()
			if err != nil {
				return err
			}
		}
	}
	names := make([]string, 0, len(extra))
	for name := range extra {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		content := extra[name]
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), ModTime: time.Now()}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := tw.Write(content); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// Record is what a release remembers about where it came from.
type Record struct {
	Mode   string `json:"mode"`
	Time   string `json:"time"`
	By     string `json:"by"`
	Commit string `json:"commit,omitempty"`
	// Branch is the branch HEAD is on, or for a detached HEAD the name CI gives the commit it
	// checked out (ciOf): a branch's, a pull or merge request's source branch, or a tag's.
	Branch string `json:"branch,omitempty"`
	Dirty  bool   `json:"dirty,omitempty"`
	// Restore is the snapshot a restore made the release from.
	Restore string `json:"restore,omitempty"`
}

// RepositoryOf is where repo's directory, a project's root, stands in git: top is "" in no
// repository, else its repository's top, and outer says that top is above the root (a home
// directory kept in git, a larger repository), where the project is the repository's own
// otherwise. A refusal for the project's place in git builds its words from this. Whether the
// root is the top is git's answer (its prefix there, empty at the top), never the two paths
// compared: a path typed in another case or Unicode form on macOS, or through a link, is one
// directory git spells its own way.
func RepositoryOf(repo gitrepo.Repo) (top string, outer bool, err error) {
	if !repo.In() {
		return "", false, nil
	}
	out, err := repo.Output("rev-parse", "--show-toplevel", "--show-prefix")
	if err != nil {
		return "", false, err
	}
	top, prefix, _ := strings.Cut(strings.TrimSuffix(string(out), "\n"), "\n")
	return top, prefix != "", nil
}

// ignoredProject is build mode's refusal of a project whose repository lists none of its files:
// its own top's .gitignore, or an outer repository's, leaves it all out.
func ignoredProject(repo gitrepo.Repo) error {
	top, outer, err := RepositoryOf(repo)
	if err != nil {
		return err
	}
	root := repo.Dir()
	if !outer {
		return &report.Failure{Msg: fmt.Sprintf("build mode uploads the files git lists, and the repository %s ignores all of them", root),
			Remedies: []report.Remedy{report.Fix("take the project's files out of what " + root + " ignores (for example its .gitignore or .git/info/exclude)")}}
	}
	return &report.Failure{Msg: fmt.Sprintf("build mode uploads the files git lists, and %s is in the repository %s, which ignores it", root, top),
		Remedies: OuterFixes(root, top, true, false)}
}

// NewRecord describes a release of repo's directory, its project's root, in mode, the CI
// variables lookup gives: its commit when that commit holds the project's directory, the
// branch, and whether the project's directory has changes git would list. Outside a
// repository it has no commit; in one where git fails it is an error. Stamp gives it its time.
func NewRecord(repo gitrepo.Repo, mode string, lookup func(string) string) (Record, error) {
	r := Record{Mode: mode, By: whoami(lookup)}
	if !repo.In() {
		return r, nil
	}
	// git's stable format, the project's directory alone, its untracked files listed whatever the
	// operator's status.showUntrackedFiles: every line starting "# " is a header (an operator's
	// status.showStash adds # stash, an upstream # branch.upstream and # branch.ab), any other an
	// entry.
	out, err := repo.Output("status", "--porcelain=v2", "--branch", "--untracked-files=normal", "--", ".")
	if err != nil {
		return r, err
	}
	var oid, head string
	dirty := false
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		if h, ok := strings.CutPrefix(line, "# "); ok {
			k, v, _ := strings.Cut(h, " ")
			switch k {
			case "branch.oid":
				oid = v
			case "branch.head":
				head = v
			}
			continue
		}
		dirty = true
	}
	// A branch's file holding garbage: status exits 0, its oid (initial).
	if head == "(unknown)" {
		return r, &report.Failure{Msg: "git cannot read HEAD in " + repo.Dir(), Details: []string{"HEAD's branch names no valid commit"}}
	}
	// A repository with no commit yet.
	if oid == "" || oid == "(initial)" {
		return r, nil
	}
	// A commit that does not hold the project's directory (ignored by an outer repository, never
	// added, only staged) is no commit of the project's.
	held, err := headHolds(repo)
	if err != nil || !held {
		return r, err
	}
	r.Commit, r.Branch, r.Dirty = oid, head, dirty
	// A detached HEAD (CI checks out a commit) takes CI's name for it only when CI's commit is
	// HEAD: a job that switched to another commit never names a branch it is not on.
	if head == "(detached)" {
		r.Branch = ""
		if ci := ciOf(lookup); ci.sha == oid {
			r.Branch = ci.ref
		}
	}
	return r, nil
}

// headHolds reports whether HEAD's commit holds repo's directory. rev-parse says no, exit 1 and
// silent, both for a path HEAD does not hold and for a tree on the way it cannot read (a corrupt
// repository, a partial clone that cannot fetch): its no is confirmed by ls-tree, which lists
// nothing for the first and fails on the second, run only then.
func headHolds(repo gitrepo.Repo) (bool, error) {
	held, err := repo.Has("rev-parse", "--verify", "--quiet", "HEAD:./")
	if err != nil || held {
		return held, err
	}
	out, err := repo.Output("ls-tree", "HEAD", "--", ".")
	return len(out) > 0, err
}

// CommitWords names r's commit as devopsy shows it: branch@commit, the commit alone without a
// branch, its first 10 characters (gitrepo.Short); "" with no commit. A caller adds its own
// words for a dirty tree.
func (r Record) CommitWords() string {
	if r.Commit == "" {
		return ""
	}
	if r.Branch == "" {
		return gitrepo.Short(r.Commit)
	}
	return r.Branch + "@" + gitrepo.Short(r.Commit)
}

// Stamp gives r the time it was made, for display only.
func (r *Record) Stamp(now time.Time) {
	r.Time = now.UTC().Format(time.RFC3339)
}

// DirtyOutsideDevopsy reports uncommitted changes in the project outside .devopsy/: in image
// mode they are not released, since the image is the commit's.
func DirtyOutsideDevopsy(repo gitrepo.Repo) (bool, error) {
	out, err := repo.Output("status", "--porcelain", "--untracked-files=normal", "--", ".", ":(exclude).devopsy")
	return err == nil && strings.TrimSpace(string(out)) != "", err
}

// Whoami is who releases: user@host, or the CI user.
func Whoami() string { return whoami(os.Getenv) }

// whoami is Whoami from the variables lookup gives.
func whoami(lookup func(string) string) string {
	if ci := ciOf(lookup); ci.user != "" {
		return ci.user + "@" + ci.host
	}
	user := lookup("USER")
	if user == "" {
		user = lookup("LOGNAME")
	}
	host, _ := os.Hostname()
	return user + "@" + host
}

// ciRun is what a CI job's variables say of it: who started it, the word for that CI in place of
// a host, and the name of the ref it checked out, with that ref's commit.
type ciRun struct{ user, host, ref, sha string }

// ciOf is the CI job the variables lookup gives describe, none outside CI. On GitHub a pull
// request's checkout is its merge commit, GITHUB_SHA under GITHUB_REF refs/pull/<n>/merge, so its
// record reads <source branch>@<merge commit>; GITHUB_HEAD_REF names the source branch for
// pull_request_target too, whose GITHUB_SHA is the base branch's commit, so it is taken only
// under a pull request's own ref, GITHUB_REF_NAME otherwise.
func ciOf(lookup func(string) string) ciRun {
	if v := lookup("GITLAB_USER_LOGIN"); v != "" {
		return ciRun{v, "gitlab-ci", cmp.Or(lookup("CI_MERGE_REQUEST_SOURCE_BRANCH_NAME"), lookup("CI_COMMIT_REF_NAME")), lookup("CI_COMMIT_SHA")}
	}
	if v := lookup("GITHUB_ACTOR"); v != "" {
		ref := lookup("GITHUB_REF_NAME")
		if strings.HasPrefix(lookup("GITHUB_REF"), "refs/pull/") {
			ref = cmp.Or(lookup("GITHUB_HEAD_REF"), ref)
		}
		return ciRun{v, "github-actions", ref, lookup("GITHUB_SHA")}
	}
	return ciRun{}
}

// JSON encodes a record.
func (r Record) JSON() []byte {
	b, _ := json.Marshal(r)
	return b
}
