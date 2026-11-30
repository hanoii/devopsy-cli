// Package remote runs devopsy on a server over SSH: `devopsy @<target> ...`.
//
// A target, in .devopsy/config.yaml, names an SSH destination and an
// environment of the project; its path on the server holds:
//
//	releases/<id>/   one copy of the project per release
//	current          symlink to the live release
//	shared/          kept across releases and linked into each release's
//	                 .devopsy/: .env, mnt/ and anything else put there
//
// Commands always run through `current`, so the paths compose stores in
// containers (bind mounts) stay valid when old releases are pruned.
//
// Rules: the Areas index in AGENTS.md.
package remote

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/layout"
	"github.com/hanoii/devopsy-cli/internal/report"
	"golang.org/x/term"
)

// A release's directory, releases/<id>, holds the project as uploaded in
// CodeDir, where current points and the commands run, and devopsy's own
// files beside it, never in the project's tree: a build context sees only
// the project.
const (
	// CodeDir is the project's tree in a release's directory.
	CodeDir = "code"
	// TargetEnvFile is the release's environment, from the target's env.
	TargetEnvFile = "devopsy-target.env"
	// TargetReloadFile, beside it, is what a reload's imports resolve to
	// (its own lines, then the imports read again) until its checks pass
	// and it takes TargetEnvFile's place: TargetPendingEnv names it
	// meanwhile.
	TargetReloadFile = TargetEnvFile + ".reload"
	// RecordFile describes the release: id, commit, branch, who, mode.
	// The server's images read its mode (images.ModeOf).
	RecordFile = images.RecordFile
	// LogFile is the session's log of its release, then of each rollback
	// to it and sync into it: what the operator's devopsy said and saw,
	// the server's lines up to the switch, each after its time, saved by
	// the operator (releaseLog). ServerLogFile has the rest; --log joins
	// them.
	LogFile = "devopsy-log-session"
	// ImagesFile lists the images it runs, for its own tags (releaseImages).
	ImagesFile = images.ListFile
	// FailedFile marks a release that never went live or whose run failed.
	FailedFile = "devopsy-failed"
	// FetchingFile marks a new release while it fetches its images: one
	// left behind was interrupted without a signal (a CI session that
	// dropped), and img recover finishes what its script would have.
	FetchingFile = images.FetchingFile
	// RolledBackFile marks the release a rollback left.
	RolledBackFile = images.RolledBackFile
	// PendingFile marks a release from its upload until its switch.
	PendingFile = images.PendingFile
	// ServerLogFile is what the server printed from the switch on, as it
	// printed it, a LogSection line before each activation's part
	// (followOutput): written whatever happens to the session.
	ServerLogFile = "devopsy-log-server"
)

// ActivatingFile marks an environment ($base) from an activation's switch
// to its end, whichever way it ends: the release's id, the activation's
// kind (release, rollback, restore; restart once a failed run step goes
// back, its id the release restarted, the failed one next), the release
// it replaced and a restore's snapshot, tab separated. One there while nothing holds the
// release lock is an activation cut off past its switch (killed outright,
// a reboot), which nothing interrupts otherwise: its run step may not
// have run (one naming a release that is not current was cut before its
// switch). --status and --releases say so (CUT); a --rollback finishes
// a cut rollback, never going one release further back, and any other
// activation marks the release it left rolled back; the next activation
// replaces it, and the current release's run step run again (a sync's,
// a --no-code restore's) removes a cut release's, full restore's or
// restart's (clearCut). Decided 2026-10-27 over finishing it by itself: a
// run step started by whatever takes the lock next would surprise more
// than help.
const ActivatingFile = ".devopsy-activating"

// clearCut is the shell that removes ActivatingFile when it names the
// release id (a shell word) as a cut release, full restore or restart,
// for a script that just ran that release's run step again (a sync's
// holder, a --no-code restore): the run step it may have skipped has run.
// A cut rollback stays, finished only by a --rollback. The data's restore
// mark (SyncIncompleteFile) is another file, never touched here.
func clearCut(id string) string {
	return `if read_activating && [ "$act_id" = ` + id + ` ]; then
  case $act_kind in release|restore|restart) rm -f "$base/` + ActivatingFile + `" ;; esac
fi
`
}

// Activating is an ActivatingFile's line: the release's id, the
// activation's kind, the release it replaced (the failed one for a
// restart) and a restore's snapshot.
type Activating struct{ ID, Kind, From, Snapshot string }

// ParseActivating reads an ActivatingFile's line; nil without an id and
// a kind.
func ParseActivating(line string) *Activating {
	f := strings.Split(strings.TrimRight(line, "\n"), "\t")
	if len(f) < 2 || f[0] == "" || f[1] == "" {
		return nil
	}
	f = append(f, "", "")
	return &Activating{ID: f[0], Kind: f[1], From: f[2], Snapshot: f[3]}
}

// Cut is what --status says of a cut activation, and what finishes it:
// the release again (ref the release's address
// as typed, an alias's with its source), a rollback again, a restore
// again (ref the target's as typed); a sync where a sync's partial copy
// (syncPartial) refuses a release, and its run step finishes the cut one.
func (a *Activating) Cut(ref, releaseRef string, syncPartial bool) (what string, fix report.Remedy) {
	what, past := "the release of "+a.ID, " past its switch"
	fix = report.Fix("release it again:", "devopsy @"+releaseRef+" --release")
	if syncPartial {
		fix = report.Fix("finish it with a sync:", "devopsy @"+ref+" --sync")
	}
	switch a.Kind {
	case "rollback":
		what, fix = "the rollback to "+a.ID, report.Fix("finish it:", "devopsy @"+ref+" --rollback")
	case "restart":
		// A failed run step's way back: current restarted.
		what, past = "the restart of "+a.ID+" after "+a.From+" failed", ""
	case "restore":
		what, fix = "the restore of snapshot "+a.Snapshot+" as "+a.ID, report.Fix("run it again:", "devopsy @"+ref+" --snapshots restore "+a.Snapshot)
	}
	return what + " was cut off" + past + ": its run step may not have run", fix
}

// ReleaseFile is name, one of a release's devopsy files, for the project
// at projectDir (its .devopsy/, through current or not): beside the
// release's code/. "" when projectDir is not under a code/ directory; the
// file may still not exist (a local project in a folder named code).
func ReleaseFile(projectDir, name string) string {
	real, err := filepath.EvalSymlinks(projectDir)
	if err != nil {
		return ""
	}
	code := filepath.Dir(real)
	if filepath.Base(code) != CodeDir {
		return ""
	}
	return filepath.Join(filepath.Dir(code), name)
}

// excluded reports whether a path, relative to the project root, stays out of
// a release: server-side state that lives in shared/ instead.
func excluded(rel string) bool {
	rel = filepath.ToSlash(rel)
	switch {
	case rel == ".git" || strings.HasPrefix(rel, ".git/"):
		return true
	case rel == ".devopsy/.env",
		rel == ".devopsy/"+LocalConfigFile,
		rel == ".devopsy/project.env", rel == ".devopsy/instance.env",
		rel == ".devopsy/"+InheritFile, rel == ".devopsy/"+ParentEnvFile,
		rel == ".devopsy/compose.override.yaml",
		rel == ".devopsy/compose.override.yml",
		rel == ".devopsy/mnt" || strings.HasPrefix(rel, ".devopsy/mnt/"),
		// --import's spool: data, maybe secret, never part of a release.
		strings.HasPrefix(rel, ".devopsy/"+StreamSpoolPrefix):
		return true
	}
	return false
}

// Files lists what a release contains, relative to projectRoot (the
// directory that holds .devopsy/). Image mode: .devopsy/ only. Build mode:
// the files git tracks or would track (gitignore applies), with local changes.
func Files(projectRoot, mode string) ([]string, error) {
	var files []string
	if mode == ModeBuild {
		cmd := exec.Command("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
		cmd.Dir = projectRoot
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("build mode uploads the files git lists, and %s is in no git repository: nothing changed", projectRoot)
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
	Branch string `json:"branch,omitempty"`
	Dirty  bool   `json:"dirty,omitempty"`
	// Restore is the snapshot a restore made the release from.
	Restore string `json:"restore,omitempty"`
}

// NewRecord describes a release made now from projectRoot.
func NewRecord(projectRoot, mode string, now time.Time) Record {
	r := Record{
		Mode: mode,
		Time: now.UTC().Format(time.RFC3339),
		By:   Whoami(),
	}
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = projectRoot
		out, err := cmd.Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	if r.Commit = git("rev-parse", "HEAD"); r.Commit != "" {
		r.Branch = git("rev-parse", "--abbrev-ref", "HEAD")
		r.Dirty = git("status", "--porcelain") != ""
	}
	return r
}

// DirtyOutsideDevopsy reports uncommitted changes in the project outside
// .devopsy/: in image mode they are not released, since the image is the
// commit's.
func DirtyOutsideDevopsy(projectRoot string) bool {
	cmd := exec.Command("git", "status", "--porcelain", "--", ".", ":(exclude).devopsy")
	cmd.Dir = projectRoot
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) != ""
}

// Whoami is who releases: user@host, or the CI user.
func Whoami() string {
	user := os.Getenv("USER")
	if user == "" {
		user = os.Getenv("LOGNAME")
	}
	host, _ := os.Hostname()
	if v := os.Getenv("GITLAB_USER_LOGIN"); v != "" {
		user, host = v, "gitlab-ci"
	} else if v := os.Getenv("GITHUB_ACTOR"); v != "" {
		user, host = v, "github-actions"
	}
	return user + "@" + host
}

// JSON encodes a record.
func (r Record) JSON() []byte {
	b, _ := json.Marshal(r)
	return b
}

// Quote quotes s for a POSIX shell.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// inDQ is s spliced into double-quoted shell text as a value: the quotes closed, s through
// Quote, the quotes opened again, so nothing of s expands.
func inDQ(s string) string { return `"` + Quote(s) + `"` }

// QuoteWord is s as one word of a command offered to copy: as it is when no shell reads
// anything in it, else quoted (Quote).
func QuoteWord(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return Quote(s)
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./:@%+=,-]+$`)

// runningLine is the line before a step runs.
func runningLine(args []string, phase string) string {
	return sayQuoted(report.InfoLevel, "running 'devopsy "+strings.Join(args, " ")+"' ("+phase+")")
}

func quoteAll(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = Quote(a)
	}
	return strings.Join(q, " ")
}

// Verbose makes devopsy on the server verbose too (DEVOPSY_VERBOSE).
var Verbose bool

// Color says the operator's terminal takes colors: sessions' lines are
// colored on the operator's machine as they arrive (Terminal),
// and ColorEnv is exported into every session for what the server can
// color itself.
var Color bool

// ColorEnv set means the output ends on a terminal that takes colors,
// even through a pipe: devopsy on a server, whose session has none, so
// its messages and Compose's output (--ansi always) come colored to the
// operator (a sync's push gets it too). Internal: devopsy exports it into
// every session when it colors on the operator's machine; what a person
// sets is FORCE_COLOR (cli.ColorForced).
const ColorEnv = "DEVOPSY_INTERNAL_COLOR"

// Trace, when set, says each SSH command at debug level (-v), and the
// script it runs at trace level (-vv), with the project's secrets masked.
var Trace *report.Logger

// devopsyCall is the remote devopsy invocation, with the project name fixed
// when compose.yaml has none (the release directory would name it). With
// exec, the shell is replaced by devopsy.
func devopsyCall(projectName string, args []string, exec bool) string {
	env := ""
	if Verbose {
		env = "DEVOPSY_VERBOSE=1 "
	}
	if projectName != "" {
		env += "COMPOSE_PROJECT_NAME=" + Quote(projectName) + " "
	}
	if exec {
		env += "exec "
	}
	return env + "devopsy " + quoteAll(args)
}

// lockWait takes the lock on fd (shared with -s): at once, or saying what
// it waits for, up to 10 minutes, then giving up with LockGaveUpExit.
func lockWait(fd int, shared bool, what string) string {
	return lockWaitOr(fd, shared, what, lockGaveUpExit)
}

// lockGaveUpExit is lockWait's way out of a wait that ended.
var lockGaveUpExit = "exit " + strconv.Itoa(LockGaveUpExit)

// lockWaitOr is lockWait running timeout when the wait ends: an
// activation's not_live, so a release that waited in vain is failed, not
// left pending.
func lockWaitOr(fd int, shared bool, what, timeout string) string {
	opt := ""
	if shared {
		opt = "-s "
	}
	return fmt.Sprintf(`%s || { %sdevopsy --say info "waiting for %s, up to 10 minutes"; flock %s-w 600 %d || { devopsy --say error "%s did not end in 10 minutes"; %s; }; %s}`, lockNow(fd, opt), timerStart("lw_t"), what, opt, fd, what, timeout, sayTook("lw_t", `"done waiting for `+what+`"`))
}

// lockNow takes the lock on fd without waiting, opt its flock options (-s, shared, with
// its space), failing when something holds it: lockWait's first try, image_lock's, and
// a check that never waits (varsApply's in each environment under a level). Each caller
// opens its own fd, image_lock creating its file, a check opening an existing one.
func lockNow(fd int, opt string) string { return fmt.Sprintf("flock -n %s%d", opt, fd) }

// staleHolders removes what an import or a sync's holder killed outright (a reboot) left,
// once the release lock is held: no holder runs then, and their files would read as
// running whenever anything holds the lock (SyncRunning).
const staleHolders = `if [ -e "$base/` + SyncImportingFile + `" ] || [ -e "$base/` + SyncHoldingFile + `" ]; then rm -f "$base/` + SyncImportingFile + `" "$base/` + SyncHoldingFile + `"; fi
`

// releaseLock takes the environment's release lock on fd 9 (lockWait,
// shared or exclusive), creating $base first with create; without it, a
// $base gone meanwhile fails. A lock taken on a .lock that --destroy
// removed while it waited is no lock (whoever opens
// the path next locks another file), so it opens the path again.
func releaseLock(shared, create bool) string {
	mk := `[ -d "$base" ] || { devopsy --say error "$base is gone"; exit 1; }`
	if create {
		mk = `mkdir -p "$base"`
	}
	// /dev/fd names the open file on Linux, not on macOS (where -ef is
	// always false): checked on the file just opened, compared after the
	// wait only where it can, so the loop never spins. Then staleHolders.
	// The environment named by the session's address, which the operator knows it by, else
	// by its directory (env_on).
	return `while :; do
  ` + mk + `
  exec 9>"$base/.lock"
  if [ /dev/fd/9 -ef "$base/.lock" ]; then rl_check=1; else rl_check=; fi
  ` + lockWait(9, shared, "the release running on ${env_on:-$base}") + `
  if [ -z "$rl_check" ] || [ /dev/fd/9 -ef "$base/.lock" ]; then break; fi
done
` + staleHolders
}

// removeBase removes $base under its release lock (releaseLock): moved
// aside first, so another session opening $base/.lock while rm -rf runs
// neither locks the going directory nor puts a file in it while rm -rf
// empties it. What rm -rf could not remove goes back to $base, unless a
// new one exists already, so running it again finds it.
const removeBase = `mv "$base" "$base.rm.$$" && { rm -rf "$base.rm.$$" || { [ -e "$base" ] || mv "$base.rm.$$" "$base"; false; }; }`

// removeMoved removes what a removeBase cut off during its rm -rf (killed
// outright, a reboot) left moved aside, once its devopsy is gone: its
// data and images went before the move.
const removeMoved = `for m in "$base".rm.*; do
  [ -d "$m" ] || continue
  ! kill -0 "${m##*.rm.}" 2>/dev/null || continue
  rm -rf "$m" && devopsy --say info "removed $m, left by a --destroy cut off while it removed it"
done
`

// FeatureCheckEnv set to warn turns the refusal of a server's devopsy
// lacking what a script needs into a warning, the command going on at the
// operator's risk (a local build ahead of the servers): passed to every
// session (SSHStreams).
const FeatureCheckEnv = "DEVOPSY_FEATURE_CHECK"

// basePrelude sets $root, $keep and $max_keep from the server's devopsy
// (--release-settings: its user-level config's releases:), $base to the
// target's directory (its path under $root), and $snaps to where its
// snapshots go, with $snap_max_keep (its snapshots:). The
// server decides where releases live, so a laptop and CI always agree.
// It exports the environment's directories for the images' rules only
// for an environment: a server named alone has none, and $base is then
// the root, which every devopsy the script runs would take for one.
func basePrelude(t *Target) string {
	envExport := ""
	if t.Path != "" {
		envExport = `# The images' rules count a snapshot's bookmarks as the environment's own.
export ` + images.SnapshotsEnv + `="$snaps" ` + images.BaseEnv + `="$base"
` + envOn + readMark
	}
	// The detached update check would inherit the scripts' locks (fds 8
	// and 9) and hold them while it asks GitHub. The checks of the
	// server's devopsy say so with a plain echo: it may lack --say.
	return `export DEVOPSY_NO_UPDATE_CHECK=1
` + serverCheck(ServerRef(t), t) + `root=$(setting root)
images_dir=$(setting images)
keep=$(setting keep)
max_keep=$(setting max_keep)
base="$root"/` + Quote(t.Path) + `
# Where this environment's snapshots go: the server's snapshot root, by
# the same path, else its own snapshots/.
snap_root=$(setting snapshot_root)
snap_max_keep=$(setting snapshot_max_keep)
snaps="$base/snapshots"
[ -z "$snap_root" ] || snaps="$snap_root"/` + Quote(t.Path) + `
` + envExport
}

// envOn sets $env_on, the environment as what a script says names it: the session's address
// (as typed, which the operator knows it by), else its directory.
const envOn = `env_on=$base; [ -z "${` + AddressEnv + `:-}" ] || env_on="@$` + AddressEnv + `"
`

// serverPrelude is basePrelude for a script of the server's (--gc, --server-info,
// --project-users, --server-setup), which acts on no environment: t's path left out, even
// for an environment's address, so that it exports none, which every devopsy it runs would
// take for the one it acts on.
func serverPrelude(t *Target) string {
	s := *t
	s.Path = ""
	return basePrelude(&s)
}

// LockGaveUpExit is devopsy's exit when a wait for a lock or another process gave up, nothing
// changed: run it again (lockWait in a script, boundedWait in Go). Documented, as 75 is
// sysexits' EX_TEMPFAIL.
const LockGaveUpExit = 75

// SnapshotSkippedExit is --snapshot-step release-check's exit when the release takes no
// snapshot (said), which its script goes on from: between devopsy's pieces only.
const SnapshotSkippedExit = 3

// CheckImagesReleaseExit is --check-images' exit when something needs another image than
// the release fetched (a release applies it), and CheckImagesMissingExit --hint's when compose
// requires a variable that is not set (neither a reload nor a release goes until it is): read
// by --vars' check (Applied.Word), between devopsy's pieces only.
const (
	CheckImagesReleaseExit = 3
	CheckImagesMissingExit = 4
)

// ImagesRebuildExit is --images restore's exit when an image the release builds is gone, which
// its script fetches and restores again: between devopsy's pieces only, every failure of
// devopsy's exiting 1.
const ImagesRebuildExit = 4

// SettingsRefusedExit is --release-settings' exit when it refused the environment it was
// given, having said why: the script then stops without a line of its own.
const SettingsRefusedExit = 3

// serverCheck refuses a server's devopsy lacking a feature the script
// needs ($devopsy_needs, WithNeeds), before anything else, naming @ref in
// the upgrade hint: one too old to list its features (features=) lacks
// them all. It leaves its --release-settings in $settings, which given
// t's project and compose name refuses one that is not the server user's
// to act on, only for a script on an environment (t.Path): a server's
// script acts on none, even by an environment's address, and defines setting, which prints
// one of them by its key. Its lines are a plain echo: the server's devopsy may lack --say.
func serverCheck(ref string, t *Target) string {
	upgrade := report.Fix("upgrade it:", "devopsy @"+ref+" --upgrade")
	risk := report.Fix("set " + FeatureCheckEnv + "=warn to go on at your own risk")
	env := ""
	if name := t.ComposeName(); t.Path != "" && name != "" {
		env = " " + Quote(t.Project.Name) + " " + Quote(name)
	}
	return `settings=$(devopsy --release-settings` + env + `) || { [ $? = ` + strconv.Itoa(SettingsRefusedExit) + ` ] || ` + echoLine(report.ErrorLevel, "the server's devopsy cannot tell its release settings", upgrade) + `; exit 1; }
# setting prints one of them, by its key.
setting() { printf '%s\n' "$settings" | sed -n "s/^$1=//p"; }
# What this script calls that the server's devopsy lacks (Needs).
server_features=" $(setting features) "
missing=
for f in ${` + needsEnv + `:-}; do
  case "$server_features" in *" $f "*) ;; *) missing="$missing${missing:+, }$f" ;; esac
done
if [ -n "$missing" ]; then
  if [ "${` + FeatureCheckEnv + `:-}" = warn ]; then
    ` + echoLine(report.WarnLevel, "the server's devopsy lacks what this needs ($missing): going on anyway ("+FeatureCheckEnv+"=warn), and it may fail halfway", upgrade) + `
  else
    ` + echoLine(report.ErrorLevel, "the server's devopsy lacks what this needs ($missing)", upgrade, risk) + `
    exit 1
  fi
fi
`
}

// Shown is how the operator's stdout and stderr show the streams of a session with a server
// (Show): Out and Err to write them to, Flush once the session ends.
type Shown struct {
	Out, Err io.Writer
	streams  []*report.Stream
	painted  []*report.ColorWriter
}

// Show is how a session with t's server shows on the operator's stdout and stderr: at a terminal
// as a stream each of the one report.Terminal, every row marked with the server (MarkName, apart
// from a sync's other server's, MarkApart), escaped, colored with Color; through a pipe as it
// came (a dump's bytes), painted alone with Color forced (report.Painted).
func Show(t *Target) *Shown {
	return show(t, os.Stdout, os.Stderr, isTerminal, Color, ColorForced, report.TTY(), "")
}

// ColorForced says colors are forced where there is no terminal (cli.ColorForced, no
// NO_COLOR): only then is a server's stream into a pipe or a file painted (report.Painted).
var ColorForced bool

// MarkPad is the width every stream's mark takes at least: a sync's two servers' marks alike.
var MarkPad int

var (
	markMu    sync.Mutex
	markNames = map[*Target]string{}
)

// MarkApart marks the rows of a sync's two servers, a and b, apart where their names would mark
// them alike (report.MarkNamesApart, two hosts of one domain), and alike wide (MarkPad).
func MarkApart(a, b *Target) {
	na, nb := report.MarkNamesApart(MarkName(a), MarkName(b))
	markMu.Lock()
	markNames[a], markNames[b] = na, nb
	markMu.Unlock()
	MarkPad = max(report.MarkWidth(na), report.MarkWidth(nb))
}

// markOf is the name t's rows are marked with: MarkApart's, else MarkName.
func markOf(t *Target) string {
	markMu.Lock()
	defer markMu.Unlock()
	if n, ok := markNames[t]; ok {
		return n
	}
	return MarkName(t)
}

func isTerminal(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// show is Show on out and err, either nil for none, the stream at a terminal keeping the marks of
// the rows a relay of that name passes on (report.Stream.Relays), none for "".
func show(t *Target, out, err *os.File, terminal func(*os.File) bool, color, forced bool, tt *report.Terminal, relay string) *Shown {
	s := &Shown{}
	pick := func(f *os.File) io.Writer {
		switch {
		case f == nil:
			return nil
		case terminal(f):
			st := tt.Stream(f, markOf(t), MarkPad, color, func() int { return termWidth(f) })
			if relay != "" {
				st.Relays(relay)
			}
			s.streams = append(s.streams, st)
			return st
		case forced:
			// A dump into a file, typed at a terminal, lands as it was.
			c := report.Painted(f)
			s.painted = append(s.painted, c)
			return c
		}
		return f
	}
	s.Out, s.Err = pick(out), pick(err)
	return s
}

// sessionWriters are what a session's stdout and stderr write to: a caller's writer as it is
// (parsed output, a file, a pipe), but the operator's own stream (nil) and any file that is a
// terminal through show, so no session that is not -t writes to the operator's terminal unmarked.
// A -t session's terminal is its command's own: nil there is the operator's stream as it is.
func sessionWriters(t *Target, stdout, stderr io.Writer, tty bool, terminal func(*os.File) bool, color bool, tt *report.Terminal, relay string) (out, errw io.Writer, shown *Shown) {
	out, errw = stdout, stderr
	if tty {
		return cmp.Or[io.Writer](out, os.Stdout), cmp.Or[io.Writer](errw, os.Stderr), nil
	}
	shownFile := func(w io.Writer, std *os.File) *os.File {
		if w == nil {
			return std
		}
		if f, ok := w.(*os.File); ok && terminal(f) {
			return f
		}
		return nil
	}
	outF, errF := shownFile(stdout, os.Stdout), shownFile(stderr, os.Stderr)
	if outF == nil && errF == nil {
		return out, errw, nil
	}
	shown = show(t, outF, errF, terminal, color, ColorForced, tt, relay)
	if outF != nil {
		out = shown.Out
	}
	if errF != nil {
		errw = shown.Err
	}
	return out, errw, shown
}

// Flush writes what the writers hold, and ends the server's rows.
func (s *Shown) Flush() {
	for _, c := range s.painted {
		c.Flush()
	}
	for _, st := range s.streams {
		st.Flush()
	}
}

// termWidth is f's columns, 0 when unknown.
func termWidth(f *os.File) int {
	w, _, err := term.GetSize(int(f.Fd()))
	if err != nil {
		return 0
	}
	return w
}

type relayKey struct{}

// WithRelay is ctx for a session whose server passes on another's rows through a relay of name
// (a sync's push, its child's: RelayName): the operator's stream keeps their marks.
func WithRelay(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, relayKey{}, name)
}

// RelayName is the name a sync's push relays its child's rows under (report.NewRelay), from the
// child's address as the operator named it: its login dropped.
func RelayName(address string) string {
	return cmp.Or(address[strings.LastIndex(address, "@")+1:], "child")
}

// MarkName is the name a session's rows are marked with: the alias as typed, else the server's
// host alone, as ServerRef names it, with no login, port or colon.
func MarkName(t *Target) string {
	if t == nil {
		return "server"
	}
	if t.Alias != "" {
		return t.Alias
	}
	if dest, _, ok := ParseServer(t.Host); ok {
		return dest[strings.LastIndex(dest, "@")+1:]
	}
	return "server"
}

// UpgradeHint is the command that upgrades t's server's devopsy.
func UpgradeHint(t *Target) string { return "devopsy @" + ServerRef(t) + " --upgrade" }

// ServerRef names t's server in hints, a server's command's included (--upgrade): the alias
// as typed, else the server alone (<host>:).
func ServerRef(t *Target) string {
	if t.Alias != "" {
		return t.Alias
	}
	return t.Host + ":"
}

// HintAddress is the address a hint to release, roll back, sync or
// restore names, in a script or on the operator's machine: the alias as
// typed when it has source: (it releases only from its checkout), the
// resolved one for an alias without (it cannot release at all), else the
// address as typed (TypedAddress), which works in the checkout it was
// typed in.
func HintAddress(t *Target) string {
	switch {
	case t.Alias != "" && t.Source != "":
		return t.Alias
	case t.Alias != "":
		return cmp.Or(t.Address, t.Name, t.Host)
	}
	return cmp.Or(t.Typed, t.Address, t.Name, t.Host)
}

// prelude adds, for release scripts, the checks, the release lock and
// the helpers they share: --destroy may remove $base meanwhile.
//
// Only the upload creates $base: an activation whose release went while
// it waited (--destroy, a failed first release, --releases remove)
// fails instead of making it again.
// closeProject keeps the project's directory in $root its user's alone, failing with a word
// when it cannot: under a root another user enters (a project user's, reaching its tree),
// what its releases and their containers write would be theirs to read.
func closeProject(project string) string {
	dir := `"$root"/` + Quote(project)
	return `chmod 700 ` + dir + ` 2>/dev/null || {
  devopsy --say error "$root/` + project + ` cannot be closed to other users, its owner another: its releases would be theirs to read"
  exit 1
}
`
}

func prelude(t *Target, create bool) string {
	return "set -eu\n" + basePrelude(t) + releasePrelude(t, create)
}

// releasePrelude is prelude past basePrelude.
func releasePrelude(t *Target, create bool) string {
	return `if ` + plainDir + `; then
  devopsy --say error "$base is a plain devopsy directory, not managed with releases: release and rollback do not apply"
  exit 1
fi
if [ -d "$base/current" ] && [ ! -L "$base/current" ]; then
  devopsy --say error "$base/current is a directory, not a link to a release" "containers of a failed release kept restarting and Docker recreated their bind mounts under it, as root" ` + sayRemedies(report.Fix("take them down, remove it, then release again:", "docker compose -p <project> down", `docker run --rm -v \"$base:/env\" alpine rm -rf /env/current`)) + `
  exit 1
fi
` + releaseLock(false, create) + closeProject(strings.SplitN(t.Path, "/", 2)[0]) + `mkdir -p "$base/releases" "$base/shared"
devopsy ` + MntReadyFlag + ` "$base"
# An upload cut off leaves its .tmp, none running while the lock is held,
# and so does an edit of the variables (sharedTemporaries).
# A watcher's file goes with its script: a sync's holder arms its own
# before it waits for this lock.
rm -rf "$base"/releases/*.tmp
for st in ` + strings.Join(sharedTemporaries, " ") + `; do rm -f "$base/shared/$st"; done
for ws_f in "$base"/.devopsy-watch.*; do
  ws_p=${ws_f##*/.devopsy-}
  ws_p=${ws_p#*.}
  [ ! -e "$ws_f" ] || kill -0 "${ws_p%%.*}" 2>/dev/null || rm -f "$ws_f"
done
# make_current releases/<id>: current points at its code.
make_current() { ln -sfn "$1/` + CodeDir + `" "$base/current.new" && mv -Tf "$base/current.new" "$base/current"; }
`
}

// UploadScript extracts a release from stdin, under the release lock,
// and prints its id on stdout, its only output there: chosen by the
// server's devopsy (ReleaseIDFlag), never the operator's clock.
//
// A release of a marked environment that does not sync (syncs false) is
// refused here, under the lock, before LockedMarker: devopsy sends no tar
// and no release is left, with no session of its own to find the mark.
// One that syncs goes on: the sync is the fix (partialGuard refuses the
// rest at activation).
func UploadScript(t *Target, syncs bool) string {
	guard := ""
	if !syncs {
		guard = `if [ -e "$base/` + SyncStartedFile + `" ] || [ -e "$base/` + SyncTakenFile + `" ]; then
  devopsy --say error "@` + TypedAddress(t) + `'s data is from a sync that did not complete, and nothing runs on it until one does: nothing released" ` + syncFixes(t) + `
  exit 1
fi
` + markRefusal(t, "nothing released", syncFixes(t, releaseSyncFix(t)), "exit 1")
	}
	// What every release needs of the server, before the lock is taken or $base made: a
	// refusal leaves nothing.
	ready := devopsyCall("", []string{ServerReadyFlag, ServerRef(t)}, false) + "\n"
	return "set -eu\n" + basePrelude(t) + ready + releasePrelude(t, true) + guard + lockedGate(false, "") + `id=$(devopsy ` + ReleaseIDFlag + ` "$base/releases")
rel="$base/releases/$id"
[ ! -e "$rel" ] || { devopsy --say error "release $id exists already on $base"; exit 1; }
rm -rf "$rel.tmp"
mkdir -p "$rel.tmp"
# -m: extraction time, not archive times (clock skew warnings; builds use
# content, not times). Guarded: a session gone silently would leave tar
# waiting, the release lock held, until TCP gives up. A failure takes the
# .tmp along: nothing of a cut upload stays.
if ! devopsy ` + StdinGuardFlag + ` | tar -xzmf - -C "$rel.tmp"; then
  rm -rf "$rel.tmp"
  exit 1
fi
# Pending until its activation switches to it: one that never gets there
# (cut, interrupted, its session gone) is never rolled back to nor kept.
: >"$rel.tmp/` + PendingFile + `"
mv "$rel.tmp" "$rel"
echo "$id"
`
}

// ReleaseIDFlag is the hidden devopsy flag that prints a new release's
// id (NextReleaseID) for the releases in a directory.
const ReleaseIDFlag = "--release-id"

// ReleaseIDFormat is a release id: a UTC second, 20261019214911.
var ReleaseIDFormat = regexp.MustCompile(`^[0-9]{14}$`)

const releaseIDLayout = "20060102150405"

// NextReleaseID is a new release's id: now's second, or a second past the
// newest of ids when that is not earlier. Why: ids order releases (pruning,
// rollbacks, --releases), so a release is always newer than every one
// there, whether two land in one second or older ids came from another
// clock (an operator's, before the server chose them).
func NextReleaseID(now time.Time, ids []string) string {
	next := now.UTC().Truncate(time.Second)
	for _, id := range ids {
		if !ReleaseIDFormat.MatchString(id) {
			continue
		}
		if t, err := time.Parse(releaseIDLayout, id); err == nil && !t.Before(next) {
			next = t.Add(time.Second)
		}
	}
	return next.Format(releaseIDLayout)
}

// Phases are the remote parts of a release's or rollback's steps, as
// devopsy arguments.
type Phases struct {
	// Before runs in the current release, before anything changes.
	Before [][]string
	// Prepare runs in the new (or restored) release before it goes live.
	Prepare [][]string
	// Run runs once it is current. When it fails, current goes back to
	// the previous release, restarted with its own steps (ReleaseStepsFlag).
	Run []string
	// After runs in the current release once it is live.
	After [][]string
}

// RemotePhases are the remote phases of steps.
func RemotePhases(steps *Steps) Phases {
	p := Phases{Run: StepArgs(steps.Run)}
	for _, c := range Commands(steps.Before, true) {
		p.Before = append(p.Before, StepArgs(c))
	}
	for _, c := range steps.Prepare {
		p.Prepare = append(p.Prepare, StepArgs(c))
	}
	for _, c := range Commands(steps.After, true) {
		p.After = append(p.After, StepArgs(c))
	}
	return p
}

// failureReport says, after a failed run or sync, what the release's
// containers were left as, before anything replaces them: the restart of
// the previous release recreates every container whose image or config
// differs, and a failed first release takes them all down (firstDown),
// so their state, health checks and logs would go with them, and --log
// would only say that something failed. It goes where the script's
// output goes, the server's log from the switch on: one detail line per
// container, then, for each one but those running without a failing
// health check (none, or healthy) and those exited or created with 0 (a
// one-shot init's, one never started), its last health checks (Docker
// keeps five) and its last 100 log lines. A restarting container shows
// its last exit code, 0 too when what it runs exits cleanly: still a
// failure. A function, so set -- only changes its own arguments.
func failureReport(projectName string) string {
	ps := devopsyCall(projectName, []string{"--", "--profile", "*", "ps", "-a", "--format", "{{.Name}} {{.Service}} {{.State}} {{.ExitCode}} {{.Health}}"}, false)
	logs := devopsyCall(projectName, []string{"--", "--profile", "*", "logs", "--no-color", "--tail", "100"}, false)
	health := Quote(`{{if .State.Health}}{{range .State.Health.Log}}{{.End.Format "15:04:05"}} exit {{.ExitCode}}: {{json .Output}}{{println}}{{end}}{{end}}`)
	return `  failure_report() {
    fr_ps=$(cd "$base/current" && ` + ps + `) || fr_ps=
    fr_bad= fr_badc=
    set --
    while read -r fr_name fr_svc fr_state fr_code fr_health; do
      [ -n "$fr_svc" ] || continue
      if [ "$fr_state" = running ]; then
        set -- "$@" "$fr_svc: running${fr_health:+, $fr_health}"
        case $fr_health in ''|healthy) continue ;; esac
      else
        set -- "$@" "$fr_svc: $fr_state ($fr_code)"
        case $fr_state:$fr_code in exited:0|created:0) continue ;; esac
      fi
      fr_bad="$fr_bad $fr_svc" fr_badc="$fr_badc $fr_name"
    done <<FR_EOF
$fr_ps
FR_EOF
    [ $# = 0 ] || devopsy --say info "the containers when $failed failed:" "$@" || true
    for fr_c in $fr_badc; do
      fr_h=$(docker inspect -f ` + health + ` "$fr_c" 2>/dev/null) || fr_h=
      [ -z "$fr_h" ] || devopsy --say info "the last health checks of $fr_c:" "$fr_h" || true
    done
    [ -z "$fr_bad" ] || { devopsy --say info "the last logs of$fr_bad:" || true; (cd "$base/current" && ` + logs + ` $fr_bad) || true; }
  }
  failure_report
`
}

// firstDown takes down what a failed first release started (its run step,
// a sync's import), where a later release's restart of the previous one
// would replace it: with nothing current, nothing else would. What they
// were left as went first, into the server's log (failureReport), since
// the down takes it with the containers; volumes and mnt stay, like the
// release's directory. Never a stop: a stopped container with restart:
// always starts again with Docker, and its bind mounts through current,
// gone, would come back as root's directories (prelude refuses a current
// that is one).
func firstDown(projectName string) string {
	return `    (cd "$base/current" && ` + devopsyCall(projectName, []string{"--", "--profile", "*", "down", "--remove-orphans"}, false) + `) || devopsy --say warning "taking down what the release started failed ($?): it may still run"
`
}

// followOutput runs where a script must go on whatever happens to its
// session: right after a release's switch, from where it goes live, or
// fails and brings the previous release back (after the sync, in a
// release that syncs: the sync has its own way through a drop, and its
// copy's lines come through the push), and before a sync's run step. A session
// gone without a signal (CI's -T) kills whatever writes to it next: the
// shell, compose, the switch back halfway. So the output goes to a file
// ($out: ServerLogFile, appended after a LogSection line; the operator's
// devopsy stops logging at SwitchMarker, which is written even with the
// session gone: PIPE is ignored by then), both streams in their order,
// and a tail copies it to the session's stderr: only the tail dies with
// it. A tag (time and pid) on the LogSection line and the marker ties
// this part to the session log's anchor. No tail once a sync found
// devopsy gone (sync_gone: stderr is .devopsy-sync.log by then). The
// tail ends once it has copied everything the script wrote: it watches a
// sleeper (--pid), never the shell, which only its parent may reap (a
// zombie is alive to --pid, as to kill -0). The EXIT trap, which keeps
// the exit status, ends and reaps the sleeper and waits for the tail (on
// a -t session the pty hangs up as soon as the shell exits, which cut the
// last lines); a helper that finds the shell gone without its trap
// (killed) ends the sleeper, whoever reaps it then. Each waits for the
// tail at most fo_wait tenths of a second, then kills it: a session that
// stalls must not keep the shell, and its locks, waiting. The tail and
// the helper are killed with SIGKILL: they start while the script ignores
// INT, TERM and HUP (from the fetch to the run step), which they inherit.
// None of the three holds the locks (5, 6, 8, 9: a lock the script drops
// before its run step must go then) nor the sync's answer. Without GNU's
// tail (macOS, in tests), as before.
const followOutput = `if tail --version >/dev/null 2>&1; then
  (umask 077; : >>"$out")
  fo_tag="${fo_tag:-$(date -u '+%Y%m%d%H%M%S').$$}"
  echo "` + LogSection + `$(date -u '+%Y-%m-%d %H:%M:%S') $fo_tag" >>"$out" || true
  if [ -z "${sync_gone:-}" ]; then
    fo_off=$(wc -c <"$out")
    fo_wait=50
    # fo_live: $1 runs and is no zombie.
    fo_live() { fo_st=$(sed -n 's/^State:[[:space:]]*//p' /proc/$1/status 2>/dev/null) && [ -n "$fo_st" ] && [ "${fo_st%% *}" != Z ]; }
    # fo_drain: the tail's end once its sleeper is gone, waited for at most fo_wait tenths.
    fo_drain() { fo_n=0; while fo_live $fo_tp && [ $fo_n -lt $fo_wait ]; do sleep 0.1; fo_n=$((fo_n + 1)); done; kill -9 $fo_tp 2>/dev/null || true; }
    sleep infinity </dev/null >/dev/null 2>&1 3<&- 5>&- 6>&- 8>&- 9>&- &
    fo_sl=$!
    tail -c +$((fo_off + 1)) -s 0.2 --pid=$fo_sl -f "$out" </dev/null 3<&- 5>&- 6>&- 8>&- 9>&- >&2 &
    fo_tp=$!
    ( while fo_live $$; do sleep 1; done
      kill -9 $fo_sl; fo_drain ) </dev/null >/dev/null 2>&1 3<&- 5>&- 6>&- 8>&- 9>&- &
    fo_hp=$!
    echo "` + SwitchMarker + ` $fo_tag" >&2 || true
    # fo_end: the part's end, once the tail relayed the rest: in the server's log alone.
    fo_end() { devopsy --say info "the server's part ended at $(date -u '+%Y-%m-%d %H:%M:%S') UTC, exit $1" || true; }
    trap 'fo_s=$?; kill -9 $fo_hp 2>/dev/null || true; kill -9 $fo_sl 2>/dev/null || true; wait $fo_sl 2>/dev/null || true; fo_drain; wait $fo_tp 2>/dev/null || true; fo_end $fo_s; [ "$fo_s" != 255 ] || fo_s=254; exit $fo_s' EXIT
  fi
  exec >>"$out" 2>&1
fi
`

// ImagesAcceptEnv names, space-separated, the services whose image an
// activation, a sync's holder, an import or a --no-code restore lets
// through the checks against their data's history when they refuse it
// (img check, record, restore, sync-check, sync-done; --check-images
// --restore and the restore's data step): the operator's --accept-image.
const ImagesAcceptEnv = "DEVOPSY_INTERNAL_IMAGES_ACCEPT"

// WatchEnv tells an activation that its stdin stays open for as long as
// the operator's devopsy runs (a pipe it keeps), so EOF there means the
// session is gone: activations are always -T, whose drop sends no
// signal.
const WatchEnv = "DEVOPSY_INTERNAL_WATCH"

// WatchSessionFlag is the hidden devopsy flag that watches a session's
// stdin on the server (watchSession).
const WatchSessionFlag = "--watch-session"

// watchSession starts devopsy --watch-session in the background on the
// session's stdin (only fd 4 reaches it: a background job's stdin is
// /dev/null), and gives every command after it /dev/null as stdin, so
// none can eat or wait on what comes in. With answer (a sync), what
// comes in reaches the script's fd 3 through a fifo: devopsy's go or
// abort, EOF when the session is gone. Armed, the session's end before
// the switch sends SIGTERM to the script's group (the shell leads one
// under sshd; else the shell alone): before the fetch the script just
// ends (its release is pending since the upload), during it fetch_sig's
// trap undoes the fetch, at once rather than at the next write, a build
// later. Taking $ws_armed (the watcher takes it before it signals),
// right before the switch, disarms it: from there on a release finishes
// whatever happens to its session (followOutput). A plain release is
// armed when its stdin is the operator's pipe (WatchEnv: always, from
// devopsy; until October 2026 a -t session was armed on its terminal,
// whose hangup reached the shell alone, which ran its trap only once the
// build ended); with answer (a release that syncs, a sync's holder)
// always, its stdin the answer's pipe. A holder disarms once it holds
// the release lock and the parent's image (waitBeat): past that a
// SIGTERM would stop it halfway through restoring.
func watchSession(answer bool) string {
	args := `"$$"`
	s := `ws_armed="$base/.devopsy-watch.$$"
rm -f "$ws_armed" "$ws_armed.off" "$ws_armed.fired"
`
	if answer {
		// Both ends open before the watcher starts, the read end on fd 3,
		// the write end (5, read-write: it never waits) handed to the
		// watcher and closed here: the watcher is the only writer, so its
		// end is EOF, and no open ever waits for the other side.
		s += `ws_fifo="$base/.devopsy-sync.answer.$$"
rm -f "$ws_fifo"
mkfifo "$ws_fifo"
exec 5<>"$ws_fifo" 3<"$ws_fifo"
rm -f "$ws_fifo"
`
		args += ` --answer-fd 5`
	}
	// With devopsy's heartbeat, a silence is the session gone: a
	// holder's waits longer than the push it answers for.
	beats := QuietBeats
	if answer {
		beats = HolderQuietBeats
	}
	args += ` ${` + HeartbeatEnv + `:+--heartbeat $((` + HeartbeatEnv + ` * ` + strconv.Itoa(beats) + `))}`
	start := `exec 4<&0 </dev/null
devopsy ` + WatchSessionFlag + ` ` + args + ` --armed "$ws_armed" <&4 4<&- 3<&- 8>&- 9>&- >/dev/null 2>&1 &
watch_pid=$!
exec 4<&-
`
	if answer {
		start += "exec 5>&-\n"
	}
	if answer {
		return s + `: >"$ws_armed"
` + start
	}
	return s + `if [ -n "${` + WatchEnv + `:-}" ]; then
  : >"$ws_armed"
` + start + `fi
`
}

// partialGuard refuses a release or rollback (then runs refuse) on a
// partial copy from a sync, which nothing runs on: only a sync completes
// it; or on an import that did not complete, with its own ways out. A
// holder that never decided (killed) left its files, settled first.
func partialGuard(t *Target, projectName, refuse string) string {
	return `if [ -n "$prev" ]; then
` + settleSync(projectName) + `fi
` + markRefusal(t, "nothing changed", syncFixes(t, releaseSyncFix(t)), refuse)
}

// recoverFetch finishes what a release's fetch killed outright left (img
// recover: the release marked failed, what it got bookmarked), under the
// release lock, before anything runs current's images: every script that
// runs or restores them. releaseImages defines img and image_lock.
const recoverFetch = `if ls "$base"/releases/*/` + FetchingFile + ` >/dev/null 2>&1 && image_lock shared restoring; then
  img recover "$base"
  image_unlock
fi
`

// releaseSnapshotSetup is a release's part before its fetch when its
// environment takes release snapshots and something is current: the
// effective keep checked (one would remove the snapshot with its own
// release), the sync and snapshot locks, the check (3: skipped, said),
// the snapshot's id, the server log made (a full disk fails here), and
// not_live's hook, which starts what a stopped pass left stopped.
func releaseSnapshotSetup(t *Target, projectName string, restore bool) string {
	// A restore holds the sync and snapshot locks already, to its end.
	notLive := "not_live " + strconv.Itoa(LockGaveUpExit) + " " + NotLiveSaid
	locks := indent(syncLock("", notLive)+snapshotLockOr(false, notLive), "  ")
	unlock := "    exec 6>&- 5>&-\n"
	if restore {
		locks, unlock = "", "    :\n"
	}
	return `rs_id=
if [ -n "$prev" ]; then
  # A release that syncs runs no partialGuard: a killed holder's files are
  # settled (into a mark) before the check reads it.
` + settleSync(projectName) + `  export ` + snapshotEnv(t, t.SnapshotsManual.Keep) + `
  rs_k=` + strconv.Itoa(t.Keep) + `
  [ "$rs_k" -gt 0 ] || rs_k=$keep
  [ "$rs_k" -le "$max_keep" ] || rs_k=$max_keep
  if [ "$rs_k" -le 1 ]; then
    devopsy --say error "this server keeps 1 release (releases: keep), and a release snapshot goes with the release it belongs to: keep 2 or more, or turn release snapshots off"
    not_live 1 ` + NotLiveSaid + `
  fi
` + locks + `  (umask 077; mkdir -p "$snaps")
` + indent(releaseCheck(`(cd "$base/current" && `+devopsyCall(projectName, []string{SnapshotStepFlag, "release-check"}, false)+`)`, "not_live 1 "+NotLiveSaid), "  ") + `  if [ -n "$rs_id" ]; then
    # A take from here to its detached tar's end, which keeps fd 6: the
    # holding file says so to --snapshots and --status.
    : >"$base/` + SnapshotHoldingFile + `"
    (umask 077; : >>"$rel/` + ServerLogFile + `") || not_live 1 "the server log's creation"
    not_live_hook() {
` + indent(settleTaken(projectName), "      ") + `    }
  else
` + unlock + `  fi
fi
`
}

// releaseTarDetached is shell starting a release snapshot's tars ($rs_id's, --snapshot-step
// release-tar) detached from the session, in its own session where setsid exists, its output
// appended to log (a shell word): it holds none of the script's descriptors but the snapshot
// lock's (6), so neither a session's end nor its locks wait for it.
func releaseTarDetached(projectName, log string) string {
	return `rs_tar="cd \"\$base/current\" && echo \"` + LogSection + `\$(date -u '+%Y-%m-%d %H:%M:%S') snapshot.\$rs_id\" && COMPOSE_PROJECT_NAME=` + Quote(projectName) + ` exec nice devopsy ` + quoteAll([]string{SnapshotStepFlag, "release-tar"}) + ` \"\$rs_id\" $$"
if command -v setsid >/dev/null 2>&1; then
  base="$base" rs_id="$rs_id" setsid sh -c "$rs_tar" </dev/null >>` + log + ` 2>&1 3<&- 5>&- 7<&- 8>&- 9>&- &
else
  base="$base" rs_id="$rs_id" sh -c "$rs_tar" </dev/null >>` + log + ` 2>&1 3<&- 5>&- 7<&- 8>&- 9>&- &
fi
`
}

// releaseCheck is shell running check (--snapshot-step release-check, as its script runs a
// step) into $rs_id: the next snapshot's id when the release takes one, "" when it takes none
// (SnapshotSkippedExit), refuse run on any other failure.
func releaseCheck(check, refuse string) string {
	return `rs=0
` + check + ` || rs=$?
case $rs in
  0) rs_id=$(devopsy ` + ReleaseIDFlag + ` "$snaps") ;;
  ` + strconv.Itoa(SnapshotSkippedExit) + `) ;;
  *) ` + refuse + ` ;;
esac
`
}

// releaseSnapshotFirstPass starts a release snapshot's first pass (the
// mirror's, when it keeps one) beside the fetch.
func releaseSnapshotFirstPass(projectName string) string {
	return `  rs_pid=
  if [ -n "${rs_id:-}" ]; then
    (cd "$base/current" && ` + devopsyCall(projectName, []string{SnapshotStepFlag, "mirror"}, true) + `) &
    rs_pid=$!
  fi
`
}

// releaseSnapshotStopped, after a release's fetch went through and
// before its disarm (a session gone or a signal still cancels it, the
// services started again through not_live's hook): the first pass waited
// for, the stopped pass, which leaves the services stopped, and the tars
// from the mirror started detached, holding the snapshot lock alone and
// nothing of the session's (its output to the release's server log),
// then the locks this script held for it given up.
func releaseSnapshotStopped(projectName string, restore bool) string {
	unlock := "    exec 6>&- 5>&-\n"
	if restore {
		// A restore keeps them to its data step.
		unlock = ""
	}
	return `  if [ -n "${rs_pid:-}" ]; then
    rs_fp=0
    wait "$rs_pid" || rs_fp=$?
    [ "$fr" -ne 0 ] || fr=$rs_fp
  fi
  if [ -n "${rs_id:-}" ]; then
    if [ "$fr" -eq 0 ] && [ -z "$fetch_sig" ]; then
      (cd "$base/current" && ` + devopsyCall(projectName, []string{SnapshotStepFlag, "release-stopped"}, false) + ` "$rs_id" "$base/$prev" "$1") || fr=$?
      if [ "$fr" -eq 0 ]; then
` + indent(releaseTarDetached(projectName, `"$1/`+ServerLogFile+`"`), "        ") + `      fi
    fi
` + unlock + `  fi
`
}

// settleTaken starts again what a take's stopped pass left stopped (the record's stop and
// snapshot lines) as settleSync does, for a script whose take that is (not_live's hook, a
// --no-code restore's rd_unsnap): a sync's files are none of its business.
func settleTaken(projectName string) string {
	return `if grep -q -e '^snapshot ' -e '^stop ' "$base/` + SyncStateFile + `" 2>/dev/null; then
  (cd "$base/current" && ` + devopsyCall(projectName, []string{"--sync-services", "settle"}, false) + `) || true
fi
`
}

// indent is s with each line that is not empty after pad.
func indent(s, pad string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = pad + l
		}
	}
	return strings.Join(lines, "\n")
}

// settleSync settles what a sync's holder or a take killed outright left
// (--sync-services settle: a sync's files become its mark, a take's
// stopped services start), under the release lock, in the current
// release, before anything reads the mark.
func settleSync(projectName string) string {
	return `if ` + settleNeeded + `; then
  (cd "$base/current" && ` + devopsyCall(projectName, []string{"--sync-services", "settle"}, false) + `) || true
fi
`
}

// NoExit255 keeps a script's own exit status off 255, ssh's for a
// connection that failed or was lost (sshLost on the operator's side): a
// step that exits 255 (drush on a PHP error) ends the script with 254.
// followOutput's EXIT trap, which replaces this one, does the same.
const NoExit255 = "trap 'ec=$?; [ \"$ec\" != 255 ] || exit 254' EXIT\n"

// LogSection starts each activation's part of ServerLogFile, before its
// time (UTC, logTime's layout), where --log puts it among the session's
// lines.
const LogSection = "devopsy-log-section "

// SwitchMarker is the line followOutput prints on the session before its
// output goes to ServerLogFile: the operator's devopsy takes it out
// (LineMarker) and records nothing of the session after it, which the
// server's log has.
const SwitchMarker = "devopsy-internal-switch"

// LogAnchor is the session's log's line where it stops at SwitchMarker,
// followed by the marker's tag: --log puts the server's part with that
// tag (its LogSection line's) after it, so neither two machines' clocks
// nor a part whose session log was never saved decide where one goes.
const LogAnchor = report.Prefix + "from here, the server's own log (" + ServerLogFile + "):"

// LogServerPart separates LogReadScript's two logs.
const LogServerPart = "devopsy-internal-server-log"

// ImagesLock is a server user's image lock, in the directory its
// --release-settings names (images=, $images_dir in a script): the deploy
// user's release root, a project user's home. Shared while a release
// fetches and bookmarks its images or restores them, exclusive while one
// removes them (releaseImages). Images are the server's, shared by every
// project on it; a project user's are kept from the deploy user's
// removals by its claims' holds.
const ImagesLock = ".devopsy-images.lock"

// ImagesHolders is the directory where each holder of ImagesLock writes a
// file named after its shell's pid (start time, compose name, what it
// does), so whoever waits can say who holds it and for how long.
const ImagesHolders = ".devopsy-images.holders"

// HolderLine is a holder's file in ImagesHolders as image_lock writes its
// own and image_holders reads it: the time it took the lock, who (spaces as
// _) and what it does, for a holder in Go (the door's claim).
func HolderLine(at time.Time, who, doing string) string {
	return fmt.Sprintf("%d %s %s\n", at.Unix(), strings.ReplaceAll(who, " ", "_"), doing)
}

// ImagesLeftFile, in a project's directory, records the names Docker
// refused to remove (images.LeftFile): --releases lists them, and the
// project's removals retry them.
const ImagesLeftFile = images.LeftFile

// leftPath is ImagesLeftFile's path in a script, in t's project's directory
// under the release root: what --releases lists. The server's devopsy
// finds it the same way for everything that writes it (cmd/devopsy's
// serverImages), told nothing by the scripts.
func leftPath(t *Target) string {
	return `"$root"/` + Quote(strings.SplitN(t.Path, "/", 2)[0]) + `/` + ImagesLeftFile
}

// releaseImages defines the shell functions that give each release its own
// images. The rules are the server's devopsy's (--images,
// internal/images: bookmarks, restores, removals, the record), and so
// are the settings: the server's image lock and the project's record
// from its release root, the mode of each release from that release's
// own record (images.ModeOf); the script passes only the environment's
// name and the address for hints (an older server, which took them from
// the script, refuses: RecordModeFeature). The script keeps what needs
// the shell: the lock, which a fetch's children inherit, and fetching on
// a terminal.
//
//   - img <action> ...: devopsy --images for the environment (its compose
//     name).
//   - fetch_images <dir>: builds or pulls a release's images, by the
//     release's own mode (fetchImages).
//   - image_lock shared|exclusive <doing> [now] and image_unlock: the
//     server's image lock (ImagesLock) on fd 8, always taken after the
//     release lock (fd 9). With now it never waits; otherwise up to 10
//     minutes, naming the holders (image_holders). Returns LockGaveUpExit when it
//     could not take it in time (now: at once), 130 when a signal ended its wait,
//     and 1 when Docker does not answer a removal's take (removals need it, or
//     every image would look gone), $il_busy saying why. A flock ends with its
//     processes, so a holder that dies frees it; a fetch's children keep
//     it until they end, as they keep the release lock.
func releaseImages(projectName string, t *Target) string {
	fetch := fetchImages(projectName)
	name := t.ComposeName()
	if name == "" {
		name = projectName
	}
	holder := name
	if holder == "" {
		holder = "a release"
	}
	return fetch + `il_busy=
img() { ` + devopsyCall(projectName, []string{"--images", "--name", name, "--address", HintAddress(t)}, false) + ` ${` + ImagesAcceptEnv + `:+--accept "$` + ImagesAcceptEnv + `"} "$@"; }
image_holders() {
  ih=
  ih_now=$(date +%s)
  for ih_f in "$images_dir/` + ImagesHolders + `"/*; do
    [ -f "$ih_f" ] || continue
    if ! kill -0 "${ih_f##*/}" 2>/dev/null; then
      rm -f "$ih_f"
      continue
    fi
    read -r ih_since ih_who ih_what <"$ih_f" || continue
    ih_s=$((ih_now - ih_since))
    if [ "$ih_s" -ge 60 ]; then ih_t="$((ih_s / 60))m$((ih_s % 60))s"; else ih_t="${ih_s}s"; fi
    ih="${ih:+$ih, }$ih_who ($ih_what, $ih_t)"
  done
  echo "${ih:-another release}"
}
image_lock() {
  il_opt=
  [ "$1" = shared ] && il_opt=-s
  # This user's alone, one made open before closed: flock takes a read-only descriptor, and
  # another user's exclusive holder would hold every removal on the server. A chmod that
  # fails goes on, as imagesLockAt does: the open is what holds the lock.
  (umask 077 && : >>"$images_dir/` + ImagesLock + `" && chmod 600 "$images_dir/` + ImagesLock + `") 2>/dev/null || :
  exec 8>"$images_dir/` + ImagesLock + `"
  if ! ` + lockNow(8, "$il_opt ") + `; then
    if [ "${3:-}" = now ]; then
      il_busy="the server's images are in use by $(image_holders)"
      exec 8>&-
      return ` + strconv.Itoa(LockGaveUpExit) + `
    fi
    ` + timerStart("il_t") + `    devopsy --say info "waiting for the server's images, held by $(image_holders), up to 10 minutes"
    il_s=0
    flock -w 600 $il_opt 8 || il_s=$?
    if [ "$il_s" -ne 0 ]; then
      il_busy="the server's images are still held by $(image_holders)"
      exec 8>&-
      # Above 128, a signal ended the wait (Ctrl-C), not the 10 minutes: an interrupt.
      [ "$il_s" -le 128 ] || return 130
      devopsy --say error "$il_busy after 10 minutes"
      return ` + strconv.Itoa(LockGaveUpExit) + `
    fi
    ` + sayTook("il_t", `"done waiting for the server's images"`) + `  fi
  if [ "$1" = exclusive ] && ! il_said=$(docker version 2>&1 >/dev/null); then
    il_busy="Docker is not answering"
    # A project user's docker is the door: its refusal, in devopsy's own lines, as it said it.
    case $il_said in
      "` + report.Prefix + `"*) il_busy="the door refused" ; printf '%s\n' "$il_said" >&2 ;;
      *) [ "${3:-}" = now ] || devopsy --say error "$il_busy" ;;
    esac
    exec 8>&-
    # No wait gave up: a failure, as imagesLock.take's.
    return 1
  fi
  # Only for messages: a full disk must not fail the lock.
  mkdir -p -m 700 "$images_dir/` + ImagesHolders + `" 2>/dev/null && chmod 700 "$images_dir/` + ImagesHolders + `" 2>/dev/null || true
  (umask 077 && printf '%s %s %s\n' "$(date +%s)" ` + Quote(strings.ReplaceAll(holder, " ", "_")) + ` "$2" >"$images_dir/` + ImagesHolders + `/$$") 2>/dev/null || true
}
image_unlock() {
  rm -f "$images_dir/` + ImagesHolders + `/$$" 2>/dev/null || true
  exec 8>&-
}
`
}

// fetchImages defines fetch_images <dir>, which gets a release's images
// before it goes live, by the release's own mode (img mode: its record's,
// so a rollback's or a restart's fetch of a release made in another mode
// than the checkout's does what that release's did): build pulls the
// services without a build and builds the others, refreshing their base
// images; image pulls every service with an image, buildable ones
// included, so a tag missing from the registry fails there. Through
// `devopsy --`, past project commands named pull or build. Pulls are
// --quiet: without a terminal compose writes a line for each layer's
// every message.
//
// Either way every profile's services without a build are pulled too
// (ProfilePull): a tool run now and then (`--profile tools run --rm jq`)
// would otherwise keep the tag it pulled first, never its fixes. Pulled
// only: the listing stays the default services' (`config --images`), each
// tool bookmarked beside it (images.ToolsFile) and never pinned, and a
// profile's buildable services are neither built nor
// pulled, so a tool nobody pushed never fails a release. In build mode
// that is the same one pull; image mode pulls its default services'
// third-party images twice (a manifest request each, nothing
// downloaded), since Compose cannot pull a profile's non-buildable
// services and the default buildable ones in one call.
func fetchImages(projectName string) string {
	pull := devopsyCall(projectName, append([]string{"--"}, ProfilePull...), false)
	build := pull + " && " + devopsyCall(projectName, []string{"--", "build", "--pull"}, false)
	image := devopsyCall(projectName, []string{"--", "pull", "--quiet"}, false) +
		" && " + devopsyCall(projectName, append([]string{"--"}, ProfilePull...), false)
	// Never with devopsy's own compose file: a rollback's or a restart's
	// fetch is of the project's images, never of the holds the release's
	// last activation wrote, which may name an image nothing runs any more
	// (the restore decides the holds after). Image mode with none
	// (images.NoReleaseComposeEnv); build mode with the fetch's own
	// (img fetch-file, images.FetchComposeEnv), so each build lands under a
	// name only this fetch writes, which its record or restore adopts.
	return `fetch_images() {
  fi_mode=$(img mode "$1") || return
  ` + timerStart("fi_t") + `  if [ "$fi_mode" = ` + ModeImage + ` ]; then
    devopsy --say info "pulling images (image mode)"
    fi_cmd=` + Quote(image) + ` fi_env=` + images.NoReleaseComposeEnv + `
  else
    fi_builds=$(img fetch-file "$1") || return
    if [ "$fi_builds" = ` + images.FetchBuilds + ` ]; then
      devopsy --say info "pulling and building images (build mode)"
      fi_cmd=` + Quote(build) + `
    else
      # Nothing to build: compose's build would only warn that it has no service to build.
      devopsy --say info "pulling images (build mode, nothing to build)"
      fi_cmd=` + Quote(pull) + `
    fi
    fi_env=` + images.FetchComposeEnv + `
  fi
  # Compose's failure says only compose's lines: fi_failed tells the caller to say the
  # error (not on a signal, which says its own).
  (cd "$1/` + CodeDir + `" && export "$fi_env=1" && eval "$fi_cmd") || { fi_s=$?; [ -n "${fetch_sig:-}" ] || fi_failed=1; return "$fi_s"; }
  ` + sayTook("fi_t", `"images fetched"`) + `}
`
}

// ProfilePull is compose's arguments to pull every service without a
// build, every profile's included (fetchImages).
var ProfilePull = []string{"--profile", "*", "pull", "--quiet", "--ignore-buildable"}

// NotLive is not_live <code> [<what failed>|said|told], for a new release that does not go
// live: marked failed, so rollbacks skip it and keep never counts it. Its error is the
// default, naming what failed when given (a step, which says nothing of devopsy's when it
// fails), so a caller that passes nothing fails loud; "said" when the caller's command said
// its own error above, the outcome then an info line; "told" when devopsy on the operator's
// side says the outcome (a restore's data step past its first write: restoreOutcome),
// nothing. A first one leaves its environment's directory too: --destroy, or --releases
// remove failed, takes it away. $rel and $id are set.
var NotLive = `not_live() {
  ! command -v not_live_hook >/dev/null 2>&1 || not_live_hook
  touch "$rel/` + FailedFile + `"
  case ${2:-} in
    ` + NotLiveSaid + `) ` + saidOutcome("release $id not made current: nothing live changed, and the release stays on the server, marked failed") + ` ;;
    ` + NotLiveTold + `) ;;
    '') devopsy --say error "release $id not made current ($1)" "nothing live changed: the release stays on the server, marked failed" ;;
    *) devopsy --say error "release $id not made current: $2 failed ($1)" "nothing live changed: the release stays on the server, marked failed" ;;
  esac
  exit "$1"
}
`

// NotLiveSaid is not_live's second argument when what failed said its own error, and
// NotLiveTold when devopsy on the operator's side says the outcome.
const (
	NotLiveSaid = "said"
	NotLiveTold = "told"
)

// RollbackNotLive is not_live for a rollback, in NotLive's modes: the release it would
// restore stays as it was. Its error is the default, naming what failed when given (the
// restored release's steps, --release-steps, say none when one fails); "said" when what
// failed said its own, the outcome then info; "told", nothing.
var RollbackNotLive = `not_live() {
  case ${2:-} in
    ` + NotLiveSaid + `) ` + saidOutcome("nothing changed: current is still ${prev#releases/}") + ` ;;
    ` + NotLiveTold + `) ;;
    '') devopsy --say error "nothing changed: current is still ${prev#releases/}" ;;
    *) devopsy --say error "nothing changed: current is still ${prev#releases/}" "$2 failed ($1)" ;;
  esac
  exit "$1"
}
`

// PrepareScript runs devopsy --prepare-release (cli.PrepareRelease) in a
// new release before it becomes current, with not_live defined; %s is the
// call. It checks the project's devopsy.role is free on the host and writes
// its devopsy.import labels into the release's target.env, so rollbacks
// keep what each release had. Only for projects with those labels (outside
// comments).
const PrepareScript = `if grep -qsE '^[^#]*devopsy\.(role|import\.)' "$code"/.devopsy/compose.yaml "$code"/.devopsy/compose.override.y*ml; then
  (cd "$code" && %s) || not_live 1 ` + NotLiveSaid + `
fi
`

// enter changes to where commands run: the current release, or the path
// itself for a plain devopsy directory (a project maintained in place).
func enter(t *Target) string {
	return basePrelude(t) + `if [ -d "$base/current" ]; then
  cd "$base/current"
elif [ -d "$base/.devopsy" ]; then
  cd "$base"
else
  devopsy --say error "$base has no release and no .devopsy/ project" ` + releaseFirst(t, "") + `
  exit 1
fi
`
}

// RunScript runs args in the current release, or in a plain directory.
func RunScript(t *Target, projectName string, args []string) string {
	// The operator's own arguments, through "$@": never read as the
	// script's needs (Needs), since a server's devopsy that lacks one
	// says so itself.
	return "set -eu\n" + enter(t) + "set -- " + quoteAll(args) + "\n" + devopsyCall(projectName, nil, true) + `"$@"` + "\n"
}

// ShellScript opens the user's login shell where commands run: the current
// release, or the path itself for a plain directory.
func ShellScript(t *Target) string {
	return "set -eu\n" + enter(t) + `exec "${SHELL:-/bin/sh}" -l` + "\n"
}

// RootShellScript opens the user's login shell in the server's release
// root: --shell-host on a server named alone.
func RootShellScript(t *Target) string {
	return "set -eu\n" + basePrelude(t) + `cd "$root"
exec "${SHELL:-/bin/sh}" -l
`
}

// RootUserShellScript opens root's login shell in its home: --shell-host
// --root. Nothing of the deploy user's applies to root (its settings, its
// release root, devopsy in its PATH), so it reads none of them.
func RootUserShellScript() string {
	return `exec "${SHELL:-/bin/sh}" -l` + "\n"
}

// UpgradeScript replaces the server's devopsy, as the deploy user, who owns
// it (devopsy-server installs it so): devopsy --upgrade [version].
func UpgradeScript(args []string) string {
	return "set -eu\n" + devopsyCall("", append([]string{"--upgrade"}, args...), true) + "\n"
}

// VersionScript prints the server's devopsy --version, its first line naming the version:
// --match-server-version. Every release has it, so any server's devopsy answers.
func VersionScript() string {
	return "set -eu\n" + devopsyCall("", []string{"--version"}, true) + "\n"
}

// ReleasesScript prints one line per release, newest first: id, current
// or -, its state (- , failed, rolled-back, incomplete, in-progress,
// syncing or cut), its images (ImagesFile's names, each with =version or
// a short digest, space separated) and the record JSON, tab separated.
// First, the project's ImagesLeftFile, each line after left.
func ReleasesScript(t *Target) string {
	return "set -eu\n" + basePrelude(t) + fmt.Sprintf(`if `+plainDir+`; then
  devopsy --say error "$base is a plain devopsy directory, without releases"
  exit 1
fi
left=`+leftPath(t)+`
# awk ends every line: a last one cut short of its newline would take
# the first release's.
[ ! -s "$left" ] || awk -v t="$(printf '\t')" '{ print "left" t $0 }' "$left"
[ -d "$base/releases" ] || exit 0
cur=$(readlink "$base/current" 2>/dev/null || true)
syncing=; if `+SyncRunning+`; then syncing=1; fi
# An activation cut off past its switch (ActivatingFile, nothing holding
# the lock): the release it made current.
cut_id=; if read_activating && ! `+LockBusy+`; then cut_id=$act_id; fi
`+releasesListed+` | while read -r r; do
  c=-; [ "releases/$r/`+CodeDir+`" = "$cur" ] && c=current
  # A pending release is under way while its activation holds its
  # marker's lock (asked without waiting), whatever else marks it (it
  # is fetching), else it was cut off before its switch.
  p="$base/releases/$r/`+PendingFile+`"
  f=-
  # Through a redirection: flock's own open of a path creates the file,
  # which could bring the marker back on a release going live meanwhile.
  if [ -e "$p" ] && ! { flock -n -s 7; } 2>/dev/null 7<"$p" && [ -e "$p" ]; then
    f=in-progress
  else
    [ ! -e "$p" ] || f=incomplete
    # A release cut off mid-fetch is failed too, recovered or not.
    { [ -e "$base/releases/$r/`+FailedFile+`" ] || [ -e "$base/releases/$r/`+FetchingFile+`" ]; } && f=failed
    [ ! -e "$base/releases/$r/`+RolledBackFile+`" ] || f=rolled-back
    # The current release, while a sync into it runs.
    [ "$c" != current ] || [ -z "$syncing" ] || [ "$f" != - ] || f=syncing
    [ "$c" != current ] || [ "$r" != "$cut_id" ] || [ "$f" != - ] || f=cut
  fi
  # Names, each with its version or short digest (name=version): the
  # ids stay on the server.
  i=
  [ ! -f "$base/releases/$r/%s" ] || i=$(awk -F '\t' '$1 != "" { v = $6; if (v == "" && $5 != "") { v = $5; sub(/.*@/, "", v); v = substr(v, 1, 19) } n = $1 (v == "" ? "" : "=" v); if (!seen[n]++) printf "%%s ", n }' "$base/releases/$r/%s")
  printf '%%s\t%%s\t%%s\t%%s\t' "$r" "$c" "$f" "$i"
  [ ! -f "$base/releases/$r/%s" ] || tr -d '\n' < "$base/releases/$r/%s"
  echo
done
`, ImagesFile, ImagesFile, RecordFile, RecordFile)
}

// Release is one line of ReleasesScript's output.
type Release struct {
	ID              string
	Current, Failed bool
	// RolledBack: a rollback left it (images.RolledBackFile).
	RolledBack bool
	// Incomplete: uploaded, never made current, nothing running it now
	// (PendingFile); InProgress: the same while a release runs.
	Incomplete, InProgress bool
	// Syncing: current, while a sync into it runs (SyncRunning).
	Syncing bool
	// Cut: current, made so by an activation cut off past its switch
	// (ActivatingFile).
	Cut bool
	// Images are the names it runs (ImagesFile), each followed by = and
	// its version or short digest when the listing has one: what a
	// rollback to it restores, and what removing it may free.
	Images []string
	Record Record
}

// ParseReleases reads ReleasesScript's output, newest first.
func ParseReleases(out string) []Release {
	var rs []Release
	for _, line := range strings.Split(out, "\n") {
		parts := strings.SplitN(strings.TrimRight(line, "\r"), "\t", 5)
		if len(parts) < 3 || parts[0] == "left" {
			continue
		}
		r := Release{ID: parts[0], Current: parts[1] == "current", Failed: parts[2] == "failed", RolledBack: parts[2] == "rolled-back",
			Incomplete: parts[2] == "incomplete", InProgress: parts[2] == "in-progress", Syncing: parts[2] == "syncing", Cut: parts[2] == "cut"}
		if len(parts) > 3 {
			r.Images = strings.Fields(parts[3])
		}
		if len(parts) == 5 {
			_ = json.Unmarshal([]byte(parts[4]), &r.Record)
		}
		rs = append(rs, r)
	}
	return rs
}

// State is the release's state as --releases shows it, in capitals
// (FAILED, ROLLED BACK, INCOMPLETE, IN PROGRESS, SYNCING, CUT), empty for
// one that is fine.
func (r Release) State() string {
	switch {
	case r.Failed:
		return "FAILED"
	case r.RolledBack:
		return "ROLLED BACK"
	case r.Incomplete:
		return "INCOMPLETE"
	case r.InProgress:
		return "IN PROGRESS"
	case r.Syncing:
		return "SYNCING"
	case r.Cut:
		return "CUT"
	}
	return ""
}

// cells are the release as --releases lists it, quoted as they show
// (report.Copyable): * for the current one and its id, who, mode,
// branch@commit, a restore's snapshot, and its state.
func (r Release) cells() []string {
	mark := " "
	if r.Current {
		mark = "*"
	}
	src := r.Record.Mode
	if r.Record.Commit != "" {
		short := r.Record.Commit
		if len(short) > 10 {
			short = short[:10]
		}
		src += " " + r.Record.Branch + "@" + short
		if r.Record.Dirty {
			src += "+dirty"
		}
	}
	if r.Record.Restore != "" {
		src += ", restore of snapshot " + r.Record.Restore
	}
	return []string{report.Copyable(mark + " " + r.ID), report.Copyable(r.Record.By), report.Copyable(src), r.State()}
}

// ReleasesGrid lays out rs as --releases lists them, in columns, each
// release's images on the line under it when images is set, in a box with
// borders.
func ReleasesGrid(rs []Release, images, borders bool) *layout.Grid {
	g := &layout.Grid{}
	if borders {
		g.Border = layout.Box
	}
	// Each release's images on the line under it, with borders as
	// without: a row across a box, which widens no column for the others.
	for _, r := range rs {
		g.Rows = append(g.Rows, layout.Row{Cells: layout.Cells(r.cells()...)})
		if !images || len(r.Images) == 0 {
			continue
		}
		shown := make([]string, len(r.Images))
		for i, img := range r.Images {
			// name=version: the version or short digest the release ran.
			if ref, v, ok := strings.Cut(img, "="); ok {
				img = ref + " (" + v + ")"
			}
			shown[i] = report.Copyable(img)
		}
		g.Rows = append(g.Rows, layout.Row{Indent: 4, Cells: []layout.Cell{{Text: strings.Join(shown, " "), Span: true}}})
	}
	return g
}

// Left is an image a removal could not remove, from ImagesLeftFile.
type Left struct {
	Time            time.Time
	Name, Release   string // the compose name and release that listed it
	Ref, Image, Why string
}

// ParseLeft reads ReleasesScript's left lines.
func ParseLeft(out string) []Left {
	var ls []Left
	for _, line := range strings.Split(out, "\n") {
		parts := strings.SplitN(strings.TrimRight(line, "\r"), "\t", 7)
		if len(parts) != 7 || parts[0] != "left" {
			continue
		}
		sec, _ := strconv.ParseInt(parts[1], 10, 64)
		ls = append(ls, Left{Time: time.Unix(sec, 0).UTC(), Name: parts[2], Release: parts[3], Ref: parts[4], Image: parts[5], Why: parts[6]})
	}
	return ls
}

// FormatReleases turns ReleasesScript output into a table (in a box with
// borders, widening up to wide, the terminal's width, 0 for none), each
// release's images on the line under it, then the project's images left
// behind.
func FormatReleases(out string, borders bool, wide int) string {
	var b strings.Builder
	g := ReleasesGrid(ParseReleases(out), true, borders)
	g.MaxWidth = wide
	b.WriteString(g.String())
	if b.Len() == 0 {
		b.WriteString("No releases yet.\n")
	}
	// A name kept while a release's tool runs by it is no failure: under a heading of its own.
	var left, kept []Left
	for _, l := range ParseLeft(out) {
		if l.Why == images.ToolKeeps {
			kept = append(kept, l)
		} else {
			left = append(left, l)
		}
	}
	for _, g := range []struct {
		head string
		ls   []Left
	}{
		{"Images the project's removals left (each pruning retries):", left},
		{"Images kept after their release went, for the tools still running on them (each pruning removes one once no tool runs on it):", kept},
	} {
		if len(g.ls) == 0 {
			continue
		}
		b.WriteString("\n" + g.head + "\n")
		// Each name and what it is of in columns, why under it, quoted as
		// they show: the server's file holds them.
		names := &layout.Grid{}
		for _, l := range g.ls {
			names.Rows = append(names.Rows, layout.Row{Indent: 2, Cells: layout.Cells(report.Copyable(l.Ref),
				report.Copyable(l.Name)+", release "+report.Copyable(l.Release)+", "+l.Time.Format("2006-01-02 15:04"))})
			if l.Why != images.ToolKeeps {
				names.Rows = append(names.Rows, layout.Row{Indent: 4, Cells: []layout.Cell{{Text: report.Copyable(l.Why), Span: true}}})
			}
		}
		b.WriteString(names.String())
	}
	return b.String()
}

// ReleasesRemoveScript removes releases by id, under the release lock and
// the server's image lock (exclusive, waiting up to 10 minutes): a
// fetch cut off is recovered first (img recover), then every id is
// checked again, refusing them all when one is gone or current, then each
// release's images (img remove) and directory go, and img prune
// runs once.
//
// goneOK (the ids came from failed) passes over a release a pruning took
// meanwhile.
func ReleasesRemoveScript(t *Target, projectName string, ids []string, goneOK bool) string {
	flag := ""
	if goneOK {
		flag = "--gone-ok "
	}
	return "set -eu\n" + basePrelude(t) + `if [ ! -d "$base/releases" ]; then
  devopsy --say error "$base has no releases"
  exit 1
fi
` + releaseLock(false, false) + releaseImages(projectName, t) + `prev=$(readlink "$base/current" 2>/dev/null || true)
prev=${prev%/` + CodeDir + `}
image_lock exclusive removing || { il_rc=$?; ` + saidOutcome("nothing removed") + `; exit "$il_rc"; }
` + lockedGate(true, "image_unlock; ") + `img recover "$base"
# Every id checked first (gone, current: nothing removed), then each with
# its images (images.RemoveReleases).
rr=0
img remove-releases ` + flag + `"$base" ` + quoteAll(ids) + ` || rr=$?
[ "$rr" -ne 0 ] || img prune
image_unlock
exit "$rr"
`
}

// SSH runs a script on the target's host with `sh -c`. DEVOPSY_SSH_COMMAND
// replaces "ssh", like GIT_SSH_COMMAND (for example
// "ssh -i key -o UserKnownHostsFile=known_hosts" in CI). It returns the
// remote exit code.
func SSH(t *Target, script string, stdin io.Reader, stdout io.Writer, tty bool) (int, error) {
	return SSHLog(t, script, stdin, stdout, tty, nil)
}

// SSHAllowPasswordEnv, set to anything but 0 or false, lets a session ask
// for a password: SSHOptions refuse one otherwise.
const SSHAllowPasswordEnv = "DEVOPSY_SSH_ALLOW_PASSWORD"

// SSHOptions go before every session's own arguments, after
// DEVOPSY_SSH_COMMAND, whose own options come first on the command line
// (SSHCommand) and so win: ssh keeps the first value of each.
// No password unless SSHAllowPasswordEnv: a devopsy server takes keys only,
// so a prompt means a missing key, and it would come in the middle of a
// release's sessions, or with a child's services stopped for a sync. A
// passphrase and a new host key are still asked for. Then connectOptions.
func SSHOptions() []string {
	// devopsy's sessions never need the host's port forwardings from
	// ~/.ssh/config: each one would try to bind them again, and warn that
	// they are in use while another session (or the user's own) holds them.
	opts := []string{"-o", "ClearAllForwardings=yes"}
	if v := os.Getenv(SSHAllowPasswordEnv); v == "" || v == "0" || strings.EqualFold(v, "false") {
		opts = append(opts, "-o", "PasswordAuthentication=no", "-o", "KbdInteractiveAuthentication=no")
	}
	// Never the operator's agent, whatever an ssh config says (a Host *
	// with ForwardAgent yes): a session's user, a project user's above
	// all, would reach every server its keys open. --ssh-option, before
	// these, is how a person asks for it.
	opts = append(opts, "-o", "ForwardAgent=no")
	return append(opts, connectOptions()...)
}

// connectOptions bound every session's connection, the operator's and the
// parent's to a child (ChildSSH): a host out of reach fails in 30
// seconds, not after the TCP timeout (a log's save once waited minutes
// with nobody to tell, a sync with the parent's services stopped); and a
// keepalive, since a session can stay quiet for long (a sync's holder for
// the whole copy, an export's data pausing) and a NAT or firewall dropping
// it would abort a sync halfway, or leave a push writing into a child
// already restored. Every 3 beats of the heartbeat (HeartbeatEvery: 15
// seconds), 3 missed ending it, so the end-to-end tests' shorter beat
// keeps the order between the push's silence, the operator noticing and
// the holder's silence.
func connectOptions() []string {
	return []string{"-o", "ConnectTimeout=30", "-o", "ServerAliveInterval=" + strconv.Itoa(3*int(HeartbeatEvery().Seconds())), "-o", "ServerAliveCountMax=3"}
}

// SSHLog is SSH, also copying the session's output, both streams, to log.
func SSHLog(t *Target, script string, stdin io.Reader, stdout io.Writer, tty bool, log io.Writer) (int, error) {
	return SSHWith(t, nil, script, stdin, stdout, tty, log)
}

// SSHWith is SSHLog with extra ssh options before SSHOptions, so they win
// (--shell-host --root's -l root).
func SSHWith(t *Target, extra []string, script string, stdin io.Reader, stdout io.Writer, tty bool, log io.Writer) (int, error) {
	return SSHContext(context.Background(), t, extra, script, stdin, stdout, tty, log)
}

// SSHContext is SSHWith ended when ctx is done: ssh gets
// SIGTERM, which closes the session, and SIGKILL after SSHKillDelay. Its
// output is cut then too, should something it started still hold it.
func SSHContext(ctx context.Context, t *Target, extra []string, script string, stdin io.Reader, stdout io.Writer, tty bool, log io.Writer) (int, error) {
	return SSHStreams(ctx, t, extra, script, stdin, stdout, nil, tty, log)
}

// SSHStreams is SSHContext with the session's stderr to stderr too, when
// not nil, instead of the terminal's.
func SSHStreams(ctx context.Context, t *Target, extra []string, script string, stdin io.Reader, stdout, stderr io.Writer, tty bool, log io.Writer) (int, error) {
	ttyFlag := "-T"
	if tty {
		ttyFlag = "-t"
	}
	// The script's needs, read from the script alone: the lines added below are values, the
	// operator's command among them, never a script's own words.
	needs := needsLine(script, alsoNeeds(ctx)...)
	script = sessionExports(t, os.Getenv("NO_COLOR") != "") + script
	if Color {
		script = ColorEnv + "=1; export " + ColorEnv + "\n" + script
	}
	if os.Getenv(FeatureCheckEnv) == "warn" {
		// Exported: the server's own devopsy calls check the same way.
		script = "export " + FeatureCheckEnv + "=warn\n" + script
	}
	script = needs + script
	// extra first: ssh keeps the first value, so a session's own option
	// (--shell-host --root's -l root) wins over SSHOptions.
	args := append(append(append(extra[:len(extra):len(extra)], SSHOptions()...), ttyFlag), SSHArgs(t.Host)...)
	args = append(args, "sh -c "+Quote(script))
	if Trace != nil {
		// As ssh gets them, but devopsy's own options and the script.
		Trace.Debug("ssh " + strings.Join(append(append(extra[:len(extra):len(extra)], ttyFlag), SSHArgs(t.Host)...), " "))
		Trace.Trace("running:\n" + strings.TrimRight(script, "\n"))
	}

	cmd := SSHCommand(args...)
	if ctx.Done() != nil {
		cmd = SSHCommandContext(ctx, args...)
	}
	if ctx.Value(noInterruptKey{}) != nil {
		// ssh keeps an inherited SIG_IGN for SIGINT: a terminal's Ctrl-C
		// reaches devopsy alone, which ends the session in its order.
		if sh, err := exec.LookPath("sh"); err == nil {
			cmd.Args = append([]string{"sh", "-c", `trap '' INT; exec "$@"`, "sh"}, cmd.Args...)
			cmd.Path = sh
		}
	}
	cmd.Stdin = stdin
	if stdin == nil {
		cmd.Stdin = os.Stdin
	}
	// The terminal gets the session's lines as Show writes them; a caller's own writer
	// (parsed output) and the log get them as they are. Never a tty session: the user types
	// there, its terminal is the command's own, and the server's tty colors it anyway.
	relay, _ := ctx.Value(relayKey{}).(string)
	var shown *Shown
	cmd.Stdout, cmd.Stderr, shown = sessionWriters(t, stdout, stderr, tty, isTerminal, Color, report.TTY(), relay)
	// A logged session (an activation, a sync's holder) may print
	// SwitchMarker: it never shows, and the log stops at it with
	// LogAnchor, where --log puts the server's own log (followOutput).
	// Other sessions stay a plain passthrough: a shell's typing, an
	// export's data.
	var flush []*MarkerWriter
	if log != nil {
		shown := &LineMarker{Prefix: SwitchMarker}
		logged := &LineMarker{Prefix: SwitchMarker, Cut: true, Found: func(tag string) {
			_, _ = log.Write([]byte(LogAnchor + tag + "\n"))
			if f, ok := ctx.Value(liveKey{}).(*atomic.Bool); ok {
				f.Store(true)
			}
		}}
		flush = []*MarkerWriter{shown.Writer(cmd.Stdout), shown.Writer(cmd.Stderr), logged.Writer(log), logged.Writer(log)}
		cmd.Stdout = io.MultiWriter(flush[0], flush[2])
		cmd.Stderr = io.MultiWriter(flush[1], flush[3])
	}
	// An error said on the session's stderr, past the marker too: the caller knows it
	// reached the operator (WithErrorSeen).
	if seen, ok := ctx.Value(errorSeenKey{}).(*atomic.Bool); ok {
		cmd.Stderr = &errorWatch{w: cmd.Stderr, seen: seen}
	}
	// A session whose script asks for a byte (BeatMarker, WithBeat) gets
	// one at once on its stdin: the server's watcher disarms on it, so a
	// live session goes on in a round trip. Taken out of both the
	// terminal's and the log's lines.
	if w, ok := ctx.Value(beatKey{}).(io.Writer); ok {
		lm := &LineMarker{Prefix: BeatMarker, Found: func(string) {
			_, _ = w.Write([]byte{0})
			if f, ok := ctx.Value(liveKey{}).(*atomic.Bool); ok {
				f.Store(true)
			}
		}}
		mw := lm.Writer(cmd.Stderr)
		flush = append([]*MarkerWriter{mw}, flush...)
		cmd.Stderr = mw
	}
	// A gated session (WithGate) sends stdin only once the script holds
	// the release lock: what is sent while it waits would otherwise
	// reach a script whose operator left meanwhile.
	if ctx.Value(gateKey{}) != nil {
		open := make(chan struct{})
		var once sync.Once
		lm := &LineMarker{Prefix: LockedMarker, Found: func(string) { once.Do(func() { close(open) }) }}
		// Outermost, so flushed first.
		mw := lm.Writer(cmd.Stderr)
		flush = append([]*MarkerWriter{mw}, flush...)
		cmd.Stderr = mw
		// An *os.File, so Wait never waits on a copy that never starts.
		r, w, err := os.Pipe()
		if err != nil {
			return 1, err
		}
		defer r.Close()
		src := cmd.Stdin
		cmd.Stdin = r
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			defer w.Close()
			select {
			case <-open:
				_, _ = io.Copy(w, src)
			case <-stop:
			case <-ctx.Done():
			}
		}()
	}
	err := cmd.Run()
	for _, f := range flush {
		f.Flush()
	}
	if shown != nil {
		shown.Flush()
	}
	if ee, ok := err.(*exec.ExitError); ok {
		// ssh killed by a signal devopsy did not send (its context's): the
		// connection is gone as for ssh's own 255, and is said the same.
		if ee.ExitCode() == -1 && ctx.Err() == nil {
			return 255, nil
		}
		return ee.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

type noInterruptKey struct{}

type gateKey struct{}

// WithGate is ctx for a session whose script prints LockedMarker
// (lockedGate) once it holds the release lock: stdin is sent only then.
func WithGate(ctx context.Context) context.Context {
	return context.WithValue(ctx, gateKey{}, true)
}

// LockedMarker is the line a gated script (WithGate) prints on stderr
// once it holds the release lock. Why: a session cut while its script
// waits for the lock (Ctrl-C, a drop) left its data in the server's pipe,
// and the script went on with it once the lock came (a release uploaded
// after devopsy said nothing changed, a removal done); sent only now, it
// never comes, and the script stops on an empty or silent stdin.
const LockedMarker = "devopsy-internal-locked"

// lockedGate prints LockedMarker; with ack it then takes the "go" a
// gated session sends (AckInput), under --stdin-guard's bound, and
// without it runs undo (a lock to give back) and fails. A removal takes
// it once it holds every lock it waits for, the image lock included.
func lockedGate(ack bool, undo string) string {
	s := `printf '%s\n' "` + LockedMarker + `" >&2
`
	if ack {
		s += `lg_ack=$(devopsy ` + StdinGuardFlag + `) && [ "$lg_ack" = go ] || { ` + undo + `devopsy --say error "the session ended while this waited for the locks: nothing changed"; exit 1; }
`
	}
	return s
}

// AckInput is a gated session's stdin when the script takes no data
// (lockedGate with ack).
const AckInput = "go\n"

// InputEnd is the line a gated session's data ends with (GatedInput):
// data that may be empty (no variable to inherit) needs it to tell a
// complete one from a session cut before sending anything.
const InputEnd = "devopsy-internal-end"

// GatedInput is data for gatedRead: its lines, then InputEnd.
func GatedInput(data string) string {
	if data != "" && !strings.HasSuffix(data, "\n") {
		data += "\n"
	}
	return data + InputEnd + "\n"
}

// gatedRead defines gated_read: prints LockedMarker (the lock held), then
// reads stdin through --stdin-guard's bound and prints it, requiring
// GatedInput's end line, which it takes off; without it (the session gone
// while the script waited) it fails having printed nothing. Its caller
// holds what it prints in a shell variable (v=$(gated_read), a plain
// assignment, whose status set -e sees), never in a file: one beside the
// environment's files, left by a cut session, would be linked into every
// later release (activation.links).
const gatedRead = `gated_read() {
  printf '%s\n' "` + LockedMarker + `" >&2
  gr_in=$(devopsy ` + StdinGuardFlag + `) || gr_in=
  if [ "$(printf '%s\n' "$gr_in" | tail -n 1)" != ` + InputEnd + ` ]; then
    devopsy --say error "the session ended while this waited for the release lock: nothing changed"
    exit 1
  fi
  printf '%s\n' "$gr_in" | sed '$d'
}
`

type liveKey struct{}

type beatKey struct{}

// WithLive is ctx for a session that sets live once it is past its point
// of no return: devopsy answered its BeatMarker (an activation's or a
// --no-code restore's disarm, past which the script goes on on its own,
// before its switch), or, logged, it printed SwitchMarker (its release
// went live, whatever the release log's cap kept).
func WithLive(ctx context.Context, live *atomic.Bool) context.Context {
	return context.WithValue(ctx, liveKey{}, live)
}

type errorSeenKey struct{}

// WithErrorSeen makes a session set seen once an error of devopsy's on its stderr reached
// the operator, past the switch's marker too.
func WithErrorSeen(ctx context.Context, seen *atomic.Bool) context.Context {
	return context.WithValue(ctx, errorSeenKey{}, seen)
}

// WithBeat is ctx for a session whose stdin devopsy writes through w, the
// pipe it keeps open with a heartbeat: a BeatMarker line the script
// prints is answered with a byte on w at once.
func WithBeat(ctx context.Context, w io.Writer) context.Context {
	return context.WithValue(ctx, beatKey{}, w)
}

// BeatMarker is the line a script prints on stderr when its watcher waits
// for the session's next byte before it disarms (<armed>.next, waitBeat):
// past a sync holder's lock wait, right before an activation's switch,
// and before a reload's or a --no-code restore's point of no return.
// Why: a
// live session and one that died silently look the same until a byte
// comes, and the next heartbeat would take up to a beat; devopsy answers
// the marker at once, so only a silent session waits, until its quiet
// time ends it as gone. Once per session.
const BeatMarker = "devopsy-internal-beat"

// waitBeat takes the watcher's armed file to <armed>.next, asks for a byte
// (BeatMarker) and waits until the watcher disarms it on the session's next
// byte (.off) or takes it as gone (.fired, its SIGTERM on the way), then
// runs gone in the second case, and when the watcher had fired already.
// Without a heartbeat, the plain disarm. $ws_armed set. A watcher that
// never answers (killed outright) is taken for a session gone once every
// quiet time is past, two beats more: the script takes the file itself,
// so one that wakes late cannot signal it.
func waitBeat(gone string) string {
	return `if [ -n "${` + HeartbeatEnv + `:-}" ]; then
  if mv "$ws_armed" "$ws_armed.next" 2>/dev/null; then
    printf '%s\n' "` + BeatMarker + `" >&2
    ws_n=$(( ${` + HeartbeatEnv + `} * ` + strconv.Itoa(HolderQuietBeats+2) + ` * 5 ))
    while [ -e "$ws_armed.next" ] && [ "$ws_n" -gt 0 ]; do sleep 0.2; ws_n=$((ws_n - 1)); done
    mv "$ws_armed.next" "$ws_armed.fired" 2>/dev/null || true
    [ -e "$ws_armed.off" ] || ` + gone + `
  else
    ` + gone + `
  fi
elif ! mv "$ws_armed" "$ws_armed.off" 2>/dev/null; then
  ` + gone + `
fi
`
}

// WithoutInterrupt is ctx for a session devopsy ends itself on Ctrl-C (a
// sync's holder and push, which must end in order: the push, then abort
// to the holder): its ssh ignores SIGINT, which a terminal sends to the
// whole foreground group. Not a release's: Ctrl-C there ends the session,
// which cancels the release before its switch. Never a new process group
// instead: ssh asking at the terminal (a host key, a passphrase) would
// stop on SIGTTIN.
func WithoutInterrupt(ctx context.Context) context.Context {
	return context.WithValue(ctx, noInterruptKey{}, true)
}

// SSHOptionsEnv holds the operator's --ssh-option values, one key=value a
// line: set by the first devopsy, read by every ssh it and the devopsy
// calls it nests start (a project command's), on this machine only.
const SSHOptionsEnv = "DEVOPSY_INTERNAL_SSH_OPTIONS"

// SSHOptionArgs are the -o arguments of SSHOptionsEnv's value v.
func SSHOptionArgs(v string) []string {
	var args []string
	for _, o := range strings.Split(v, "\n") {
		if o != "" {
			args = append(args, "-o", o)
		}
	}
	return args
}

// SSHCommand is ssh with args, or DEVOPSY_SSH_COMMAND, which replaces
// "ssh" like GIT_SSH_COMMAND, with them, the operator's --ssh-option
// values between the two (SSHOptionsEnv): after the variable's own, so
// those win, and before every caller's, ssh -G's included, so what ssh
// resolves is what the sessions use.
func SSHCommand(args ...string) *exec.Cmd {
	args = append(SSHOptionArgs(os.Getenv(SSHOptionsEnv)), args...)
	if custom := os.Getenv("DEVOPSY_SSH_COMMAND"); custom != "" {
		// exec: signals reach the command itself, never only a shell
		// around it (a cancel would leave the session open, a kill
		// would read as the shell's 137).
		return exec.Command("sh", append([]string{"-c", "exec " + custom + ` "$@"`, "sh"}, args...)...)
	}
	return exec.Command("ssh", args...)
}

// SSHKillDelay is how long an ssh ended by its context has to exit before
// SIGKILL, and its output to close after it exits.
var SSHKillDelay = 2 * time.Second

// SSHCommandContext is SSHCommand ended by ctx: SIGTERM, which closes the
// session, then SIGKILL after SSHKillDelay.
func SSHCommandContext(ctx context.Context, args ...string) *exec.Cmd {
	plain := SSHCommand(args...)
	cmd := exec.CommandContext(ctx, plain.Path, plain.Args[1:]...)
	cmd.Err = plain.Err
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = SSHKillDelay
	return cmd
}

// LogSaveScript saves stdin as release id's log, or appends it (a
// rollback's). Nothing when the release is gone (a first release that did
// not go live).
func LogSaveScript(t *Target, id string, appendTo bool) string {
	redirect := ">"
	if appendTo {
		redirect = ">>"
	}
	return "set -eu\n" + basePrelude(t) + fmt.Sprintf(`d="$base/releases/"%s
[ -d "$d" ] || { cat > /dev/null; exit 0; }
umask 077
cat %s "$d/%s"
`, Quote(id), redirect, LogFile)
}

// LogReadScript prints the logs of the release whose id starts with
// prefix (the newest such), or, without one, of the one most recently
// written: the session's (LogFile), then LogServerPart and the server's
// (ServerLogFile), for the operator to join (joinLogs).
func LogReadScript(t *Target, prefix string) string {
	s := "set -eu\n" + basePrelude(t)
	if prefix == "" {
		s += `f=$(ls -1t "$base"/releases/*/` + LogFile + ` "$base"/releases/*/` + ServerLogFile + ` 2>/dev/null | head -n 1) || true
[ -n "$f" ] || { devopsy --say error "no release logs in $base/releases yet"; exit 1; }
d=$(dirname "$f")
# A newer release under way (its pending file's lock held, asked without waiting, as
# --releases does) has no log before it ends: the one shown is an earlier release's.
n=$(` + newestRelease + `) || true
p="$base/releases/$n/` + PendingFile + `"
if [ -n "$n" ] && [ "$base/releases/$n" != "$d" ] && [ -e "$p" ] && ! { flock -n -s 7; } 2>/dev/null 7<"$p"; then
  devopsy --say info "release $n is under way: its log is saved once it ends, so this is an earlier release's"
fi
`
	} else {
		s += fmt.Sprintf(`r=$(`+releasesListed+` | grep -- "^"%s | head -n 1) || true
[ -n "$r" ] || { devopsy --say error "no release starting with "%s" in $base/releases" "its releases: $(`+releasesListed+` | tr '\n' ' ' | sed 's/ $//')"; exit 1; }
d="$base/releases/$r"
[ -f "$d/%s" ] || [ -f "$d/%s" ] || { devopsy --say error "release $r has no log"; exit 1; }
`, Quote(prefix), Quote(prefix), LogFile, ServerLogFile)
	}
	return s + `devopsy --say info "the logs in $d"
cat "$d/` + LogFile + `" 2>/dev/null || true
echo "` + LogServerPart + `"
cat "$d/` + ServerLogFile + `" 2>/dev/null || true
`
}

// DestroyScript removes an environment, under its release lock: devopsy
// --destroy-data in its current release, else its newest one (a first
// release whose run step failed left shared/mnt without current): the
// release's own destroy step, maybe none, then compose down with volumes and built
// images, and shared/mnt emptied as root; then every release's images
// (img remove, under the server's image lock, taken
// before anything goes: compose's down removes images too); then the
// directory. A failure before the removal removes nothing.
func DestroyScript(t *Target, projectName string) string {
	// The uid claim goes last, once the environment is gone, and with nothing left of it too, so
	// a cut destroy's rerun frees it.
	free := `devopsy ` + FreeUIDsFlag + ` "$base" || { devopsy --say error "the uid of $base is not freed: its --destroy frees it when run again"; exit 1; }
`
	return "set -eu\n" + basePrelude(t) + removeMoved + `if [ ! -d "$base" ]; then
  # A part of $base's path under the root that is a link to no directory
  # is a disk not mounted, its environment back once it is: nothing is
  # freed. Anything else not there (containers of the name included: a
  # cut destroy's rerun, an environment removed by hand) is nothing at it.
  d_rel=${base#"$root"/}
  d_at=$root
  while [ -n "$d_rel" ]; do
    d_at="$d_at/${d_rel%%/*}"
    case $d_rel in */*) d_rel=${d_rel#*/} ;; *) d_rel= ;; esac
    if [ -L "$d_at" ] && [ ! -d "$d_at" ]; then
      devopsy --say error "$base is not there: $d_at links to no directory, a disk not mounted perhaps: nothing freed" "$d_at -> $(readlink "$d_at" || :)" ` + sayRemedies(report.Fix("mount the disk it is on, then run it again:", "devopsy @"+HintAddress(t)+" --destroy")) + `
      exit 1
    fi
    [ -d "$d_at" ] || break
  done
  devopsy --say info "nothing at $base"
  ` + free + `  exit 0
fi
if [ "$base" = "$root" ] || [ "$base" = / ]; then
  devopsy --say error "refusing to remove $base"
  exit 1
fi
if ` + plainDir + `; then
  devopsy --say error "$base is a plain devopsy directory, not an environment with releases: remove it by hand"
  exit 1
fi
` + releaseLock(false, false) + syncLock("", "") + snapshotLock(false) + releaseImages(projectName, t) + `image_lock exclusive removing || { il_rc=$?; ` + saidOutcome("$base stays as it was") + `; exit "$il_rc"; }
` + lockedGate(true, "image_unlock; ") + `img recover "$base"
dir=
if [ -d "$base/current" ]; then
  dir="$base/current"
else
  last=$(` + newestRelease + `)
  [ -z "$last" ] || dir="$base/releases/$last/` + CodeDir + `"
fi
if [ -n "$dir" ]; then
  (cd "$dir" && ` + devopsyCall(projectName, []string{"--destroy-data"}, false) + `) || {
    s=$?; image_unlock
    # Killed (SIGKILL, the OOM killer), it said nothing of where it was.
    if [ "$s" -gt 128 ]; then
      ` + killedLine("s", "", "$base is not removed, and the destroy may have stopped halfway, its containers and volumes perhaps gone", "devopsy @"+HintAddress(t)+" --destroy") + `    else
      devopsy --say error "$base is not removed" || true
    fi
    exit "$s"
  }
else
  devopsy --say info "no release: nothing to take down"
fi
d_fail=
# Its snapshots' bookmarks too, wherever the snapshot root puts them, in
# the same call: it says once what all of them kept and removed.
set -- "$base"/releases/*
for d in "$snaps"/*; do
  [ ! -d "$d" ] || set -- "$@" "$d"
done
img remove "$@" || d_fail=1
img prune
image_unlock
if [ -n "$d_fail" ]; then
  devopsy --say error "$base stays: its images are not all removed" ` + sayRemedies(report.Fix("run it again:", "devopsy @"+HintAddress(t)+" --destroy")) + `
  exit 1
fi
cd /
` + removeBase + ` || {
  devopsy --say error "could not remove everything in $base"
  exit 1
}
# Snapshots outside $base (the server's snapshot root): their directory.
case "$snaps" in "$base"/*) ;; *) rm -rf "$snaps" || { devopsy --say error "could not remove $snaps"; exit 1; } ;; esac
` + free + `devopsy --say info "removed $base"
`
}

// EnvironmentsScript prints the project's environments on the server, one
// per line, as addresses: <environment>, or <instance>/<environment> for a
// project with instances (directories with releases).
func EnvironmentsScript(t *Target) string {
	glob := `"$dir"/*/releases`
	if t.Project.Instances {
		glob = `"$dir"/*/*/releases`
	}
	return "set -eu\n" + basePrelude(t) + `dir="$root"/` + Quote(t.Project.Name) + `
for r in ` + glob + `; do
  [ -d "$r" ] || continue
  d=${r%/releases}
  # A --destroy cut off while it removed one (removeBase).
  case "${d##*/}" in *.rm.*) continue ;; esac
  printf '%s\n' "${d#"$dir"/}"
done
`
}

// InstanceExistsScript prints "yes" when the target's instance has a
// directory on the server, else "no": --release asks before creating a
// new one. An answer, never the exit code: a failure (an older server's
// devopsy refusing) must stop the release, not read as a new instance.
func InstanceExistsScript(t *Target) string {
	dir := t.Project.Name + "/" + t.Instance
	return "set -eu\n" + basePrelude(t) + `if [ -d "$root"/` + Quote(dir) + ` ]; then echo yes; else echo no; fi
`
}

// RoleHoldersScript prints the compose projects running a container with
// the role, one per line: --release checks it before uploading anything,
// in its first session, which checks the server first (basePrelude).
func RoleHoldersScript(t *Target, role string) string {
	return "set -eu\n" + basePrelude(t) + "docker ps --filter " + Quote("label=devopsy.role="+role) + ` --format '{{.Label "com.docker.compose.project"}}' | sort -u
`
}

// LeftoverScript lists, deepest first, the directories of t's levels (its
// instance's, then its project's) that hold nothing but their .env (and
// the lock --vars-project and --vars-instance take) once no environment
// is left in them, each after a tab "env", or "images" for one holding only
// the record of the images its removals left: what --destroy leaves, since the .env is shared by
// every environment of that level; one with neither is removed. With remove, it removes them instead,
// checking again under the same rules: --destroy --purge.
func LeftoverScript(t *Target, remove bool) string {
	// Listing, a level holding nothing to ask about (no .env, no record:
	// a lock alone) goes without a word (review: --destroy warned that
	// its .env stays, about none).
	act := `if [ -e "$d/.env" ]; then printf '%s\tenv\n' "$d"; elif [ -s "$d/` + ImagesLeftFile + `" ]; then printf '%s\timages\n' "$d"; else rm -f "$d/.lock" "$d/` + ImagesLeftFile + `" "$d/` + ImagesLeftFile + `.tmp" && rmdir "$d" 2>/dev/null || exit 0; fi`
	if remove {
		act = `if [ -s "$d/` + ImagesLeftFile + `" ]; then
  devopsy --say info "forgot the images $d's removals left for a later pruning: $(cut -f 4 "$d/` + ImagesLeftFile + `" | paste -sd, - | sed 's/,/, /g')"
fi
rm -f "$d/.env" "$d/.lock" "$d/` + ImagesLeftFile + `" "$d/` + ImagesLeftFile + `.tmp"
# A level in a directory this user cannot change stays: a project user's tree, which root made
# in the deploy user's release root, is its admin's to remove.
if [ -w "${d%/*}" ]; then
  rmdir "$d" && devopsy --say info "removed $d"
else
  devopsy --say info "emptied $d, which stays: the directory it is in is not this user's"
fi`
	}
	s := "set -eu\n" + basePrelude(t) + "child=.env\n"
	for i := len(t.Levels) - 1; i >= 0; i-- {
		s += `d="$root"/` + Quote(t.Levels[i].Dir) + `
[ -d "$d" ] || exit 0
[ -z "$(ls -A "$d" | grep -vxF -e .env -e .lock -e ` + ImagesLeftFile + ` -e ` + ImagesLeftFile + `.tmp -e "$child" || true)" ] || exit 0
` + act + `
child=${d##*/}
`
	}
	return s
}
