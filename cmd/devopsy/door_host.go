package main

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// The door's side (doorSide): what it reads of the host and of Docker for a request, the sealed
// files and the images it judges.

// doorSide is the deploy user's side of one request.
type doorSide struct {
	// handedOver says its request is one handed over (handedOver), whose refusal exits 1
	// (doorRefusal): answer sets it.
	handedOver bool
	// unrecorded is the request's run the door could not record (recordThisRun), which refuses
	// its starts (factFirst).
	unrecorded error
	policy     door.Policy
	// claims are the project's uid claims (projectClaims), read once per request, again under
	// a start's locks: what its containers may run as (uidsOf) and its data's owners may be
	// (Policy.ProjectUIDs). uidRoot is the release root they are under.
	claims  []uids.Claim
	uidRoot string
	// imagesRoot is the deploy user's release root too, where the server's image lock a
	// claim holds is (claimLock).
	imagesRoot string
	real       string
	env        []string
	vets       []remote.DoorVet
	// projectID is the caller's project id, "" while it has none, and liveUsers the live users'
	// list (door.LiveUsersOf), both as the request's start left them (doorUsers.idAtStart); gens
	// the generations of the door's projects' starts, which a start takes before its vets.
	projectID, liveUsers string
	gens                 generations
	// made are this request's work directories, so that a refusal, or a claim cut by a
	// signal (claimCut), leaves none behind; madeMu guards it for the latter's goroutine.
	made   []string
	madeMu sync.Mutex
	// keysFile is the project user's keys file (remote.DoorKeysFile), and keysAt that file as
	// the request found it: the request acts on the user's behalf only while it is still that
	// file, with a key, and no removal is pending (stillAsked).
	keysFile string
	keysAt   os.FileInfo
	// What a request reads once, for every claim and run it makes: the daemon's
	// "<os> <architecture>" (platform), the floor's answer (hostReady, dockerFloor), the
	// directory of its logins (logins) and its builder's environment (builder).
	daemonPlatform memo[string]
	hostChecked    memo[struct{}]
	loginsDir      memo[string]
	builderEnv     memo[[]string]
	// onFetch, when set, is said when a claim goes past its skip to fetch (the pull verb's
	// progress).
	onFetch func()
	// log is what a claim's wait for the server's images says through (claimLock),
	// report.Default when nil.
	log *report.Logger
	// asked is what the caller's session carries (doorEnvironment), for the commands its
	// remedies offer alone: never in a refusal's log, never a decision.
	asked remote.Session
	// timing is the builders' waits (builderTiming), a test's own when set, vetWait a vet's
	// bound (vetWait when 0), and registryWait a claim's read of its registry's (doorReadWait
	// when 0).
	timing       builderTiming
	vetWait      time.Duration
	registryWait time.Duration
	// bound is a judge's one bound for every wait of its side, one after another (begin), so
	// the door never waits on past its caller's doorAskWait; nil, each wait its own bound.
	bound *sharedBound
	// judging is a judge's request (doorSide.judge): the door's own line after a vet's refusal
	// says that nothing would start, never that nothing started. The vet is told nothing of it.
	judging bool
	// byKind is a request that answers by the kind of its refusal (answersByKind), as a judge
	// does.
	byKind bool
	// lines makes the request's writer from the user's id (begin), nil for none; writer is it,
	// nil where the server writes no log.
	lines  func(id string) *doorLines
	writer *doorLines
	// ask is an ask for a line as read from the caller (readAsk), askErr what kept it from
	// reading as one.
	ask    activity.Line
	askErr error
	// readUntil is a read of the activity log's deadline (serveActivityRead).
	readUntil time.Time
}

// memo is a value a door process reads once, its answer (an error included) kept for the
// request's later uses: one request is one process, and what it reads does not change under it
// in the time it runs.
type memo[T any] struct {
	done bool
	v    T
	err  error
}

// get is the value, read by read the first time.
func (m *memo[T]) get(read func() (T, error)) (T, error) {
	if !m.done {
		m.v, m.err = read()
		m.done = true
	}
	return m.v, m.err
}

// read runs a read of the project's tree, as its user.
func (s *doorSide) read(op string, args ...string) *exec.Cmd {
	return doorRead(s.policy.User, append([]string{op}, args...)...)
}

// docker is a command of the real client's, in the door's environment.
func (s *doorSide) docker(args ...string) *exec.Cmd {
	c := exec.Command(s.real, args...)
	c.Env = s.env
	return c
}

// carriesLabel says whether any service has a label that entry matches (door.MatchesLabel).
func carriesLabel(file map[string]any, entry string) bool {
	services, _ := file["services"].(map[string]any)
	for _, sv := range services {
		svc, _ := sv.(map[string]any)
		labels, _ := svc["labels"].(map[string]any)
		for k := range labels {
			if door.MatchesLabel(k, entry) {
				return true
			}
		}
	}
	return false
}

// Real implements door.Paths: the project user's answer of where path ends, which is that
// user's word (its read is its own process, to trace), so taken only absolute and clean: a
// `..` read lexically (filepath.Dir, a prefix) would mean another place to the kernel through
// a link the user made, and every caller (an entry's parent, a bind, a build's context) would
// believe it otherwise.
func (s *doorSide) Real(path string) (string, error) {
	out, err := doorAnswer(s.read("real", path), maxPath, s.bound.cut("resolving "+path, doorReadWait))
	if err != nil {
		return "", waitOr(err, fmt.Errorf("cannot resolve %s", path))
	}
	real := strings.TrimSuffix(string(out), "\n")
	if !filepath.IsAbs(real) || filepath.Clean(real) != real {
		return "", fmt.Errorf("cannot resolve %s: its answer is no clean path", path)
	}
	return real, nil
}

// noLink refuses a copy that came out a link: a path of the deploy user's, which
// Docker would follow at the bind. A swap after Real makes one.
func noLink(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s came out a link", filepath.Base(path))
	}
	return nil
}

// Seal implements door.Paths: a copy by content, its bytes by the project user's
// rights, and as an ordinary user's tar leaves them, with no setuid bits. Its directory
// is closed: only the daemon, which is root, has to reach it.
func (s *doorSide) Seal(path string) (string, error) {
	work, copied, sum, err := s.sealRead(path)
	if work != "" {
		defer os.RemoveAll(work)
	}
	if err != nil {
		return "", err
	}
	final := filepath.Join(s.policy.Sealed(), sum)
	if _, err := os.Lstat(final); err == nil {
		// Used again, so not the oldest for pruneSealed.
		now := time.Now()
		_ = os.Chtimes(final, now, now)
		return filepath.Join(final, "x"), nil
	}
	dir := filepath.Join(work, "dir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.Rename(copied, filepath.Join(dir, "x")); err != nil {
		return "", err
	}
	if err := os.Rename(dir, final); err != nil {
		if _, serr := os.Lstat(final); serr != nil {
			return "", err
		}
	}
	return filepath.Join(final, "x"), nil
}

// sealRead reads path as the project user, in a work directory of its own among the sealed
// copies, and hashes what it read as a sealed copy is named (contentHash): the work directory,
// which the caller removes whatever the error, the copy in it, and its hash. A seal and the
// look at what a restart keeps (warnSealed) read through it, so the two hash alike.
func (s *doorSide) sealRead(path string) (work, copied, sum string, err error) {
	sealed := s.policy.Sealed()
	if err := doorDir(filepath.Dir(sealed), 0o700); err != nil {
		return "", "", "", err
	}
	if err := doorDir(sealed, 0o700); err != nil {
		return "", "", "", err
	}
	work, err = os.MkdirTemp(sealed, ".seal-")
	if err != nil {
		return "", "", "", err
	}
	// The copy lands in a directory of its own, so no name the caller's tar holds meets the
	// door's beside it (Seal's dir).
	in := filepath.Join(work, "in")
	if err := os.Mkdir(in, 0o700); err != nil {
		return work, "", "", err
	}
	if err := s.untar(path, in); err != nil {
		return work, "", "", err
	}
	copied = filepath.Join(in, filepath.Base(path))
	if err := noLink(copied); err != nil {
		return work, "", "", err
	}
	sum, err = contentHash(copied)
	if err != nil {
		return work, "", "", err
	}
	return work, copied, sum, nil
}

// warnSealed says, ahead of a restart or a start (door.KeepsSealed), which services' containers
// hold another sealed copy of a read-only bind than the release would seal now: each keeps the
// copy it was made with, and only a container made again (up) takes the release's. The release's
// side is read and hashed as a seal would (sealRead), its copy then removed; a container's is the
// hash its mount's source is named by (<sealed>/<hash>/x). Only containers the door made for
// this user are read (door.Policy.ServiceContainers), and anything that fails loses only the
// warning, never the verb. dir is the real path of compose's project directory, which the paths
// said are relative to.
func (s *doorSide) warnSealed(file map[string]any, argv []string, dir string) {
	binds := s.policy.ReleaseBinds(file, argv)
	if len(binds) == 0 {
		return
	}
	name, _ := file["name"].(string)
	// The door's own filters, of two keys, which narrow each other; whose each one is, its inspect
	// says.
	out, err := s.docker("ps", "-aq", "--no-trunc", "--filter", "label=com.docker.compose.project="+name,
		"--filter", "label="+door.DoorLabel+"="+s.policy.User).Output()
	if err != nil {
		return
	}
	containers := s.policy.ServiceContainers(s, strings.Fields(string(out)), name)
	mounts := map[string]map[string]string{}
	sums := map[string]string{}
	var differ []string
	for _, b := range binds {
		for _, id := range containers[b.Service] {
			if _, ok := mounts[id]; !ok {
				mounts[id], _ = s.containerMounts(id)
			}
			held, ok := s.sealedHash(mounts[id][b.Target])
			if !ok {
				continue
			}
			sum, ok := sums[b.Source]
			if !ok {
				sum = s.releaseHash(b.Source)
				sums[b.Source] = sum
			}
			if sum == "" {
				break
			}
			if held != sum {
				differ = append(differ, b.Service+": "+shownIn(dir, b.Source))
				break
			}
		}
	}
	if len(differ) == 0 {
		return
	}
	report.Say(report.WarnLevel, "what these containers bind read-only differs from the release's: "+argv[0]+" keeps the copy each was made with",
		differ, report.Offer(report.Fix, sealedFix+":", s.asked.Releasing("--release")))
}

// sealedFix is the way out warnSealed offers: a release of the environment by the caller's
// session's address, else the environment's placeholder, never one of compose's commands, which, shown on the
// operator's machine in a session, would run on the local project.
const sealedFix = "release again, with any change made in the checkout, which makes these containers again"

// releaseHash is the hash a seal of path would name its copy by, read as a seal reads it
// (sealRead) and keeping no copy, or nothing when it cannot be read.
func (s *doorSide) releaseHash(path string) string {
	work, _, sum, err := s.sealRead(path)
	if work != "" {
		_ = os.RemoveAll(work)
	}
	if err != nil {
		return ""
	}
	return sum
}

// containerMounts are the sources of the mounts of the container id (a full one) by their
// targets.
func (s *doorSide) containerMounts(id string) (map[string]string, error) {
	out, err := s.docker("inspect", "--type", "container", "--format", "{{json .Mounts}}", id).Output()
	if err != nil {
		return nil, err
	}
	var mounts []struct{ Source, Destination string }
	if err := json.Unmarshal(out, &mounts); err != nil {
		return nil, err
	}
	by := map[string]string{}
	for _, m := range mounts {
		by[m.Destination] = m.Source
	}
	return by, nil
}

// sealedHash is the hash naming the sealed copy of this project's that source is in, when it is
// in one (<sealed>/<hash>/x).
func (s *doorSide) sealedHash(source string) (string, bool) {
	rest, ok := strings.CutPrefix(source, s.policy.Sealed()+"/")
	sum, _, _ := strings.Cut(rest, "/")
	return sum, ok && sum != ""
}

// shownIn is path as a user reads it from dir: relative when it is inside (./config), else
// as it is.
func shownIn(dir, path string) string {
	if rel, ok := strings.CutPrefix(path, strings.TrimRight(dir, "/")+"/"); ok {
		return "./" + rel
	}
	return path
}

func (s *doorSide) untar(path, into string) error {
	src := s.read("tar", path)
	src.Stderr = nil
	// Others read a sealed copy as the tar has it (a container's uid owns none of it), never
	// write it, and the door's group gets nothing (doorDir): the door's own umask would take
	// others' read too.
	dst := exec.Command("sh", "-c", `umask 072 && exec tar -xf - -C "$1" --no-same-owner`, "sh", into)
	errs := pipeline(src, dst)
	if errs[0] != nil {
		return fmt.Errorf("%s is not readable", path)
	}
	return errs[1]
}

// pipeline runs commands each into the next, and says how each ended. The door keeps no
// end of a pipe open, so one that dies ends its neighbours, whatever stage they are in.
func pipeline(cmds ...*exec.Cmd) []error {
	errs := make([]error, len(cmds))
	var ours []*os.File
	for i := 0; i+1 < len(cmds); i++ {
		r, w, err := os.Pipe()
		if err != nil {
			errs[i] = err
			return errs
		}
		cmds[i].Stdout, cmds[i+1].Stdin = w, r
		ours = append(ours, r, w)
	}
	started := make([]bool, len(cmds))
	for i, c := range cmds {
		errs[i] = c.Start()
		started[i] = errs[i] == nil
	}
	for _, f := range ours {
		f.Close()
	}
	for i, c := range cmds {
		if started[i] {
			errs[i] = c.Wait()
		}
	}
	return errs
}

// contentHash hashes what a sealed copy holds: names, kinds, modes (a directory's too, its
// special bits included), links and bytes, each file's by its length first, so no two trees
// read as one stream. A copy is named by it and taken again by that name (Seal): what it
// leaves out, a release changing it seals to the copy that does not have it.
func contentHash(root string) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		fi, err := d.Info()
		if err != nil {
			return err
		}
		mode := fi.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
		fmt.Fprintf(h, "%q %o %o\x00", rel, d.Type(), mode)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "%q\x00", target)
		case d.Type().IsRegular():
			fmt.Fprintf(h, "%d\x00", fi.Size())
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err := io.CopyN(h, f, fi.Size()); err != nil {
				return err
			}
		}
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:24], err
}

// pruneSealed removes sealed copies no container of this project holds, an hour
// old at least: a rollback seals its files again.
func (s *doorSide) pruneSealed() {
	sealed := s.policy.Sealed()
	entries, err := os.ReadDir(sealed)
	if err != nil {
		return
	}
	out, err := s.docker("ps", "-a", "--no-trunc", "--format", `{{.ID}} {{.Label "com.docker.compose.project"}}`).Output()
	if err != nil {
		return
	}
	held := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		id, project, _ := strings.Cut(line, " ")
		if id == "" || !s.policy.OwnName(project) {
			continue
		}
		mounts, err := s.containerMounts(id)
		if err != nil {
			return
		}
		for _, src := range mounts {
			if sum, ok := s.sealedHash(src); ok {
				held[sum] = true
			}
		}
	}
	for _, e := range entries {
		fi, err := e.Info()
		// A killed door's half-made copy too, by the same age.
		if err == nil && !held[e.Name()] && time.Since(fi.ModTime()) > time.Hour {
			_ = os.RemoveAll(filepath.Join(sealed, e.Name()))
			continue
		}
		closeCopy(filepath.Join(sealed, e.Name()))
	}
}

// Within implements door.Paths: rel under a sealed copy, the deploy user's own, walked part by
// part with no link followed (a copy keeps the links it holds), nothing there being no
// refusal.
func (s *doorSide) Within(root, rel string) error {
	parts := strings.Split(filepath.Clean(rel), "/")
	cur := root
	for _, part := range parts {
		if part == ".." || part == "" {
			return errors.New("a path out of it")
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return errors.New("a link on its way")
		}
	}
	return nil
}

// IsDir implements door.Host.
func (s *doorSide) IsDir(path string) bool {
	return s.read("isdir", path).Run() == nil
}

// CopyIn implements door.Host. A file is copied by the project user, by its rights, in a
// directory it may write until then; a directory by a tar of its, extracted by the deploy
// user, in one it may never write. After, it can change no part of a path to the copy.
func (s *doorSide) CopyIn(path string, dir bool) (string, error) {
	perms := "rwX"
	if dir {
		perms = "rX"
	}
	work, err := s.workDir(perms)
	if err != nil {
		return "", err
	}
	copied := filepath.Join(work, filepath.Base(path))
	if dir {
		err = s.untar(path, work)
	} else {
		err = s.read("copy", path, copied).Run()
	}
	if err != nil {
		return "", err
	}
	if err := exec.Command("setfacl", "-b", work).Run(); err != nil {
		return "", err
	}
	if err := noLink(copied); err != nil {
		return "", err
	}
	return copied, nil
}

// WorkDir implements door.Host.
func (s *doorSide) WorkDir() (string, error) {
	return s.workDir("rX")
}

// workDir makes a directory in the deploy user's nosuid space, for this user alone with
// perms (none with "": the deploy user's own, a claim's copy), swept a day on (sweepWork) when
// a killed door leaves it.
func (s *doorSide) workDir(perms string) (string, error) {
	root := filepath.Join(s.policy.Space, "work")
	if err := doorDir(root, doorThrough); err != nil {
		return "", err
	}
	d, err := os.MkdirTemp(root, s.policy.Project+"-")
	if err != nil {
		return "", err
	}
	s.madeMu.Lock()
	s.made = append(s.made, d)
	s.madeMu.Unlock()
	if perms == "" {
		return d, nil
	}
	if err := s.acl(d, perms, "-", false); err != nil {
		return "", err
	}
	return d, nil
}

// removeWork removes a work directory, as root where a container left root's files.
func (s *doorSide) removeWork(dir string) { _ = removeSpaceDir(s.docker, dir) }

// removeSpaceDir removes dir, a directory of the door's space (a work directory, a project's
// sealed copies or clones), as the deploy user, else as root in the util image, docker the
// deploy user's own, where a container left other uids' files: its parent is the deploy
// user's, and rm -rf follows no link inside.
func removeSpaceDir(docker func(args ...string) *exec.Cmd, dir string) error {
	if os.RemoveAll(dir) == nil {
		return nil
	}
	parent := filepath.Dir(dir)
	if out, err := docker(slices.Concat([]string{"run", "--rm", "--network", "none"}, door.RootUtil(), []string{"-v", parent + ":/w", remote.UtilImage, "rm", "-rf", "/w/" + filepath.Base(dir)})...).CombinedOutput(); err != nil {
		return fmt.Errorf("removing %s: %w: %s", dir, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ownWork says whether a work directory is this project's, by its name (workDir): not one
// of a project whose name extends this one's, whose prefix it also has.
func (s *doorSide) ownWork(name string) bool {
	return strings.HasPrefix(name, s.policy.Project+"-") && s.policy.OwnName(name)
}

// sweepWork removes what a door killed mid-way left of this project's, a day old: nothing
// runs that long from one, and a signal through sudo ends it before it tidies up.
func (s *doorSide) sweepWork() {
	root := filepath.Join(s.policy.Space, "work")
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err == nil && s.ownWork(e.Name()) && time.Since(fi.ModTime()) > 24*time.Hour {
			s.removeWork(filepath.Join(root, e.Name()))
		}
	}
}

// Inspect implements door.Daemon.
func (s *doorSide) Inspect(target string) (string, map[string]string, error) {
	out, err := s.docker("inspect", "--type", "container", "--format", "{{.Id}} {{json .Config.Labels}}", target).Output()
	if err != nil {
		return "", nil, err
	}
	id, raw, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	labels := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &labels); err != nil {
		return "", nil, err
	}
	return id, labels, nil
}

// Containers implements door.Daemon.
func (s *doorSide) Containers() ([]string, error) {
	out, err := s.docker("ps", "-aq", "--no-trunc").Output()
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

// Image is an image's id and names (door.Daemon), as the deploy user's docker has them.
func (s *doorSide) Image(ref string) (string, []string, error) {
	out, err := s.docker("image", "inspect", "--format", "{{.Id}}{{range .RepoTags}} {{.}}{{end}}", ref).Output()
	f := strings.Fields(string(out))
	if err != nil || len(f) == 0 {
		return "", nil, fmt.Errorf("no image %s", ref)
	}
	return f[0], f[1:], nil
}

// errNoRead is a registry that gives a project's logins nothing for a ref.
var errNoRead = errors.New("its registry logins do not read it")

// errUntold is a registry run that failed with no refusal buildx says (refusalFrame): no request
// reached the registry, it failed or held back (a 5xx, a 429), or buildx failed on its own.
var errUntold = errors.New("its registry could not be reached, or failed")

// refusalFrame is buildx's first error line (imagetools, 0.37) for a registry that answered and
// refused: a 401, 403 or 404 status, the token's request's included, a pull access denied, a
// manifest not found; and a GET's (a manifest's, a copy's blob, under "httpReadSeeker: failed
// open: "): a 401 or 403 status, content not found, a blob's descriptor not found. It reads
// buildx's own words up to the registry's, never the registry's after them (a 403's body on the
// next line, a challenge's "server message"), which a registry the project names chooses.
var refusalFrame = regexp.MustCompile(`^ERROR: (?:` +
	`httpReadSeeker: failed open: (?:content at \S+ not found|could not fetch content descriptor \S+ \(\S+\) from remote): not found$|` +
	`(?:httpReadSeeker: failed open: |failed to authorize: failed to fetch (?:oauth|anonymous) token: )?unexpected status from [A-Z]+ request to \S+: (?:401|403|404)(?: |$)|` +
	`pull access denied, repository does not exist or may require authorization: |` +
	`\S+: not found$)`)

// registryError is a registry run's failure by what buildx said (said): refused, the caller's
// refusal, for the project to fix, when its first error line is a refusal's (refusalFrame), else
// the registry's failure, no refusal (a registryFailure of errUntold), which no login or name of
// the project's passes, so the door's kinds read it as what kept it from telling, an unmarked
// error's kind.
func registryError(said []byte, refused error) error {
	for _, line := range strings.Split(string(said), "\n") {
		if strings.HasPrefix(line, "ERROR: ") {
			if refusalFrame.MatchString(line) {
				return refused
			}
			break
		}
	}
	return registryFailure{errUntold}
}

// platformManifest is the digest of the one image manifest ref comes to on this server, read
// with the logins in the DOCKER_CONFIG dir logins: ref's own when it is a manifest, else the
// entry of its index for the daemon's platform, itself a manifest, its bytes checked against
// its digest. A claim copies and pins that digest, never an index's: imagetools' copy and
// Docker's load could each choose from an index by rules of their own, and one index could
// send each to another image.
func (s *doorSide) platformManifest(g *claimCut, ref, logins string) (string, error) {
	raw, err := s.registryRead(g, logins)
	if err != nil {
		return "", err
	}
	type platform struct{ OS, Architecture, Variant string }
	type manifest struct {
		Manifests []struct {
			Digest   string
			Platform *platform
		}
		Config *struct{ Digest string }
	}
	data, err := raw(ref)
	if err != nil {
		return "", err
	}
	// A ref by digest, an index's as a manifest's, is those bytes or nothing: an index not
	// checked would name any entry its registry chose.
	if _, digest, ok := strings.Cut(ref, "@"); ok && digestOf(data) != digest {
		return "", report.Refused(fmt.Errorf("its registry served other bytes than %s", digest))
	}
	var m manifest
	if json.Unmarshal(data, &m) != nil {
		return "", errNoRead
	}
	if len(m.Manifests) == 0 {
		if m.Config == nil {
			return "", report.Refused(errors.New("its registry serves no image manifest for it"))
		}
		return digestOf(data), nil
	}
	goos, arch, variant, err := s.platform()
	if err != nil {
		return "", err
	}
	entry := ""
	for _, e := range m.Manifests {
		if p := e.Platform; p != nil && p.OS == goos && p.Architecture == arch && (p.Variant == "" || p.Variant == variant) {
			entry = e.Digest
			break
		}
	}
	if entry == "" {
		return "", registryFailed(fmt.Errorf("no image for %s/%s in its index", goos, arch))
	}
	data, err = raw(images.ByDigest(ref, entry))
	if err != nil && err != errNoRead {
		return "", err
	}
	m = manifest{}
	if err != nil || digestOf(data) != entry || json.Unmarshal(data, &m) != nil || len(m.Manifests) > 0 || m.Config == nil {
		return "", report.Refused(fmt.Errorf("its index's entry for %s/%s, %s, is no image manifest", goos, arch, entry))
	}
	return entry, nil
}

// registryRead gives what reads a ref's manifest, with the logins in the DOCKER_CONFIG dir
// logins: buildx's client on the host, its builder's settings (a mirror, as the admin gave
// them to the builders; a CA from the host's store), under the door's group, which the
// firewall keeps off the host's loopback and the metadata services (remote.DoorRunGroup), as a
// registry the project user names answers as it likes (a redirect, a token's realm). A
// registry's refusal is errNoRead, what it said on stderr, as a refused pull's, and any other
// failure of the read the registry's (registryError). Each read is
// the claim's child (g), bounded in size and time (registryWait): a registry that answers and
// then says nothing would hold the door, so the door ends it (runCut.stalls), the registry's
// failure (registryFailure, the pull verb's) and a wait that ran out by its kind (waitEnded,
// doorKindOf), for any request; a read the request's shared bound cut is a wait alone.
func (s *doorSide) registryRead(g *claimCut, logins string) (func(ref string) ([]byte, error), error) {
	b, err := s.builder()
	if err != nil {
		return nil, unrefused(err)
	}
	return func(ref string) ([]byte, error) {
		var said bytes.Buffer
		c := s.docker("buildx", "imagetools", "inspect", "--raw", ref)
		c.Env = append(append(slices.Clone(s.env), b...), "DOCKER_CONFIG="+logins)
		out := capBuffer{max: maxManifest}
		c.Stdout, c.Stderr = &out, &said
		c.WaitDelay = time.Second
		r := s.bound.cut("reading the manifest of "+ref, cmp.Or(s.registryWait, doorReadWait))
		r = r.stalls(registryFailure{waitEnded("the registry of " + ref + " did not answer within " + boundWords(r.bound))})
		if err := g.runUnder(c, r); err != nil {
			s.stderr().Write(said.Bytes())
			if out.over {
				// Past a registry's own limit: what it served, whatever buildx then said.
				return nil, waitOr(err, report.Refused(fmt.Errorf("its registry served a manifest past the %d MiB a registry's own limit allows", maxManifest>>20)))
			}
			return nil, waitOr(err, registryError(said.Bytes(), errNoRead))
		}
		return out.Bytes(), nil
	}, nil
}

// digestOf is data's sha256 digest, as a registry names it.
func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// platform is the daemon's os, architecture and the variant an index's entry for it may name
// (arm64's v8, arm's v7), read once.
func (s *doorSide) platform() (goos, arch, variant string, err error) {
	read, err := s.daemonPlatform.get(func() (string, error) {
		out, err := s.docker("version", "--format", "{{.Server.Os}} {{.Server.Arch}}").Output()
		if err != nil {
			return "", fmt.Errorf("the daemon's platform: %w", err)
		}
		return strings.TrimSpace(string(out)), nil
	})
	if err != nil {
		return "", "", "", err
	}
	goos, arch, _ = strings.Cut(read, " ")
	variant = map[string]string{"arm64": "v8", "arm": "v7"}[arch]
	return goos, arch, variant, nil
}

// inspectImage is ref's image as Docker has it now, read once: images.ErrNoImage for one Docker
// says it has not (images.NoSuchImage), any other failure (Docker not answering) in Docker's
// words, unmarked, what kept the door from telling.
func (s *doorSide) inspectImage(ref string) (images.Image, error) {
	out, err := s.docker("image", "inspect", "--format", images.InspectFormat, ref).Output()
	if err == nil {
		return images.ParseImage(out)
	}
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) && len(ee.Stderr) > 0 {
		if slices.ContainsFunc(strings.Split(string(ee.Stderr), "\n"), images.NoSuchImage) {
			return images.Image{}, fmt.Errorf("no image %s: %w", ref, images.ErrNoImage)
		}
		err = errors.New(report.OnOneLine(string(ee.Stderr)))
	}
	return images.Image{}, fmt.Errorf("cannot read the image %s: %w", ref, err)
}

// claimed is a line of a project user's record of claimed images (door.Policy.ImagesFile):
// an image's id and the plain names asked whose last claim landed on it (images.Familiar).
type claimed struct {
	id    string
	names []string
}

// claimLines reads a project user's record of claimed images, a line each, its fields split
// by tabs: one whose first is no image's id is no line of the door's, and is left out. A
// record of ids alone, an older door's, reads as lines with no names.
func claimLines(file string) []claimed {
	data, _ := os.ReadFile(file)
	var lines []claimed
	for _, l := range strings.Split(string(data), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || !strings.HasPrefix(f[0], "sha256:") {
			continue
		}
		lines = append(lines, claimed{id: f[0], names: f[1:]})
	}
	return lines
}

// claimedImages reads a project user's record of claimed images: their ids
// (door.Policy.Images) and each name to the id its last claim landed (door.Policy.Names).
func claimedImages(file string) ([]string, map[string]string) {
	var ids []string
	names := map[string]string{}
	for _, l := range claimLines(file) {
		ids = append(ids, l.id)
		for _, n := range l.names {
			names[n] = l.id
		}
	}
	return ids, names
}

// doorKnown is what devopsy's own util containers run.
func doorKnown() door.Known {
	return door.Known{
		Image:        remote.UtilImage,
		Dockerfile:   strings.Join(remote.UtilDockerfile, "\n") + "\n",
		Owners:       ownEntry,
		VolumeOwner:  ownVolumeRoot,
		VolumeRoots:  volumeRoots,
		Export:       exportTarScript,
		Import:       emptyAndExtract,
		ReflinkProbe: reflinkProbeScript,
		SnapshotTar:  snapshotTarScript,
		Space:        spaceProbeScript,
		Share:        shareScript,
		Daemon:       rsyncDaemonScript,
		Receive:      receiveScript,
		Restore:      restoreStreamScript,
		RsyncCopy:    remote.RsyncCopy,
		Clone:        door.CloneScriptForm,
		Devopsy:      devopsyPath(),
	}
}

// unrefused is err, the builder's, in words without its "refused: " (a step of another
// request, never this one's refusal), its chain kept.
func unrefused(err error) error {
	return reworded{msg: strings.TrimPrefix(err.Error(), "refused: "), err: err}
}

// reworded is an error said in other words, its chain kept (Unwrap).
type reworded struct {
	msg string
	err error
}

func (r reworded) Error() string { return r.msg }

func (r reworded) Unwrap() error { return r.err }
