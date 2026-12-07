// Package images gives each release on a server its own images. Release
// scripts run it on the server (devopsy --images, under the server's
// image lock, which the scripts take), so one devopsy, the server's,
// applies the rules to images every project there shares.
//
// A release bookmarks every image it runs with a second tag of its own,
// <repository>:devopsy-<compose name>-<release id> (Bookmark). The
// bookmarks are the reference count: a release going (Remove) untags
// its bookmarks, and an image no other bookmark holds loses the names
// the release ran, so Docker deletes it. A rollback or a restart puts
// what a release built back from its bookmarks (Restore). A data
// service's data follows its image by the version the project gives it
// (DataVersionLabel) and its tag, against the history of what ran on it
// (HistoryFile, rule).
//
// Rules: internals/images.md.
package images

import (
	"bufio"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// Files in a release's directory, beside its code, and the project's
// record.
const (
	// ListFile lists the images a release runs, one per service, tab
	// separated: the name (compose's image, as it resolved at the
	// activation), the image it had when bookmarked ("" when Docker had
	// none), the service, its kind (KindOwn, KindPulled), the
	// registry's digest of a pulled image (<repository>@sha256:...), its
	// version label (org.opencontainers.image.version), for display, the
	// build key a service the release built was built with (BuildKey),
	// and for a data service its DataVersionLabel and, without build:, its
	// tag (TagOf of compose's image:, never of a held reference): what its
	// run records (Ran) and its checks compare (rule); then, for an entry
	// held on another release's image, the release's own name, id and
	// build key (entry.OwnRef).
	ListFile = "devopsy-images"
	// ToolsFile lists the tools a release pulls (every profile's services
	// that do not build, outside its listing: ProfilePull), in ListFile's
	// columns, of which only the name, the image and the service are
	// written: each bookmarked by its release's tool tag (toolTag), so it
	// goes with the release (Remove). Nothing else reads it: a tool is
	// never pinned, held, judged or restored, and runs what its tag holds.
	ToolsFile = "devopsy-tools"
	// FetchingFile marks a new release while it fetches its images: one
	// left behind was cut off without a signal (a CI session that
	// dropped), and Recover finishes what the release script would have.
	FetchingFile = "devopsy-fetching"
	// PendingFile marks a release from its upload until its switch: one
	// left was never made current (still under way, or cut off before).
	PendingFile = "devopsy-pending"
	// LeftFile, in a project's directory, records the names a removal
	// could not remove (Docker refused: a container, even a stopped one,
	// uses the image), one tab-separated line each: time, compose name,
	// release id, name, image id, reason. The project's later removals
	// retry them (Prune).
	LeftFile = ".devopsy-images-left"
	// RecordFile is a release's record, written at its upload
	// (remote.Record): its mode is the one its images follow (ModeOf).
	RecordFile = "devopsy-release.json"

	failedFile = "devopsy-failed"
	codeDir    = "code"
)

// ErrNoImage is Docker saying an image or a name does not exist.
var ErrNoImage = errors.New("no such image")

// Docker is what the rules need from the server's Docker. Names come back
// as Docker shows them (nginx, not docker.io/library/nginx): compare
// through familiar.
type Docker interface {
	// ID is the image a name or id points to, or ErrNoImage.
	ID(ref string) (string, error)
	// RepoTags are every name in a repository, of any image.
	RepoTags(repo string) ([]string, error)
	// Tag points dst at src's image (a name or an id).
	Tag(src, dst string) error
	// Remove removes a name: Docker untags it while the image has other
	// names, and deletes the image with its last one, refusing that while
	// a container uses it. Never forced. The error carries Docker's
	// reason.
	Remove(ref string) error
	// Users are the compose projects with a container, even a stopped
	// one, of the image or of one built on it; "" for a container
	// outside Compose.
	Users(id string) ([]string, error)
	// Prune removes dangling images no container uses, returning the
	// space freed as Docker says it.
	Prune() (string, error)
	// Inspect is what Docker knows of an image, by name, digest or id, or
	// ErrNoImage.
	Inspect(ref string) (Image, error)
	// Pull pulls an image by name or digest.
	Pull(ref string) error
	// Containers are a compose project's containers, stopped ones too.
	Containers(project string) ([]Container, error)
}

// Container is one of an environment's containers, as the rules read it.
type Container struct {
	Name, Service string
	// Image is its image's id, Ref the name it was created with
	// (Config.Image).
	Image, Ref string
	// State is Docker's: created (never started), running, exited...
	State string
	// Started is when it last started: zero when Docker does not say.
	Started time.Time
	// OneOff: a compose run's.
	OneOff bool
	// Digest is its devopsy.digest label: the image its activation gave
	// it.
	Digest string
}

// DigestLabel is the label devopsy's own compose file gives every
// service it fetched: the image the activation gave it, as its
// registry digest (<repository>@sha256:...) or, for an own image, its id.
const DigestLabel = "devopsy.digest"

// Image is what the rules read of an image.
type Image struct {
	ID string
	// Digests are its <repository>@sha256:... names (RepoDigests). On
	// Docker's containerd store an image built or loaded has them too, so
	// they never tell a pulled image from an own one (Service.own does).
	Digests []string
	// Tags are its names (RepoTags), Labels its image's labels.
	Tags    []string
	Labels  map[string]string
	Created time.Time
	// Version is its org.opencontainers.image.version label: display
	// only, never compared (images have no common version field).
	Version string
	// Size is its size as Docker counts it (Size): display only.
	Size int64
}

// named says whether ref is one of the image's names, a tag or a digest in a repository
// (Tags, Digests), as one read of the image by its id gives them: what Docker resolves ref to
// is then this image. Reading the name itself instead, behind the door, claims it when its
// image is gone, a pull, and the door claims any name the project has not.
func (img Image) named(ref string) bool {
	f := familiar(ref)
	return slices.ContainsFunc(img.Tags, func(t string) bool { return familiar(t) == f }) ||
		slices.ContainsFunc(img.Digests, func(d string) bool { return familiar(d) == f })
}

// Modes, as a project's config names them: what fetches a release's
// images (remote.ModeBuild, remote.ModeImage).
const (
	ModeBuild = "build"
	ModeImage = "image"
)

// ModeOf is the mode rel was released in, from its own record
// (RecordFile; a snapshot's directory holds its release's copy): what its
// fetch did, and so whether a service with a build: section is the
// project's own image or a registry's (Service.own). Never the
// operator's checkout's, which may be in another mode by the time rel
// is rolled back to, restored or removed (decided 2026-11-02: "what is
// deployed decides on the server"). ModeBuild without a record or a
// mode in it (the default; a test's bare directory).
func ModeOf(rel string) string {
	data, err := os.ReadFile(filepath.Join(rel, RecordFile))
	if err != nil {
		return ModeBuild
	}
	return ModeIn(data)
}

// ModeIn is the mode a release's record (RecordFile) holds, data: ModeBuild when it says none
// or is no record.
func ModeIn(data []byte) string {
	var r struct {
		Mode string `json:"mode"`
	}
	if json.Unmarshal(data, &r) != nil || r.Mode == "" {
		return ModeBuild
	}
	return r.Mode
}

// Kinds of a listed image.
const (
	// KindOwn is an image the project builds (build mode), or one compose
	// never pulls (pull_policy: never): a rollback restores it exactly,
	// from its bookmark.
	KindOwn = "own"
	// KindPulled is an image compose pulls from a registry. Whether its
	// service has data (devopsy.data=true: changed in place by what runs
	// it) is the labels' (Service.Data), never a kind: a listing from
	// before said "data" for one, read as any kind but own.
	KindPulled = "pulled"
)

// Set is one environment's images on a server.
type Set struct {
	Docker Docker
	// Name is the environment's compose name, which its bookmarks carry.
	Name string
	// Left is its project's LeftFile.
	Left string
	// Out takes what it says (report.Line).
	Out io.Writer
	// List lists the services a release runs (ListCompose).
	List func(rel string) ([]Service, error)
	// Door: the project's user goes through the door, which names its builds
	// itself and refuses a tag of devopsy's: its fetch has no fetch file (WriteFetch).
	Door bool
	// ListAll lists every profile's (ListComposeAll), for the labels of what
	// a copy writes. List without it.
	ListAll func(rel string) ([]Service, error)
	// Copied are the services a copy of rel writes, every one with data
	// when all (a take): the copy's own answer, what is there of what its
	// labels say (cli.SyncServices, copiedServices), for the windows it
	// carries. Without it, by the labels alone (tests).
	Copied func(rel string, all bool) ([]string, error)
	// No mode: each release's own record says its (ModeOf), so one set
	// serves releases made in either.
	// Now is the time, for tests (time.Now when nil).
	Now func() time.Time
	// Accept are the services --accept-image named: a check that refuses
	// one lets it through, its data's history starting over from it
	// (ForcedFile), and one it lets through stays as it is. Address is
	// the target as typed, for the fix lines.
	Accept  map[string]bool
	Address string
	// SyncData is a parent's ParentData, in a sync's activation or
	// holder: Check and SyncLanding read the child's data against it.
	SyncData string
	// Again is what the operator ran, which a refusal's --accept-image
	// fix repeats (--release-sync, --reset), in
	// place of the check's own (--release, --sync): img's --again.
	Again string
	// AsBuilt has Restore run own images by their bookmarks even when their
	// build changed since (changed): the restart after a failed run step
	// whose build again failed runs what the release built, never the
	// failed release's image under the name.
	AsBuilt bool
	// Restart: Restore is the restart after a failed run step, which
	// cannot refuse: a data service the rule would refuse is held on the
	// image its data's history ends on (holdsFor), and --accept-image
	// never reaches it. NoCheck: a full restore, whose data and history
	// come back from its snapshot: nothing checked, its holds derived
	// against the snapshot's window. Reset: a sync that starts the child
	// over (--reset), whose wipe starts every history over (SyncLanding).
	Restart, NoCheck, Reset bool
	// Marked: the environment has a mark, which refuses a release, so a
	// refused import names what goes through instead (ImportLanding).
	Marked bool
	// Base and Snapshots are the environment's directory and where its
	// snapshots go (SnapshotsEnv, BaseEnv when empty, as every script
	// exports them): a snapshot's directory holds a release's listing
	// and bookmarks as s<id> (idOf), and both kinds are the
	// environment's own (own).
	Base, Snapshots string

	// built are the services with a build: section, from the last List.
	built map[string]bool
}

// Service is one of the services a release runs, as compose resolves it
// (compose config, without profiles).
type Service struct {
	Name string
	// Ref is its image: image:, else the name compose gives a build
	// (<compose name>-<service>).
	Ref string
	// Build: it has a build: section. Data: devopsy.data=true, Method
	// how a copy carries it (devopsy.data.copy, volumes by default).
	// NeverPull: pull_policy: never.
	Build, Data, NeverPull bool
	Method                 string
	// DataVersion is its DataVersionLabel, with data only: a version or
	// AnyVersion (cli refuses a data service without one).
	DataVersion string
	// BuildSpec is its build: section as compose resolves it, BuildKey
	// what it comes to (BuildKey, from ListCompose, which knows the
	// release's code).
	BuildSpec json.RawMessage
	BuildKey  string
	// Shares is the service whose build it runs, behind the door (Shared):
	// it has no build: and its image: is that build's name. Profiled: it
	// is under a profile.
	Shares   string
	Profiled bool
}

// own says whether a service's image is the project's own: built (in
// build mode, where devopsy builds what has a build: section) or never
// pulled. Decided by compose and the mode of the release it is read in
// (ModeOf), never by the image: Docker's containerd store gives built
// and loaded images registry digests too.
func (svc Service) own(mode string) bool {
	return svc.NeverPull || svc.Shares != "" || (svc.Build && mode != ModeImage)
}

// entry is one image a release runs.
type entry struct {
	Ref string
	// ID is the image Ref had when bookmarked; "" when Docker had none.
	ID                             string
	Service, Kind, Digest, Version string
	// Build is the BuildKey it was built with, for a service the release
	// built: what a reload checks (ReloadCheck); "" for any other.
	Build string
	// DataVersion is a data service's DataVersionLabel, Tag its TagOf
	// without build: ("" for any other service), as the release runs them:
	// the restart's hold records the held image's own (holds).
	DataVersion, Tag string
	// OwnRef, OwnID, OwnBuild, OwnDigest, OwnDataVersion and OwnTag are
	// the release's own image, for an entry held on another (holdsFor):
	// its name, id, build key and registry digest as the release fetched
	// them, and the version and tag its labels give it, what the rule
	// judges each time it is derived again (ownOf), a reload compares the
	// variables now with (ReloadCheck) and a hold that goes gives back;
	// "" for an entry not held. Set, they also say the entry's bookmark
	// holds another image, never this release's build (Restore).
	OwnRef, OwnID, OwnBuild, OwnDigest, OwnDataVersion, OwnTag string
}

// held says whether e is an entry held on another release's image.
func (e entry) held() bool { return e.OwnRef != "" }

func (s *Set) say(lv report.Level, format string, args ...any) {
	// A session gone takes these lines with it: never a reason to stop. An error docker gave
	// in devopsy's own lines (a project user's, the door's refusal) is passed on as said
	// (report.Logger.Sayf).
	s.log().Sayf(lv, format, args...)
}

// log is the Logger the set says through: its Out, unpainted, at the process's verbosity (a
// debug line only at -v, as the process's own lines).
func (s *Set) log() *report.Logger { return report.New(s.Out, false, report.Default().Verbose()) }

// probed is err, an error of Docker's its caller goes on past (a check of whether an image is
// there, a removal that may fail), returned as it was for the caller's check, what a held devopsy
// said in it passed on through l as a warning first (report.Logger.GoesOn). Every error of
// Docker's neither returned nor said goes through it (TestDockerErrorsNeverDropped): dropped,
// it would take a door's error line with it, a code for the admin among it.
func probed(l *report.Logger, err error) error {
	l.GoesOn(err)
	return err
}

// probed is the package's probed through the set's Logger.
func (s *Set) probed(err error) error { return probed(s.log(), err) }

// words is err as a line of the set says it, passing devopsy's own lines on first
// (report.Logger.Words).
func (s *Set) words(err error) string { return s.log().Words(err) }

// wordsOr is words, or text for an error with no lines of devopsy's own.
func (s *Set) wordsOr(err error, text string) string {
	if _, ok := report.SaidIn(err); ok {
		return s.words(err)
	}
	return text
}

// bookmarkPrefix is the start of a release's bookmarks, the release id
// following it: devopsy-<compose name>-, then the 14-digit id, then,
// when the release names a repository more than once, - and the ref's
// cksum (up to 10 digits). Docker's tags end at 128 characters, so a
// name over 94 is cut to 85 and followed by the first 8 hex digits of its
// sha256, which keeps names that differ only past the cut apart. A
// snapshot's id is one longer (s<id>), so its cksum is in base 36 (up to
// 7 characters): every environment's bookmarks keep the one prefix.
func bookmarkPrefix(composeName string) string {
	if composeName == "" {
		return "devopsy-"
	}
	if len(composeName) > 94 {
		sum := sha256.Sum256([]byte(composeName))
		composeName = composeName[:85] + "-" + hex.EncodeToString(sum[:4])
	}
	return "devopsy-" + composeName + "-"
}

// NamesTag says whether ref's tag is one a release of the environment whose compose name is
// name writes (a bookmark, a snapshot's bookmark, a fetch tag): bookmarkPrefix(name), then s
// and a 14-digit id or the id alone, then its end or -. Anchored so, never by the prefix
// alone: shop-stage's prefix starts shop-stage-2's tags too.
func NamesTag(ref, name string) bool {
	_, tag := SplitRef(ref)
	rest, ok := strings.CutPrefix(tag, bookmarkPrefix(name))
	return ok && name != "" && idThenEnd.MatchString(rest)
}

var idThenEnd = regexp.MustCompile(`^s?[0-9]{14}(-|$)`)

// NameOfTag reads back the compose name of a tag NamesTag would match, for display and
// grouping only: a name over 94 characters comes back cut and hashed (bookmarkPrefix), and an
// environment named with 14 digits may split at the wrong place, so deciding whose a tag is
// goes by NamesTag with the name. ok false for any other tag (a claim's hold, a tag of the
// admin's).
func NameOfTag(ref string) (name string, ok bool) {
	_, tag := SplitRef(ref)
	m := tagName.FindStringSubmatch(tag)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// tagName is a release's tag: devopsy-<name>-, its id (s for a snapshot's), then a cksum or a
// fetch's -f<cksum> (a tool's -t<cksum> reads as a cksum in base 36); the name greedy, so the
// id is the last that fits.
var tagName = regexp.MustCompile(`^devopsy-(.+)-s?[0-9]{14}(-f?[0-9a-z]{1,10})?$`)

// ClaimHold is the hold the door's claim of an image writes for a project, in repo: the
// project's bookmarkPrefix, then claim. and the first 12 hex digits of the image's digest. A
// compose name has no dot, so no bookmark or snapshot of the project's is ever this name, and
// HoldOf counts it like them, so every removal takes the image for held.
func ClaimHold(repo, project, digest string) string {
	if i := strings.LastIndex(digest, ":"); i >= 0 {
		digest = digest[i+1:]
	}
	if len(digest) > 12 {
		digest = digest[:12]
	}
	return repo + ":" + bookmarkPrefix(project) + claimMark + digest
}

// claimMark follows a project's bookmarkPrefix in a ClaimHold.
const claimMark = "claim."

// ClaimHoldOf says whether ref's tag is a ClaimHold, and of which project (as bookmarkPrefix
// wrote it).
func ClaimHoldOf(ref string) (project string, ok bool) {
	rest, ok := HoldOf(ref)
	if !ok {
		return "", false
	}
	i := strings.LastIndex(rest, "-"+claimMark)
	if i <= 0 || !claimDigest.MatchString(rest[i+1+len(claimMark):]) {
		return "", false
	}
	return rest[:i], true
}

var claimDigest = regexp.MustCompile(`^[0-9a-f]{1,12}$`)

// OwnClaimHold says whether tag is one of project's claim holds (ClaimHoldOf).
func OwnClaimHold(tag, project string) bool {
	p, ok := ClaimHoldOf(tag)
	return ok && p == project
}

// RepoOf is a ref's repository: no digest, no tag; a registry's port stays.
func RepoOf(ref string) string {
	repo, _ := SplitRef(ref)
	return repo
}

// SplitRef is a ref's repository and tag ("" for none), its digest dropped: a colon is the
// tag's only past the last slash, so a registry's port stays in the repository.
func SplitRef(ref string) (repo, tag string) {
	r, _, _ := strings.Cut(ref, "@")
	if colon := strings.LastIndex(r, ":"); colon > strings.LastIndex(r, "/") {
		return r[:colon], r[colon+1:]
	}
	return r, ""
}

// HoldOf says whether ref's tag is a bookmark or a hold devopsy writes (bookmarkPrefix,
// devopsy-<compose name>-<release id>[-<cksum>]), and gives what follows devopsy-: the one
// reading of that grammar, for the door's too.
func HoldOf(ref string) (rest string, ok bool) {
	_, tag := SplitRef(ref)
	return strings.CutPrefix(tag, "devopsy-")
}

// Pinned says whether ref names an image by its content (a digest, or an id), which nothing
// moves: any other name is anyone's on the server to move. An id only whole: Docker takes a
// short one as a prefix of any image's (a digest it takes only whole).
func Pinned(ref string) bool {
	return strings.Contains(ref, "@") || wholeID.MatchString(ref)
}

var wholeID = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// RepoKey is the repository as Docker shows it (repoKey), for grouping a server's names.
func RepoKey(ref string) string { return repoKey(ref) }

// repoKey is the repository as Docker shows it: docker.io/library/nginx
// and library/nginx are nginx, docker.io/bitnami/redis is bitnami/redis.
func repoKey(ref string) string {
	domain, rest, _ := SplitDomain(RepoOf(ref))
	if !hubName(domain) {
		return domain + "/" + rest
	}
	return strings.TrimPrefix(rest, "library/")
}

// Familiar is a name as Docker shows it (familiar), what `docker load` prints of an image it
// loaded under ref.
func Familiar(ref string) string { return familiar(ref) }

// familiar is a name as Docker shows it, so a name devopsy computed and
// one Docker reports compare equal: nginx is nginx:latest, and
// nginx:1.27@sha256:... is nginx@sha256:... (a digest wins over a tag).
func familiar(ref string) string {
	if _, digest, ok := strings.Cut(ref, "@"); ok {
		return repoKey(ref) + "@" + digest
	}
	rest := ref[len(RepoOf(ref)):]
	if rest == "" {
		rest = ":latest"
	}
	return repoKey(ref) + rest
}

// digestRef is a ref by digest as Docker takes it: the tag beside the
// digest dropped (nginx@sha256:..., not nginx:1.27@sha256:...).
func digestRef(ref string) string {
	if _, digest, ok := strings.Cut(ref, "@"); ok {
		return RepoOf(ref) + "@" + digest
	}
	return ref
}

// isBookmark says whether a tag (repo:tag) is a release's bookmark.
func isBookmark(tag string) bool {
	_, ok := HoldOf(tag)
	return ok
}

// bookmarks are the bookmark names of a release's entries, in order: a
// repository named more than once gets the ref's cksum, so no bookmark
// overwrites another, and a name two services run on different images
// (one held by digest) the cksum of the ref and the image.
func bookmarks(entries []entry, name, id string) []string {
	count := map[string]int{}
	images := map[string]map[string]bool{}
	for _, e := range entries {
		count[repoKey(e.Ref)]++
		k := familiar(e.Ref)
		if images[k] == nil {
			images[k] = map[string]bool{}
		}
		images[k][e.ID] = true
	}
	prefix := bookmarkPrefix(name)
	bs := make([]string, len(entries))
	for i, e := range entries {
		b := RepoOf(e.Ref) + ":" + prefix + id
		if count[repoKey(e.Ref)] > 1 {
			sum := e.Ref
			if len(images[familiar(e.Ref)]) > 1 {
				sum += " " + e.ID
			}
			base := 10
			if strings.HasPrefix(id, "s") {
				base = 36
			}
			b += "-" + strconv.FormatUint(uint64(cksum([]byte(sum))), base)
		}
		bs[i] = b
	}
	return bs
}

// readList reads a release's ListFile: nil when it has none. Lines
// without an id are an image Docker did not have, or v0.38's.
func readList(rel string) []entry { return readEntries(filepath.Join(rel, ListFile)) }

// readTools reads a release's ToolsFile: nil when it has none.
func readTools(rel string) []entry { return readEntries(filepath.Join(rel, ToolsFile)) }

// toolBookmarks are the bookmark names of a release's tools, in order (toolTag).
func toolBookmarks(tools []entry, name, id string) []string {
	bs := make([]string, len(tools))
	for i, e := range tools {
		bs[i] = toolTag(name, id, e.Ref)
	}
	return bs
}

func readEntries(path string) []entry {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var es []entry
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		col := func(i int) string {
			if i < len(f) {
				return strings.TrimSpace(f[i])
			}
			return ""
		}
		if col(0) != "" {
			es = append(es, entry{Ref: col(0), ID: col(1), Service: col(2), Kind: col(3), Digest: col(4), Version: col(5), Build: col(6), DataVersion: col(7), Tag: col(8), OwnRef: col(9), OwnID: col(10), OwnBuild: col(11), OwnDigest: col(12), OwnDataVersion: col(13), OwnTag: col(14)})
		}
	}
	return es
}

func writeList(rel string, es []entry) error { return writeEntries(filepath.Join(rel, ListFile), es) }

func writeEntries(path string, es []entry) error {
	var b strings.Builder
	for _, e := range es {
		cols := []string{e.Ref, e.ID, e.Service, e.Kind, e.Digest, e.Version, e.Build, e.DataVersion, e.Tag, e.OwnRef, e.OwnID, e.OwnBuild, e.OwnDigest, e.OwnDataVersion, e.OwnTag}
		for len(cols) > 1 && cols[len(cols)-1] == "" {
			cols = cols[:len(cols)-1]
		}
		b.WriteString(strings.Join(cols, "\t") + "\n")
	}
	return writeFile(path, b.String())
}

// writeFile replaces a file whole, so a reader never sees half of it.
func writeFile(path, content string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// Bookmark lists the images a release runs (List), records them with
// their ids and tags each image with its bookmark. A release listed
// before (one fetched again: a rollback or a restart whose bookmarks were
// gone) gives up what the new listing no longer has: its bookmarks go,
// or they would hold their images forever, and the names it dropped are
// recorded (LeftFile) for the next pruning, which holds the lock alone:
// this runs beside other releases' fetches, which may be pulling them.
// A listing that fails keeps the previous one, so its bookmarks are
// still found. Its tools are recorded too (keepTools), so a failed
// release's go with it.
func (s *Set) Bookmark(rel string) {
	id := filepath.Base(rel)
	es, err := s.entries(rel, false)
	if err != nil {
		s.say(report.WarnLevel, "could not list the images of %s: a rollback to it builds or pulls them again", id)
		return
	}
	_, tools, ok := s.beside(rel, withOwnBuilds(es), s.profilesOf(rel, false), true)
	if err := s.keepWithTools(rel, es, tools, ok); err != nil {
		s.say(report.WarnLevel, "could not record the images of %s (%v): a rollback to it builds or pulls them again", id, err)
	}
}

// entries are the images a release runs now, one per service (List),
// each as Docker has it under its name, own or pulled by the release's
// own mode; one its fetch built (FetchFile) by its fetch tag, never the
// project's name, which another environment's fetch may move meanwhile.
// strict: a fetch tag missing fails (a record), else that entry has no
// image (a failed fetch's bookmarks).
func (s *Set) entries(rel string, strict bool) ([]entry, error) {
	svcs, err := s.List(rel)
	if err != nil {
		return nil, err
	}
	mode := ModeOf(rel)
	tags := fetchTags(rel)
	es := make([]entry, 0, len(svcs))
	s.built = map[string]bool{}
	for _, svc := range svcs {
		s.built[svc.Name] = svc.Build
		ref := digestRef(svc.Ref)
		if t, ok := tags[svc.Name]; ok {
			if _, err := s.Docker.ID(t); s.probed(err) != nil && strict {
				return nil, fmt.Errorf("%s: %w (%s)", svc.Name, errFetchedNone, t)
			}
			ref = t
		} else if strict && s.Door && (svc.Build || svc.Shares != "") {
			// Behind the door, with no fetch file, by the name the door built it under.
			if _, err := s.Docker.ID(ref); s.probed(err) != nil {
				return nil, fmt.Errorf("%s: %w (%s)", svc.Name, errFetchedNone, ref)
			}
		} else if !strict && s.Door && !svc.Build && svc.Shares == "" {
			// A failed fetch's, behind the door: a registry's name is never read, which the door
			// answers by claiming it when the project has no claim of it, a pull of what the fetch
			// never got. What it got keeps its claim hold until the project's pruning.
			ref = ""
		}
		es = append(es, s.entryOf(svc, ref, mode))
	}
	return es, nil
}

// entryOf is svc's entry, its image the one Docker has as ref (its own
// name, or a digest holding it), in a release of mode; with no ref, none.
func (s *Set) entryOf(svc Service, ref, mode string) entry {
	e := entry{Ref: svc.Ref, Service: svc.Name, Kind: KindPulled}
	if svc.Data {
		e.DataVersion, e.Tag = svc.DataVersion, svc.tag()
	}
	if svc.own(mode) {
		e.Kind = KindOwn
		if svc.Build {
			e.Build = svc.BuildKey
		}
	}
	if ref == "" {
		return e
	}
	img, err := s.Docker.Inspect(ref)
	if s.probed(err) != nil {
		return e
	}
	e.ID = img.ID
	if e.Kind != KindOwn {
		e.Digest = DigestIn(img, svc.Ref)
		e.Version = sanitize(img.Version)
		if e.Digest == "" {
			// Nothing to hold it by: restored like an own image.
			e.Kind = KindOwn
		}
	}
	return e
}

// tag is what the rule compares of a data service's image (TagOf of
// compose's image:), "" for one with build: or that shares one (Shares),
// which has no tag check: a built data service is protected by its
// version alone.
func (svc Service) tag() string {
	if svc.Build || svc.Shares != "" {
		return ""
	}
	return TagOf(svc.Ref)
}

// DigestIn is img's registry digest for ref's repository, as a name,
// spelled as Docker shows it (mariadb@sha256:..., not
// docker.io/library/mariadb@...): every hold written the same way, so a
// rollback holding the same image never changes the reference compose
// sees, which would recreate the container; "" without one.
func DigestIn(img Image, ref string) string {
	for _, d := range img.Digests {
		if repoKey(d) == repoKey(ref) {
			return repoKey(ref) + "@" + digestOf(d)
		}
	}
	return ""
}

// Pin is ref pinned to digest's content, ref@sha256:... (digest a name's,
// repo@sha256:..., or the digest alone): Docker takes repo:tag@digest and
// resolves the digest, which no build or tag moves, and docker ps shows
// the tag; ref as it is when it carries a digest already, or without one.
// It is what compose runs, from ComposeFile and the door's file alike, so
// a pin has one spelling there; a Docker command goes by ByDigest.
func Pin(ref, digest string) string {
	if i := strings.LastIndex(digest, "@"); i >= 0 {
		digest = digest[i+1:]
	}
	if strings.Contains(ref, "@") || digest == "" {
		return ref
	}
	return ref + "@" + digest
}

// ByDigest is ref's image by digest as Docker names it, repo@sha256:...
// (digest a name's or the digest alone): what a Docker command the door
// runs after a claim takes, the name no longer read.
func ByDigest(ref, digest string) string {
	if i := strings.LastIndex(digest, "@"); i >= 0 {
		digest = digest[i+1:]
	}
	return RepoOf(ref) + "@" + digest
}

// digestOf is a name's digest, sha256:...; "" without one.
func digestOf(ref string) string {
	_, d, _ := strings.Cut(ref, "@")
	return d
}

// keep records a release's entries (ListFile) and tags each image with
// its bookmark, giving up what an earlier listing of it no longer has: a
// snapshot's (BookmarkFrom), which has no tools.
func (s *Set) keep(rel string, es []entry) error {
	return s.keepIn(rel, withOwnBuilds(es), listingKind, nil)
}

// keepWithTools records a release's listing es (keep) then its tools (keepTools), when
// toolsOK (beside's), whatever keep returned: the listing is written before it tags, so a
// record failing on an own bookmark still has the release its tools, which go with it. Each
// file's drops are judged against both (keepIn's others): a name one gives up that the other
// lists is the release's still.
func (s *Set) keepWithTools(rel string, es, tools []entry, toolsOK bool) error {
	es = withOwnBuilds(es)
	others := tools
	if !toolsOK {
		others = readTools(rel)
	}
	err := s.keepIn(rel, es, listingKind, others)
	if toolsOK {
		s.keepTools(rel, tools, es)
	}
	return err
}

// listKind is one of a release's files of images (keepIn): its file, how its bookmarks are
// named, what is said of an image of it that is gone (nil: nothing) and what a pulled one's
// bookmark that could not be put costs, for the release's id.
type listKind struct {
	file  string
	names func(es []entry, name, id string) []string
	gone  func(id, what string) string
	lost  func(id string) string
}

var (
	// listingKind is the release's listing (ListFile).
	listingKind = listKind{file: ListFile, names: bookmarks,
		gone: func(id, what string) string {
			return id + "'s image of " + what + " is gone: a rollback to " + id + " builds or pulls it again"
		},
		lost: func(id string) string { return "a rollback to " + id + " pulls it again" }}
	// toolsKind is its tools (ToolsFile): one gone costs its run a pull, said by nothing.
	toolsKind = listKind{file: ToolsFile, names: toolBookmarks,
		lost: func(id string) string { return "another release's removal may take the name " + id + " runs it by" }}
)

// profiles are a release's services of every profile (ListAll), listed at most once and only
// when something beside its listing needs them (beside), its list nil when the set lists no
// profiles (tests); a listing that failed is said once (said). byName: a tool's image is
// read by its name now (Inspect); else it keeps the one recorded for it. Behind the door
// only a record, right after its fetch claimed its tools, reads them by name: the door's
// inspect of a name the project has not claimed claims it, which pulls.
type profiles struct {
	list         func() ([]Service, error)
	svcs         []Service
	err          error
	loaded, said bool
	byName       bool
}

// profilesOf are rel's, for a record when record.
func (s *Set) profilesOf(rel string, record bool) *profiles {
	ps := &profiles{byName: record || !s.Door}
	if s.ListAll != nil {
		ps.list = func() ([]Service, error) { return s.ListAll(rel) }
	}
	return ps
}

func (ps *profiles) load() ([]Service, error) {
	if !ps.loaded {
		ps.loaded = true
		ps.svcs, ps.err = ps.list()
	}
	return ps.svcs, ps.err
}

// beside splits a release's services beside its listing es (ps, every profile's) into the
// sharers of an own entry's image (sharers: its fetch file names them, else ps does) and, with
// withTools, its tools: every one without build: or pull_policy: never whose service and image
// es has none of, each with its image (profiles' byName). ok false: the tools are not known
// (no listing of every profile, or it failed, said once with what it costs).
func (s *Set) beside(rel string, es []entry, ps *profiles, withTools bool) (sharers map[string]string, tools []entry, ok bool) {
	sharers = map[string]string{}
	listed, own := map[string]bool{}, map[string]bool{}
	for _, e := range es {
		listed[e.Service] = true
		listed[familiar(e.Ref)] = true
		if e.Kind == KindOwn {
			own[familiar(e.Ref)] = true
		}
	}
	tags := fetchTags(rel)
	if tags != nil {
		byTag := map[string]string{}
		for _, e := range es {
			if t := tags[e.Service]; t != "" && e.Service != "" {
				byTag[t] = familiar(e.Ref)
			}
		}
		for svc, t := range tags {
			if ref, found := byTag[t]; found && !listed[svc] {
				sharers[svc] = ref
			}
		}
	}
	needSharers := tags == nil && len(own) > 0
	if ps.list == nil || !needSharers && !withTools {
		return sharers, nil, false
	}
	svcs, err := ps.load()
	if err != nil {
		if !ps.said {
			ps.said = true
			// Every owner of a profiles records tools (a record, a restore, a landing, an undo).
			costs := []string{"its tools stay as they were recorded"}
			if needSharers {
				costs = append(costs, "one sharing a build's image may not run that build")
			}
			s.say(report.WarnLevel, "could not list every profile's services of %s (%v): %s", s.idOf(rel), err, strings.Join(costs, ", and "))
		}
		return sharers, nil, false
	}
	var recorded map[string]string
	if withTools && !ps.byName {
		recorded = map[string]string{}
		for _, t := range readTools(rel) {
			recorded[t.Service+" "+familiar(t.Ref)] = t.ID
		}
	}
	for _, svc := range svcs {
		ref := familiar(svc.Ref)
		switch {
		case listed[svc.Name]:
		case own[ref]:
			if needSharers {
				sharers[svc.Name] = ref
			}
		case !withTools || listed[ref] || svc.Build || svc.NeverPull || svc.Shares != "":
		default:
			e := entry{Ref: svc.Ref, Service: svc.Name, Kind: KindPulled}
			if !ps.byName {
				e.ID = recorded[svc.Name+" "+ref]
			} else if img, err := s.Docker.Inspect(digestRef(svc.Ref)); s.probed(err) == nil {
				e.ID = img.ID
			}
			tools = append(tools, e)
		}
	}
	return sharers, tools, withTools
}

// keepTools records a release's tools (ToolsFile, beside's), each bookmarked by its tool tag,
// so it goes with the release by Remove's rules, giving up what an earlier record of them no
// longer has that listed, its listing as written, does not take. A failure is said and costs
// nothing else: a tool's name stays while any release's tool bookmark names its tag
// (toolTagsOf), so all it costs is this release's own hold on that name.
func (s *Set) keepTools(rel string, tools, listed []entry) {
	if len(tools) == 0 && readTools(rel) == nil {
		return
	}
	if err := s.keepIn(rel, tools, toolsKind, listed); err != nil {
		s.say(report.WarnLevel, "could not record the tools of %s (%v): another release's removal may take the names it runs them by", s.idOf(rel), err)
	}
}

// keepIn is keep of one of a release's files of images (listKind), what it gives up judged
// against es and others, the release's other file as it is written (its listing, its tools).
func (s *Set) keepIn(rel string, es []entry, k listKind, others []entry) error {
	file, namesOf := k.file, k.names
	id := s.idOf(rel)
	old := readEntries(filepath.Join(rel, file))
	// A name and the image it had: a listing again under the same name
	// may give it another image (a rollback holding a newer one), which
	// leaves the old pair to nothing that would remove it.
	listed := map[string]bool{}
	// The names es still gives an image in its refs' repositories, by
	// name and id, which its removal takes (Remove): one of them is no
	// name left behind (review: a dropped entry recorded the release's own
	// mariadb:11.8 and its hold). A digest in another repository (a hold
	// through a mirror) no removal of es takes: it is recorded (review:
	// it outlived every release).
	named := map[string]bool{}
	for _, e := range append(slices.Clip(es), others...) {
		listed[familiar(e.Ref)+" "+e.ID] = true
		named[familiar(digestRef(e.Ref))+" "+e.ID] = true
		if e.Digest != "" && repoKey(e.Digest) == repoKey(e.Ref) {
			named[familiar(e.Digest)+" "+e.ID] = true
		}
	}
	if err := writeEntries(filepath.Join(rel, file), es); err != nil {
		return err
	}
	names := namesOf(es, s.Name, id)
	keep := map[string]bool{}
	// An own image's bookmark is what its release runs it by (resolveBookmarks):
	// one that cannot be put fails the record, before the switch, once the rest
	// are done; a pulled one's only costs a rollback a pull.
	var ownErr error
	for i, e := range es {
		keep[familiar(names[i])] = true
		// By id: another release's fetch may move the name meanwhile.
		if e.ID != "" {
			if _, err := s.Docker.ID(e.ID); errors.Is(s.probed(err), ErrNoImage) {
				// Gone (pruned by hand, a restart's last try as built): nothing to
				// bookmark, and an up builds it again onto the bookmark.
				if k.gone != nil {
					s.say(report.WarnLevel, "%s", k.gone(id, cmp.Or(e.Service, e.Ref)))
				}
				continue
			}
			if err := s.Docker.Tag(e.ID, names[i]); err != nil && e.Kind == KindOwn {
				s.say(report.ErrorLevel, "could not bookmark %s as %s, which %s runs it by: %v", e.Ref, names[i], id, err)
				ownErr = cmp.Or(ownErr, err)
			} else if err != nil {
				s.say(report.WarnLevel, "could not bookmark %s as %s (%v): %s", e.Ref, names[i], err, k.lost(id))
			}
		}
	}
	oldNames := namesOf(old, s.Name, id)
	for i, e := range old {
		if b := oldNames[i]; !keep[familiar(b)] {
			if img, err := s.Docker.ID(b); s.probed(err) == nil {
				if err := s.Docker.Remove(b); err != nil {
					s.leftAdd(b, img, id, err)
				}
			}
		}
		if e.ID != "" && !listed[familiar(e.Ref)+" "+e.ID] {
			// Its names, this one and those other releases of its
			// repositories counted on it to take (Remove): the next pruning
			// retries them, removing a name only once nothing holds or uses
			// its image.
			img, err := s.Docker.Inspect(e.ID)
			s.probed(err)
			if img.named(digestRef(e.Ref)) && !named[familiar(digestRef(e.Ref))+" "+e.ID] && s.takes(digestRef(e.Ref)) {
				s.record(digestRef(e.Ref), e.ID, id, "no release lists it any more")
			}
			for _, t := range img.Tags {
				if !isBookmark(t) && repoKey(t) == repoKey(e.Ref) && !named[familiar(t)+" "+e.ID] && s.takes(t) {
					s.record(t, e.ID, id, "no release lists it any more")
				}
			}
		}
	}
	return ownErr
}

// withOwnBuilds is es with one entry of no service for the own build of
// each service held on another image: its bookmark keeps that build while
// the hold lasts. Nothing else would, its name having moved to the held
// image, and the next pruning anywhere on the server took it, leaving a
// copy or --resolved no image to give the service back on (review). Entries
// from a listing before it go first: the hold may have ended.
func withOwnBuilds(es []entry) []entry {
	var out, builds []entry
	seen := map[string]bool{}
	for _, e := range es {
		if e.Service == "" && e.Kind == KindOwn {
			continue
		}
		out = append(out, e)
		if e.held() && e.OwnDigest == "" && e.OwnID != "" && e.OwnID != e.ID && !seen[e.OwnID] {
			seen[e.OwnID] = true
			builds = append(builds, entry{Ref: e.OwnRef, ID: e.OwnID, Kind: KindOwn, Build: e.OwnBuild})
		}
	}
	return append(out, builds...)
}

// SnapshotsEnv and BaseEnv are where an environment's snapshots go and
// its directory, which every script exports (remote's basePrelude) for
// the devopsy it runs: a Set without its own reads them.
const (
	SnapshotsEnv = "DEVOPSY_INTERNAL_SNAPSHOTS"
	BaseEnv      = "DEVOPSY_INTERNAL_BASE"
)

func (s *Set) snapshots() string { return cmp.Or(s.Snapshots, os.Getenv(SnapshotsEnv)) }

// idOf is the id rel's bookmarks carry: a release's id, s<id> for a
// snapshot's directory (the two kinds' ids may be equal).
func (s *Set) idOf(rel string) string {
	if sn := s.snapshots(); sn != "" && filepath.Clean(filepath.Dir(rel)) == filepath.Clean(sn) {
		// A snapshot being made (<id>.tmp) bookmarks as the snapshot
		// it becomes: its leftover's removal frees them.
		return "s" + strings.TrimSuffix(filepath.Base(rel), ".tmp")
	}
	return filepath.Base(rel)
}

// BookmarkFrom bookmarks the images release rel lists (ListFile) for
// the snapshot directory dir (s<id>), listing them there too: what
// Remove(dir) frees when the snapshot goes.
func (s *Set) BookmarkFrom(dir, rel string) error {
	es := readList(rel)
	if len(es) == 0 {
		return errors.New("release " + filepath.Base(rel) + " lists no images")
	}
	return s.keep(dir, es)
}

// Remove takes a going release's images: its bookmarks are untagged, and
// each image it ran that no other bookmark holds (any release,
// environment or project) and no container uses loses the names in the
// release's repositories that still point to it, so Docker deletes it.
// A name that moved on to another image stays; one whose image a
// container uses is recorded (LeftFile), never stripped from it. Every
// decision comes from Docker's state and the release's listing, so a
// removal cut off anywhere is finished by the next one. An error from
// Docker other than a missing image stops it: the release must stay, so
// the next removal finds its listing again.
func (s *Set) Remove(rel string) error {
	r := s.Removal()
	err := r.Remove(rel)
	r.Done()
	return err
}

// Removal removes several releases' images (Remove each) and says what
// they kept and removed once, at Done: a release listing the images of a
// later one in the same removal would say each time that the later one
// keeps them.
type Removal struct {
	s          *Set
	ids        []string
	stay, gone []string
	// quiet: a pruning's, which says the images it kept at debug alone.
	quiet bool
}

// Removal starts a removal of releases' images.
func (s *Set) Removal() *Removal { return &Removal{s: s} }

// Remove takes rel's images, as Set.Remove does, saying nothing yet.
func (r *Removal) Remove(rel string) error {
	stay, gone, err := r.s.remove(rel)
	r.ids = append(r.ids, r.s.idOf(rel))
	for _, n := range stay {
		r.stay = appendNew(r.stay, n)
	}
	for _, n := range gone {
		r.gone = appendNew(r.gone, n)
	}
	return err
}

// Done says what the removal kept, only names still kept once every
// release went, and what it removed.
func (r *Removal) Done() {
	stay := slices.DeleteFunc(slices.Clone(r.stay), func(n string) bool { return slices.Contains(r.gone, n) })
	pronoun := func(names []string) string {
		if len(names) == 1 {
			return "it"
		}
		return "them"
	}
	one := len(r.ids) == 1
	if len(stay) > 0 {
		why := "other releases use " + pronoun(stay)
		if one {
			why += " too"
		}
		level := report.InfoLevel
		if r.quiet {
			level = report.DebugLevel
		}
		r.s.say(level, "kept %s: %s", strings.Join(stay, ", "), why)
	}
	if len(r.gone) > 0 {
		why := "no other release used " + pronoun(r.gone)
		if one {
			why = "only " + r.ids[0] + " used " + pronoun(r.gone)
		}
		r.s.say(report.InfoLevel, "removed %s: %s", strings.Join(r.gone, ", "), why)
	}
}

// remove is Remove's work, returning the names it kept for other
// releases and the names it removed.
func (s *Set) remove(rel string) (stay, gone []string, err error) {
	// What a fetch of it left (a rollback's fetch killed outright, which no
	// img recover finds): its tags are names no listing has.
	s.dropFetch(rel)
	id := s.idOf(rel)
	es, names := s.releaseEntries(rel)
	if len(es) == 0 {
		return nil, nil, nil
	}
	mine := map[string]bool{}
	imgs := make([]string, len(es))
	for i, e := range es {
		imgs[i] = e.ID
		b := names[i]
		if mine[familiar(b)] {
			continue // a ref listed twice
		}
		mine[familiar(b)] = true
		bm, err := s.Docker.ID(b)
		if errors.Is(err, ErrNoImage) {
			continue
		}
		if err != nil {
			return stay, gone, err
		}
		if imgs[i] == "" { // a v0.38 listing, without ids
			imgs[i] = bm
		}
		if err := s.Docker.Remove(b); err != nil && !errors.Is(err, ErrNoImage) {
			s.leftAdd(b, bm, id, err)
		}
	}
	var order []string
	refs := map[string][]string{}
	for i, img := range imgs {
		if img == "" {
			continue
		}
		if _, ok := refs[img]; !ok {
			order = append(order, img)
		}
		refs[img] = appendNew(refs[img], es[i].Ref)
	}
	// A tool's name is judged on the image it holds now too: it may have moved on since its
	// bookmark (another release's pull), and its last release takes it wherever it is. Never
	// behind the door: it answers a read of a name by claiming it, a pull, and the name is not
	// the project user's to remove.
	for i, e := range es {
		if s.Door || !toolTagOf.MatchString(names[i]) {
			continue
		}
		cur, err := s.Docker.ID(e.Ref)
		if errors.Is(err, ErrNoImage) {
			continue
		}
		if err != nil {
			return stay, gone, err
		}
		if _, ok := refs[cur]; !ok {
			order = append(order, cur)
		}
		refs[cur] = appendNew(refs[cur], e.Ref)
	}
	dead := s.leftBookmarks()
	skip := s.notHolding(mine, dead)
	tools := s.toolTags()
	for _, img := range order {
		read, err := s.Docker.Inspect(img)
		if errors.Is(err, ErrNoImage) {
			continue // gone with its bookmark
		}
		if err != nil {
			return stay, gone, err
		}
		tags := read.Tags
		// Its names in the release's repositories: the ones it listed that
		// still point to the image, and the image's other names there (one
		// release ran mariadb:11, another mariadb:11.4: whichever goes last
		// takes both).
		keys := map[string]bool{}
		var rm []string
		for _, r := range refs[img] {
			keys[repoKey(r)] = true
			if strings.Contains(r, "@") && read.named(digestRef(r)) {
				rm = appendNew(rm, digestRef(r))
			}
		}
		for _, t := range tags {
			if !isBookmark(t) && keys[repoKey(t)] {
				rm = appendNew(rm, t)
			}
		}
		rm = slices.DeleteFunc(rm, func(r string) bool { return !s.takes(r) })
		// A name another release's tool runs by stays, recorded, so a retry takes it once no
		// tool tag names it, whichever release had the tag (a project user's never takes a
		// plain name); and so does its image's digest in its repository, whose removal would
		// strip it.
		var left []string
		toolRepos := map[string]bool{}
		for _, r := range rm {
			named, err := tools.names(r, skip)
			if err != nil {
				return stay, gone, err
			}
			if named {
				toolRepos[repoKey(r)] = true
				s.record(r, img, id, ToolKeeps)
			} else {
				left = append(left, r)
			}
		}
		rm = slices.DeleteFunc(left, func(r string) bool { return strings.Contains(r, "@") && toolRepos[repoKey(r)] })
		if holders := holding(tags, mine, dead[img]); len(holders) > 0 {
			// The releases holding it take the names in their own
			// repositories when they go, a name by digest with its tags
			// (Docker's containerd store takes a repository's names by
			// digest with its last tag there); the ones in others (a
			// mirror beside bitnami/redis) would outlive them all:
			// recorded, retried once nothing holds the image.
			repos := map[string]bool{}
			for _, h := range holders {
				repos[repoKey(h)] = true
			}
			for _, r := range refs[img] {
				stay = appendNew(stay, r)
			}
			for _, r := range rm {
				if !repos[repoKey(r)] {
					s.record(r, img, id, "another release holds its image under another name")
				}
			}
			continue
		}
		if len(rm) == 0 {
			continue
		}
		// A container keeps the image whatever happens to its names: taking
		// all but the last would only cost whoever runs them a pull.
		users, err := s.Docker.Users(img)
		if err != nil {
			return stay, gone, err
		}
		if len(users) > 0 {
			why := "a container of " + strings.Join(describe(users), ", ") + " uses its image"
			for _, r := range rm {
				s.record(r, img, id, why)
			}
			s.say(report.WarnLevel, "%s stay: %s (recorded: --releases lists them, the next pruning retries)", strings.Join(rm, ", "), why)
			continue
		}
		for _, r := range rm {
			// Gone already: removing a sibling name took the image.
			if err := s.Docker.Remove(r); err != nil && !errors.Is(err, ErrNoImage) {
				s.leftAdd(r, img, id, err)
			} else {
				gone = append(gone, r)
			}
		}
	}
	return stay, gone, nil
}

// takes says whether a removal or a retry takes ref, a name of a release's repositories that
// is no bookmark: behind the door only a build's name, which the project alone writes
// (DoorBuild). Any other there is a registry's name, which the door leaves as it is and
// answers as removed: never removed, recorded or said removed, it is the server's, and goes
// with the image's last name in its repository.
func (s *Set) takes(ref string) bool {
	if !s.Door {
		return true
	}
	_, _, ok := IsDoorBuild(ref)
	return ok
}

// toolTagOf matches a release's tool tag (toolTag), its cksum after -t: never a snapshot's
// tag (its id follows s), nor a cksum of a repository named twice (base 10).
var toolTagOf = regexp.MustCompile(`-[0-9]{14}-t[0-9a-z]{1,7}$`)

// ToolKeeps is why a removal leaves a name recorded (LeftFile) while a release's tool tag
// names it: no failure, a name a tool runs by.
const ToolKeeps = "kept: a release's tool runs by it"

// toolTagsOf reads the tags of a repository, each once per toolTags (a removal's).
type toolTagsOf struct {
	s    *Set
	read map[string][]string
}

func (s *Set) toolTags() *toolTagsOf { return &toolTagsOf{s: s, read: map[string][]string{}} }

// names says whether a tool tag of a release, none of skip's (the going release's, the
// record's dead ones), names ref (its cksum, toolTag's, after -t): a tool runs by its name,
// never a pin, whatever image its bookmark sits on, so the name stays while one does and goes
// once none does. Server-wide by the tags alone, reading no release's files. Behind the door
// never: a project user's removal of a name it does not write does nothing.
func (tt *toolTagsOf) names(ref string, skip map[string]bool) (bool, error) {
	s := tt.s
	if s.Door || isBookmark(ref) || strings.Contains(ref, "@") {
		return false, nil
	}
	repo := repoKey(ref)
	tags, ok := tt.read[repo]
	if !ok {
		var err error
		if tags, err = s.Docker.RepoTags(repo); err != nil {
			return false, err
		}
		tt.read[repo] = tags
	}
	return ToolTagNames(ref, tags, skip), nil
}

// ToolTagNames says whether one of repoTags (the tags of ref's repository), none of skip's, is
// a release's tool tag naming ref (toolTag: the cksum of the name after -t): never a bookmark
// or a reference by digest, which no tool runs by.
func ToolTagNames(ref string, repoTags []string, skip map[string]bool) bool {
	if isBookmark(ref) || strings.Contains(ref, "@") {
		return false
	}
	mark := "-t" + strconv.FormatUint(uint64(cksum([]byte(familiar(ref)))), 36)
	for _, t := range repoTags {
		_, tag := SplitRef(t)
		if !skip[familiar(t)] && repoKey(t) == repoKey(ref) && toolTagOf.MatchString(tag) && strings.HasSuffix(tag, mark) {
			return true
		}
	}
	return false
}

// Held says whether devopsy holds an image whose names are tags, by the two rules a removal
// keeps by: one of them is a hold (HoldOf: a release's bookmark, a snapshot's, a tool's, a
// claim's), or a release's tool tag names one of them (ToolTagNames, with repoTags a
// repository's tags), whatever image that tool tag is on, since a tool runs by its name.
func Held(tags []string, repoTags func(repo string) []string) bool {
	for _, t := range tags {
		if _, hold := HoldOf(t); hold || ToolTagNames(t, repoTags(repoKey(t)), nil) {
			return true
		}
	}
	return false
}

// releaseEntries are a release's listing and its tools, in that order, with their bookmarks'
// names: what its removal takes, its tools by the same rules as its images.
func (s *Set) releaseEntries(rel string) ([]entry, []string) {
	id := s.idOf(rel)
	listed, tools := readList(rel), readTools(rel)
	return append(slices.Clip(listed), tools...), append(bookmarks(listed, s.Name, id), toolBookmarks(tools, s.Name, id)...)
}

// holding are the bookmarks among an image's tags that are not in mine
// nor dead.
func holding(tags []string, mine, dead map[string]bool) []string {
	var hs []string
	for _, t := range tags {
		if isBookmark(t) && !mine[familiar(t)] && !dead[familiar(t)] {
			hs = append(hs, t)
		}
	}
	return hs
}

// describe names compose projects for messages, once each.
func describe(users []string) []string {
	var ds []string
	for _, u := range users {
		if u == "" {
			u = "a project outside Compose"
		}
		ds = appendNew(ds, u)
	}
	return ds
}

func appendNew(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// Prune retries the project's record (Retry), then removes the dangling images
// removals left (PruneDangling).
func (s *Set) Prune() {
	s.Retry()
	s.PruneDangling()
}

// PruneDangling removes the dangling images no container uses (docker image prune -f,
// server-wide: an untagged image built by hand goes too), saying what it freed.
func (s *Set) PruneDangling() {
	if freed, err := s.Docker.Prune(); s.probed(err) == nil && freed != "" && freed != "0B" {
		s.say(report.InfoLevel, "dangling images pruned, %s freed", freed)
	}
}

// left is one line of LeftFile.
type left struct {
	time, name, release, ref, id, why string
}

func (l left) line() string {
	return strings.Join([]string{l.time, l.name, l.release, l.ref, l.id, l.why}, "\t") + "\n"
}

// readLeft reads a record: a last line cut short of its newline counts.
func readLeft(path string) []left {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var ls []left
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.SplitN(sc.Text(), "\t", 6)
		if len(p) < 6 || p[3] == "" {
			continue
		}
		ls = append(ls, left{p[0], p[1], p[2], p[3], p[4], p[5]})
	}
	return ls
}

// leftAdd records a name Docker refused to remove, then says so: a
// session gone must not cost the record.
func (s *Set) leftAdd(ref, img, release string, err error) {
	why := report.OneLine(err)
	s.record(ref, img, release, why)
	s.say(report.WarnLevel, "%s stays: %s (recorded: --releases lists it, the next pruning retries)", ref, s.wordsOr(err, why))
}

// record appends a name to the project's record, once. One write with
// O_APPEND, never a rewrite: environments of one project record beside
// each other under the shared lock; only Retry, alone under the lock,
// rewrites it.
func (s *Set) record(ref, img, release, why string) {
	for _, l := range readLeft(s.Left) {
		if l.ref == ref && l.id == img {
			return
		}
	}
	name := strings.ReplaceAll(s.Name, " ", "_")
	if name == "" {
		name = "a release"
	}
	line := left{strconv.FormatInt(time.Now().Unix(), 10), name, release, ref, img, strings.Join(strings.Fields(why), " ")}.line()
	err := os.MkdirAll(filepath.Dir(s.Left), 0o755)
	if err == nil {
		var f *os.File
		if f, err = os.OpenFile(s.Left, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644); err == nil {
			_, err = f.WriteString(line)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
	}
	if err != nil {
		s.say(report.WarnLevel, "could not record %s (%v): remove it by hand once nothing uses it", ref, err)
	}
}

// Retry goes over the project's record (retried): a line goes once its name is gone, points
// to another image or is removed; any other stays.
func (s *Set) Retry() { s.RetryOnly(nil) }

// RetryOnly is Retry removing only the names only gives (Retryable's), every name for nil: a
// line whose name it would remove and only leaves out stays recorded.
func (s *Set) RetryOnly(only func(Retried) bool) {
	ls := readLeft(s.Left)
	if len(ls) == 0 {
		return
	}
	// Said before the reads, whose count grows with the environments sharing images.
	what := "the image name an earlier release left"
	if len(ls) > 1 {
		what = fmt.Sprintf("the %d image names earlier releases left", len(ls))
	}
	s.say(report.InfoLevel, "checking %s", what)
	var keep []left
	for _, l := range ls {
		switch s.retried(l) {
		case leftKept:
			keep = append(keep, l)
		case leftRemoved:
			if only != nil && !only(l.retried()) {
				keep = append(keep, l)
				continue
			}
			if err := s.Docker.Remove(l.ref); s.probed(err) != nil {
				keep = append(keep, l)
				continue
			}
			s.say(report.InfoLevel, "removed %s, left by release %s of %s", l.ref, l.release, l.name)
		}
	}
	if len(keep) == 0 {
		os.Remove(s.Left)
		return
	}
	var b strings.Builder
	for _, l := range keep {
		b.WriteString(l.line())
	}
	if err := writeFile(s.Left, b.String()); err != nil {
		s.say(report.WarnLevel, "could not rewrite %s (%v): it is retried as it was", s.Left, err)
	}
}

// What Retry does with a line of the record (retried).
const (
	leftDropped = iota // its name is gone, or points to another image: the line goes
	leftKept           // it stays recorded
	leftRemoved        // its name is removed, then the line goes
)

// retried is what Retry does with the line l, read by the image the line recorded, never by
// its name (Image.named): a line whose image is gone, or no longer has the name, goes, and so
// does one of a name the set never takes (takes), unread. A name
// a release holds again stays recorded, since that release's removal only removes the names
// it listed, and so does one whose image a container uses (taking a name from it frees
// nothing). Any error but a missing image keeps the line.
func (s *Set) retried(l left) int {
	if l.id == "" || (!isBookmark(l.ref) && !s.takes(l.ref)) {
		return leftDropped // every writer records the image; no name the set takes
	}
	img, err := s.Docker.Inspect(l.id)
	switch {
	case errors.Is(s.probed(err), ErrNoImage):
		return leftDropped
	case err != nil:
		return leftKept
	case !img.named(l.ref):
		return leftDropped
	case !isBookmark(l.ref) && (s.held(img) || s.used(l.id) || s.toolRuns(l.ref)):
		return leftKept
	}
	return leftRemoved
}

// Retried is a name of the record Retry would remove now: Ref on the image Image, left by
// release Release of the environment Name.
type Retried struct {
	Ref, Image, Release, Name string
}

// retried is the line as Retryable gives it.
func (l left) retried() Retried {
	return Retried{Ref: l.ref, Image: l.id, Release: l.release, Name: l.name}
}

// Retryable are the names of the record Retry would remove now (retried), in its order.
func (s *Set) Retryable() []Retried {
	var out []Retried
	for _, l := range readLeft(s.Left) {
		if s.retried(l) == leftRemoved {
			out = append(out, l.retried())
		}
	}
	return out
}

// held says whether a bookmark holds img (holding), as one read of it gave its tags.
func (s *Set) held(img Image) bool {
	return len(holding(img.Tags, nil, s.leftBookmarks()[img.ID])) > 0
}

// leftBookmarks are the bookmarks the project's record holds, per image
// they were recorded on: their release went, or no longer counts on
// them, so they hold nothing (Retry removes them). Taken for holders, a
// release of the project running that image again kept its names for
// them, and once the retry removed the bookmark the names outlived every
// release (found by TestDataRandom).
func (s *Set) leftBookmarks() map[string]map[string]bool {
	dead := map[string]map[string]bool{}
	for _, l := range readLeft(s.Left) {
		if isBookmark(l.ref) {
			if dead[l.id] == nil {
				dead[l.id] = map[string]bool{}
			}
			dead[l.id][familiar(l.ref)] = true
		}
	}
	return dead
}

// toolRuns says whether a release's tool runs by ref (toolTagsOf.names), none the record holds
// dead; when Docker cannot tell, one does.
func (s *Set) toolRuns(ref string) bool {
	named, err := s.toolTags().names(ref, s.notHolding(nil, s.leftBookmarks()))
	return err != nil || named
}

// notHolding are the bookmarks that hold nothing for a removal or a retry: mine (the going
// release's) and every one the record holds dead (leftBookmarks), whatever image.
func (s *Set) notHolding(mine map[string]bool, dead map[string]map[string]bool) map[string]bool {
	skip := maps.Clone(mine)
	if skip == nil {
		skip = map[string]bool{}
	}
	for _, d := range dead {
		maps.Copy(skip, d)
	}
	return skip
}

// used says whether a container uses an image; when Docker cannot tell,
// one does.
func (s *Set) used(img string) bool {
	users, err := s.Docker.Users(img)
	return s.probed(err) != nil || len(users) > 0
}

func sortStrings(ss []string) { sort.Strings(ss) }
