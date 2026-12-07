package images

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// fakeDocker is Docker's image store as the rules see it: names (tags
// and digests) pointing to images, containers pinning them. Removing a
// name untags it while the image has another; the last one deletes the
// image, refused while a container, even a stopped one, uses it. Names
// are kept and shown as Docker shows them (docker.io/library/nginx is
// nginx). fail, when set, makes the next call of that method fail.
type fakeDocker struct {
	images     map[string]bool
	names      map[string]string
	containers []container
	// containersErr is what Containers fails with, when set.
	containersErr error
	fail          map[string]bool
	// digests are each image's registry names (repo@<its id>, as on
	// Docker's containerd store, where a pulled image's id is its
	// index digest), created its build times, versions its labels.
	digests  map[string][]string
	created  map[string]time.Time
	versions map[string]string
	// upstream is what a registry's tags point to now, registry every
	// image it serves by digest (its digests): what Pull fetches.
	upstream map[string]string
	registry map[string][]string
	// outside are names a plain up pulled (name, a space, its image).
	outside []string
	// strictRepo finds and pulls an image by digest only in the
	// reference's repository, as Docker does (busybox@sha256:... never
	// matches asdf@sha256:...); off, any repository's digest does.
	strictRepo bool
	// otherPlatform are images the registry has for another platform
	// only: a pull fails as Docker's does.
	otherPlatform map[string]bool
	// repoTagsRead counts RepoTags' reads, by repository.
	repoTagsRead map[string]int
}

func (d *fakeDocker) failing(method string) error {
	if d.fail[method] {
		delete(d.fail, method)
		return fmt.Errorf("Cannot connect to the Docker daemon")
	}
	return nil
}

type container struct {
	started             time.Time
	image, project, ref string
	// digest is its devopsy.digest label.
	digest string
	// service and state: "" is a running container of no service.
	service, state string
}

func newFake() *fakeDocker {
	return &fakeDocker{images: map[string]bool{}, names: map[string]string{}, digests: map[string][]string{}, created: map[string]time.Time{}, versions: map[string]string{}, upstream: map[string]string{}, registry: map[string][]string{}}
}

func (d *fakeDocker) Inspect(ref string) (Image, error) {
	if err := d.failing("Inspect"); err != nil {
		return Image{}, err
	}
	id, err := d.ID(ref)
	if err != nil {
		// A pulled image is found by any of its digests, name or not.
		if i, ok := d.byDigest(ref); ok {
			id, err = i, nil
		}
		if err != nil {
			return Image{}, err
		}
	}
	tags, _ := d.tags(id)
	return Image{ID: id, Digests: d.digests[id], Tags: tags, Created: d.created[id], Version: d.versions[id]}, nil
}

// byDigest is the image a <repository>@<digest> reference names among the
// images' registry digests (RepoDigests), as Docker resolves one that is
// no name of its own.
func (d *fakeDocker) byDigest(ref string) (string, bool) {
	id, ok := "", false
	if digest := digestOf(ref); digest != "" {
		for i, ds := range d.digests {
			for _, x := range ds {
				if digestOf(x) == digest && d.images[i] && (!d.strictRepo || repoKey(x) == repoKey(ref)) {
					id, ok = i, true
				}
			}
		}
	}
	return id, ok
}

func (d *fakeDocker) ID(ref string) (string, error) {
	if err := d.failing("ID"); err != nil {
		return "", err
	}
	if id, ok := d.names[familiar(ref)]; ok {
		return id, nil
	}
	if d.images[ref] {
		return ref, nil
	}
	return "", ErrNoImage
}

// tags are an image's names, as Inspect gives them (RepoTags).
func (d *fakeDocker) tags(id string) ([]string, error) {
	if !d.images[id] {
		return nil, ErrNoImage
	}
	// A name by digest too, as Docker's containerd store lists one an
	// image was pulled by.
	var ts []string
	for n, i := range d.names {
		if i == id {
			ts = append(ts, n)
		}
	}
	sort.Strings(ts)
	return ts, nil
}

func (d *fakeDocker) RepoTags(repo string) ([]string, error) {
	if err := d.failing("RepoTags"); err != nil {
		return nil, err
	}
	if d.repoTagsRead == nil {
		d.repoTagsRead = map[string]int{}
	}
	d.repoTagsRead[repoKey(repo)]++
	var ns []string
	for n := range d.names {
		if !strings.Contains(n, "@") && repoKey(n) == repoKey(repo) {
			ns = append(ns, n)
		}
	}
	sort.Strings(ns)
	return ns, nil
}

func (d *fakeDocker) Tag(src, dst string) error {
	if err := d.failing("Tag"); err != nil {
		return err
	}
	id, err := d.ID(src)
	if err != nil {
		// docker tag takes a digest reference as its source too, resolved
		// as inspect resolves it.
		i, ok := d.byDigest(src)
		if !ok {
			return err
		}
		id = i
	}
	d.names[familiar(dst)] = id
	// As Docker's containerd store: a pulled image tagged into another
	// repository gets that repository's digest name too (RepoDigests
	// lists it), and repo@digest then finds it there (checked on Docker
	// 28 with the containerd store, 2026-10-26).
	if len(d.digests[id]) > 0 {
		d.digests[id] = appendNew(d.digests[id], repoKey(dst)+"@"+id)
	}
	return nil
}

// Remove removes a name as Docker's containerd store does (checked on Docker 29.9 with that
// store, 2026-12-07): by digest, every name of the image in that repository, the digest found as
// inspect finds one that is no name of its own (RepoDigests); a tag, itself, and with it the
// repository's names by digest once the image has no other tag there. The image goes with its
// last name, refused whole while a container, even a stopped one, uses it, and RepoDigests
// lists a repository only while the image has a name there.
func (d *fakeDocker) Remove(ref string) error {
	ref = familiar(ref)
	byDigest := strings.Contains(ref, "@")
	id, named := d.names[ref]
	if !named && byDigest {
		if i, found := d.byDigest(ref); found && slices.ContainsFunc(d.digests[i], func(x string) bool { return familiar(x) == ref }) {
			id = i
		}
	}
	if id == "" {
		return ErrNoImage
	}
	var gone, digests []string
	all, lastTag := 0, true
	for n, i := range d.names {
		if i != id {
			continue
		}
		all++
		switch {
		case n == ref:
			gone = append(gone, n)
		case repoKey(n) != repoKey(ref):
		case byDigest:
			gone = append(gone, n)
		case strings.Contains(n, "@"):
			digests = append(digests, n)
		default:
			lastTag = false
		}
	}
	if !byDigest && lastTag {
		gone = append(gone, digests...)
	}
	if len(gone) == all {
		for _, c := range d.containers {
			if c.image == id {
				return fmt.Errorf("conflict: unable to delete %s (must be forced) - container is using its referenced image %s", ref, id)
			}
		}
		delete(d.images, id)
	}
	for _, n := range gone {
		delete(d.names, n)
	}
	d.digests[id] = slices.DeleteFunc(d.digests[id], func(x string) bool {
		for n, i := range d.names {
			if i == id && repoKey(n) == repoKey(x) {
				return false
			}
		}
		return true
	})
	return nil
}

func (d *fakeDocker) Users(id string) ([]string, error) {
	if err := d.failing("Users"); err != nil {
		return nil, err
	}
	var us []string
	for _, c := range d.containers {
		if c.image == id {
			us = append(us, c.project)
		}
	}
	return us, nil
}

func (d *fakeDocker) Prune() (string, error) {
	n := 0
outer:
	for id := range d.images {
		for _, i := range d.names {
			if i == id {
				continue outer
			}
		}
		for _, c := range d.containers {
			if c.image == id {
				continue outer
			}
		}
		delete(d.images, id)
		n++
	}
	if n == 0 {
		return "0B", nil
	}
	return fmt.Sprintf("%dMB", n), nil
}

func (d *fakeDocker) Pull(ref string) error {
	if err := d.failing("Pull"); err != nil {
		return err
	}
	if d.otherPlatform[digestOf(ref)] {
		return fmt.Errorf("Error response from daemon: no matching manifest for linux/arm64/v8 in the manifest list entries")
	}
	if digest := digestOf(ref); digest != "" {
		// By digest: only an image the registry has, kept as a name of
		// its own (as on Docker's containerd store).
		for id, ds := range d.registry {
			for _, x := range ds {
				if digestOf(x) == digest && (!d.strictRepo || repoKey(x) == repoKey(ref)) {
					d.images[id] = true
					d.names[familiar(digestRef(ref))] = id
					d.digests[id] = appendNew(d.digests[id], repoKey(ref)+"@"+id)
					return nil
				}
			}
		}
		return fmt.Errorf("manifest unknown: %s", ref)
	}
	id, ok := d.upstream[familiar(ref)]
	if !ok {
		return fmt.Errorf("manifest unknown: %s", ref)
	}
	d.pull(ref, id)
	return nil
}

func (d *fakeDocker) Containers(project string) ([]Container, error) {
	if err := d.failing("Containers"); err != nil {
		return nil, err
	}
	if d.containersErr != nil {
		return nil, d.containersErr
	}
	var cs []Container
	for i, c := range d.containers {
		if c.project == project && c.service != "" {
			st := c.state
			if st == "" {
				st = "running"
			}
			cs = append(cs, Container{Name: fmt.Sprintf("%s-%s-%d", project, c.service, i), Service: c.service, Image: c.image, Ref: c.ref, State: st, Digest: c.digest, Started: c.started})
		}
	}
	return cs, nil
}

// pull points ref at a new image, or at an existing one, which gets
// the ref's repository's digest.
func (d *fakeDocker) pull(ref, id string) {
	d.images[id] = true
	d.names[familiar(ref)] = id
	d.digests[id] = appendNew(d.digests[id], d.publish(ref, id))
}

// publish puts an image in the registry under ref, without pulling it:
// its digest is the one ref names, else its id.
func (d *fakeDocker) publish(ref, id string) string {
	dg := repoKey(ref) + "@" + id
	if digest := digestOf(ref); digest != "" {
		dg = repoKey(ref) + "@" + digest
	}
	d.registry[id] = appendNew(d.registry[id], dg)
	if !strings.Contains(ref, "@") {
		d.upstream[familiar(ref)] = id
	}
	return dg
}

// services are a listing's services, named after their refs; a ref
// ending in -app is built.
func services(refs []string) []Service {
	r := strings.NewReplacer(":", "-", "/", "-", "@", "-", ".", "-")
	svcs := make([]Service, len(refs))
	for i, ref := range refs {
		svcs[i] = Service{Name: r.Replace(ref), Ref: ref, Build: strings.HasSuffix(ref, "-app")}
	}
	return svcs
}

func TestCksum(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("cksum"); err != nil {
		t.Skip("no cksum")
	}
	for _, s := range []string{"postgres:15", "x@sha256:abc", "registry:5000/app:1", ""} {
		cmd := exec.Command("cksum")
		cmd.Stdin = strings.NewReader(s)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		if want, got := strings.Fields(string(out))[0], fmt.Sprint(cksum([]byte(s))); got != want {
			t.Errorf("cksum(%q) = %s, want %s", s, got, want)
		}
	}
}

func TestBookmarkPrefix(t *testing.T) {
	t.Parallel()
	if got := bookmarkPrefix("app-prod"); got != "devopsy-app-prod-" {
		t.Errorf("short: %q", got)
	}
	if got := bookmarkPrefix(""); got != "devopsy-" {
		t.Errorf("empty: %q", got)
	}
	long1 := strings.Repeat("a", 94)
	if bookmarkPrefix(long1) != "devopsy-"+long1+"-" {
		t.Errorf("94 characters are kept")
	}
	long2, long3 := strings.Repeat("b", 120)+"x", strings.Repeat("b", 120)+"y"
	p2, p3 := bookmarkPrefix(long2), bookmarkPrefix(long3)
	if p2 == p3 || len(p2) != len("devopsy-")+85+1+8+1 {
		t.Errorf("long names: %q %q", p2, p3)
	}
	// The longest tag: prefix, a 14-digit id, - and a 10-digit cksum (a
	// snapshot's: TestSnapshotBookmarkLength).
	if n := len(p2) + 14 + 1 + 10; n > 128 {
		t.Errorf("a tag can reach %d characters", n)
	}
	if bookmarkPrefix(long2) != p2 {
		t.Errorf("not stable")
	}
}

// A release's tags are a name's only anchored: its prefix, an id (a snapshot's s<id>), then the
// end or -, so shop-stage's never take shop-stage-2's, nor the other way; a name over 94
// characters by its cut prefix. Read back, a tag gives its name for display, the long one cut,
// and a claim's hold or another tag none.
func TestNamesTag(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("l", 100)
	cut := strings.TrimSuffix(strings.TrimPrefix(bookmarkPrefix(long), "devopsy-"), "-")
	for _, c := range []struct {
		ref, name string
		want      bool
	}{
		{"app:devopsy-shop-stage-20261101000000", "shop-stage", true},
		{"app:devopsy-shop-stage-20261101000000-123456", "shop-stage", true},
		{"app:devopsy-shop-stage-s20261101000000-a1b2", "shop-stage", true},
		{"app:devopsy-shop-stage-20261101000000-fz9", "shop-stage", true},
		{"app:devopsy-shop-stage-20261101000000-tz9", "shop-stage", true},
		{"registry.example.com:5000/app:devopsy-shop-stage-20261101000000", "shop-stage", true},
		{"app:devopsy-shop-stage-2-20261101000000", "shop-stage", false},
		{"app:devopsy-shop-stage-20261101000000", "shop-stage-2", false},
		{"app:devopsy-shop-stage-2-20261101000000", "shop-stage-2", true},
		{"app:devopsy-shop-stage-2026110100000", "shop-stage", false},
		{"app:devopsy-shop-stage-202611010000001", "shop-stage", false},
		{"app:devopsy-shop-stage-claim.abababababab", "shop-stage", false},
		{"app:devopsy-shop-stage-20261101000000", "", false},
		{"app:" + bookmarkPrefix(long) + "20261101000000", long, true},
		{"app:" + bookmarkPrefix(long) + "20261101000000", long[:99] + "m", false},
	} {
		if got := NamesTag(c.ref, c.name); got != c.want {
			t.Errorf("NamesTag(%q, %q) = %v", c.ref, c.name, got)
		}
	}
	for ref, want := range map[string]string{
		"app:devopsy-shop-stage-20261101000000":          "shop-stage",
		"app:devopsy-shop-stage-2-s20261101000000-a1b2":  "shop-stage-2",
		"app:devopsy-shop-stage-20261101000000-f3x":      "shop-stage",
		"app:devopsy-shop-stage-20261101000000-t3x":      "shop-stage",
		"app:devopsy-shop-20261101000000-20261102000000": "shop-20261101000000",
		"app:" + bookmarkPrefix(long) + "20261101000000": cut,
		"app:devopsy-shop-claim.abababababab":            "",
		"app:1.37":                                       "",
	} {
		if got, ok := NameOfTag(ref); got != want || ok != (want != "") {
			t.Errorf("NameOfTag(%q) = %q %v, want %q", ref, got, ok, want)
		}
	}
}

// A claim's hold is a hold by HoldOf, so every removal takes its image for held, its project
// read back from it (ClaimHoldOf, OwnClaimHold), and no bookmark of the project's (an
// environment named claim's included) is one: a hold within 128 characters for the longest
// project name.
func TestClaimHold(t *testing.T) {
	t.Parallel()
	d := "sha256:" + strings.Repeat("ab", 32)
	h := ClaimHold("registry.example.com/blog/private", "my-shop", d)
	if h != "registry.example.com/blog/private:devopsy-my-shop-claim.abababababab" {
		t.Errorf("ClaimHold: %q", h)
	}
	if p, ok := ClaimHoldOf(h); !ok || p != "my-shop" {
		t.Errorf("ClaimHoldOf(%q): %q %v", h, p, ok)
	}
	if !isBookmark(h) || len(holding([]string{h}, nil, nil)) != 1 {
		t.Errorf("%s holds nothing", h)
	}
	if !OwnClaimHold(h, "my-shop") || OwnClaimHold(h, "my") || OwnClaimHold("busybox:devopsy-my-shop-prod-20260101000000", "my-shop") {
		t.Errorf("OwnClaimHold reads %s as another's, or a bookmark as a claim's hold", h)
	}
	for _, b := range []string{"busybox:devopsy-my-shop-claim-20260101000000", "busybox:devopsy-my-shop-prod-20260101000000-123", "busybox:devopsy-my-shop-prod-s20260101000000", "busybox:claim.abababababab", "busybox:1.37"} {
		if p, ok := ClaimHoldOf(b); ok {
			t.Errorf("ClaimHoldOf(%q): a claim's hold of %q", b, p)
		}
	}
	_, tag := SplitRef(ClaimHold("busybox", strings.Repeat("a", 200), d))
	if len(tag) > 128 {
		t.Errorf("a claim's hold of %d characters", len(tag))
	}
}

func TestRepo(t *testing.T) {
	t.Parallel()
	for ref, want := range map[string]string{
		"nginx":                     "nginx",
		"nginx:1.27":                "nginx",
		"registry:5000/app":         "registry:5000/app",
		"registry:5000/app:abc":     "registry:5000/app",
		"x@sha256:abc":              "x",
		"x:1@sha256:abc":            "x",
		"docker.io/library/nginx:1": "docker.io/library/nginx",
	} {
		if got := RepoOf(ref); got != want {
			t.Errorf("RepoOf(%q) = %q, want %q", ref, got, want)
		}
	}
	if repoKey("docker.io/library/nginx:1") != "nginx" || repoKey("library/nginx") != "nginx" || repoKey("index.docker.io/x/y") != "x/y" {
		t.Errorf("repoKey does not resolve Docker Hub's names")
	}
}

// env is one environment of the model: its releases directory and the
// listing each release's fetch gives.
type env struct {
	set     *Set
	dir     string
	lists   map[string][]string
	current string
	n       int
}

func newEnv(t *testing.T, d *fakeDocker, name, left string, out *bytes.Buffer) *env {
	e := &env{dir: filepath.Join(t.TempDir(), name, "releases"), lists: map[string][]string{}}
	e.set = &Set{Docker: d, Name: name, Left: left, Out: out, List: func(rel string) ([]Service, error) {
		return services(e.lists[filepath.Base(rel)]), nil
	}}
	return e
}

func (e *env) rel(id string) string { return filepath.Join(e.dir, id) }

func (e *env) newRelease(refs ...string) string {
	e.n++
	id := fmt.Sprintf("2026101600%04d", e.n)
	if err := os.MkdirAll(e.rel(id), 0o755); err != nil {
		panic(err)
	}
	e.lists[id] = refs
	return id
}

// run gives the environment's containers the images its names point to.
func (e *env) run(d *fakeDocker) {
	var cs []container
	for _, c := range d.containers {
		if c.project != e.set.Name {
			cs = append(cs, c)
		}
	}
	holds, _, _ := composeFacts(e.rel(e.current))
	for _, svc := range services(e.lists[e.current]) {
		ref := svc.Ref
		if h := holds[svc.Name]; h != "" {
			ref = h
		}
		if img, err := d.Inspect(ref); err == nil {
			cs = append(cs, container{image: img.ID, project: e.set.Name, service: svc.Name})
		}
	}
	d.containers = cs
}

func (e *env) releases() []string {
	dirs, _ := os.ReadDir(e.dir)
	var ids []string
	for _, d := range dirs {
		ids = append(ids, d.Name())
	}
	return ids
}

// Two environments sharing mariadb:11 (one sometimes as its alias
// mariadb:11.4) release, fail, roll back and remove releases at random,
// some releases with a tool under a profile, jq:1.8, which both pull and
// its registry moves forward. At every step: every kept release's
// bookmarks, its tools' too, point to the images it recorded, a current
// release's tool's name is there, a restore never moves a name another
// environment's container uses, and once
// every release and container is gone, no image is left, a tool's
// included.
func TestRandomHistory(t *testing.T) {
	t.Parallel()
	for seed := int64(1); seed <= 200; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { randomHistory(t, seed) })
	}
}

func randomHistory(t *testing.T, seed int64) {
	rng := rand.New(rand.NewSource(seed))
	d := newFake()
	var out bytes.Buffer
	left := filepath.Join(t.TempDir(), LeftFile)
	envs := []*env{newEnv(t, d, "app-a", left, &out), newEnv(t, d, "app-b", left, &out)}
	// Each release's tools, its profile's services beside its listing's (ListAll).
	tools := map[*env]map[string][]string{}
	for _, e := range envs {
		e, ts := e, map[string][]string{}
		tools[e] = ts
		e.set.ListAll = func(rel string) ([]Service, error) {
			return services(append(slices.Clone(e.lists[filepath.Base(rel)]), ts[filepath.Base(rel)]...)), nil
		}
	}
	img := 0
	newImage := func() string { img++; return fmt.Sprintf("sha256:%04d", img) }
	var log []string
	gone := map[string]bool{} // bookmarks removed by hand
	check := func(step string) {
		t.Helper()
		log = append(log, step)
		for _, e := range envs {
			for _, id := range e.releases() {
				es, names := e.set.releaseEntries(e.rel(id))
				for i, b := range names {
					if es[i].ID == "" || gone[b] {
						continue
					}
					if got, _ := d.ID(b); got != es[i].ID {
						t.Fatalf("after %v: %s's bookmark %s is %q, want %q\n%s", log, id, b, got, es[i].ID, out.String())
					}
				}
			}
		}
		for _, c := range d.containers {
			if !d.images[c.image] {
				t.Fatalf("after %v: a container's image %s is gone", log, c.image)
			}
		}
		// A tool runs by its name: while its release is current, the name is there.
		for _, e := range envs {
			for _, ref := range tools[e][e.current] {
				if _, ok := d.names[familiar(ref)]; !ok && e.current != "" {
					t.Fatalf("after %v: %s's current %s runs its tool by %s, which is gone\n%s", log, e.set.Name, e.current, ref, out.String())
				}
			}
		}
	}
	for step := 0; step < 40; step++ {
		e := envs[rng.Intn(2)]
		other := envs[0]
		if e == other {
			other = envs[1]
		}
		// app-a writes the shared name as Docker Hub's full one: the same
		// name to Docker.
		shared := "docker.io/library/mariadb:11"
		if e.set.Name == "app-b" {
			shared = "mariadb:11"
			switch rng.Intn(4) {
			case 0:
				shared = "mariadb:11.4"
			case 1: // the same image from a mirror: another repository
				shared = "mirror.example/mariadb:11"
			}
		}
		own := e.set.Name + "-app"
		switch op := rng.Intn(9); op {
		case 8: // a container outside Compose on the shared name's image
			if i, err := d.ID("mariadb:11"); err == nil {
				d.containers = append(d.containers, container{image: i, project: ""})
				check("outside container on " + i)
			}
		case 7: // taken down (devopsy down): no containers, current stays
			var cs []container
			for _, c := range d.containers {
				if c.project != e.set.Name {
					cs = append(cs, c)
				}
			}
			d.containers = cs
			check(e.set.Name + " down")
		case 0, 1: // a release: builds its app, pulls the shared name
			refs := []string{own, shared}
			if rng.Intn(4) == 0 { // a repository named twice: suffixed bookmarks
				refs = append(refs, "postgres:15", "postgres:16")
				d.pull("postgres:15", newImage())
				d.pull("postgres:16", newImage())
			}
			id := e.newRelease(refs...)
			d.pull(own, newImage())
			switch {
			case shared == "mariadb:11.4" || shared == "mirror.example/mariadb:11":
				if cur, err := d.ID("mariadb:11"); err == nil && rng.Intn(2) == 0 {
					d.pull(shared, cur) // the same image, another name
				} else {
					d.pull(shared, newImage())
				}
			case rng.Intn(2) == 0:
				d.pull(shared, newImage())
			default:
				if _, err := d.ID(shared); err != nil {
					d.pull(shared, newImage())
				}
			}
			if rng.Intn(2) == 0 { // a tool both environments pull, its tag moving on
				tools[e][id] = []string{"jq:1.8"}
				if _, err := d.ID("jq:1.8"); err != nil || rng.Intn(3) == 0 {
					d.pull("jq:1.8", newImage())
				}
			}
			e.set.Bookmark(e.rel(id))
			e.current = id
			e.run(d)
			if rng.Intn(4) == 0 { // a one-off left behind
				if i, err := d.ID(own); err == nil {
					d.containers = append(d.containers, container{image: i, project: e.set.Name})
				}
			}
			check(e.set.Name + " release " + id)
		case 2: // a release whose fetch fails halfway: undone
			id := e.newRelease(own, shared)
			d.pull(shared, newImage())
			if rng.Intn(2) == 0 { // its tool pulled before the fetch failed: bumped, then abandoned
				tools[e][id] = []string{"jq:1.8"}
				d.pull("jq:1.8", newImage())
			}
			before := usedNames(d, other)
			e.set.Undo(e.rel(id), false)
			if err := os.WriteFile(filepath.Join(e.rel(id), failedFile), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			assertKept(t, d, before, log, &out)
			check(e.set.Name + " failed fetch " + id)
		case 3: // a rollback to the release before current
			ids := e.releases()
			var target string
			for _, id := range ids {
				if id < e.current && !exists(filepath.Join(e.rel(id), failedFile)) {
					target = id
				}
			}
			if target == "" {
				continue
			}
			before := usedNames(d, other)
			pulled := map[string]string{}
			for n, i := range d.names {
				if !isBookmark(n) && !strings.HasSuffix(n, "-app:latest") {
					pulled[n] = i
				}
			}
			err := e.set.Restore(e.rel(target), e.rel(e.current), false)
			if errors.Is(err, ErrGone) {
				// Built again, sometimes listing another repository (a variable
				// changed since): its old bookmarks must not linger.
				if rng.Intn(2) == 0 {
					e.lists[target] = []string{own, "postgres:16"}
					if _, ok := d.upstream["postgres:16"]; !ok {
						d.publish("postgres:16", newImage())
					}
				}
				d.pull(own, newImage())
				err = e.set.Restore(e.rel(target), e.rel(e.current), true)
				for _, b := range bookmarks(readList(e.rel(target)), e.set.Name, target) {
					delete(gone, b)
				}
			} else if err == nil {
				// An own image exactly, run by its bookmark whatever the name holds.
				es := readList(e.rel(target))
				for i, b := range bookmarks(es, e.set.Name, target) {
					if es[i].Kind != KindOwn || es[i].Service == "" {
						continue
					}
					want, _ := d.ID(b)
					if got := fileImage(d, e.rel(target), es[i].Service, es[i].Ref); got != want {
						t.Fatalf("after %v: rolling back to %s runs %s on %s, want %s\n%s", log, target, es[i].Service, got, want, out.String())
					}
				}
			}
			if err != nil {
				t.Fatalf("after %v: rolling back to %s: %v\n%s", log, target, err, out.String())
			}
			assertKept(t, d, before, log, &out)
			// A pulled name never moves back: only a gone one is pulled again.
			for n, i := range pulled {
				if got, ok := d.names[n]; ok && got != i && !strings.Contains(n, "@") {
					t.Fatalf("after %v: rolling back to %s moved %s from %s to %s\n%s", log, target, n, i, got, out.String())
				}
			}
			e.current = target
			e.run(d)
			check(e.set.Name + " rollback " + target)
		case 4: // a release removed (pruned or by hand), never the current one
			for _, id := range e.releases() {
				if id != e.current {
					// Names whose image another release's bookmark holds, or a
					// container uses, stay.
					held := map[string]string{}
					for n, i := range d.names {
						for _, c := range d.containers {
							if c.image == i && !isBookmark(n) {
								held[n] = i
							}
						}
					}
					for n, i := range d.names {
						if isBookmark(n) {
							continue
						}
						tags, _ := d.tags(i)
						for _, tg := range tags {
							if isBookmark(tg) && !strings.HasSuffix(tg, "-"+id) && !strings.Contains(tg, "-"+id+"-") {
								held[n] = i
							}
						}
					}
					e.set.Remove(e.rel(id))
					for n, i := range held {
						if d.names[n] != i {
							t.Fatalf("after %v: removing %s took %s, which another release or a container holds\n%s", log, id, n, out.String())
						}
					}
					os.RemoveAll(e.rel(id))
					e.set.Prune()
					check(e.set.Name + " remove " + id)
					break
				}
			}
		case 6: // a kept release's bookmark removed by hand: its rollback fetches again
			for _, id := range e.releases() {
				if id == e.current {
					continue
				}
				bs := bookmarks(readList(e.rel(id)), e.set.Name, id)
				if len(bs) > 0 && e.set.Docker.Remove(bs[0]) == nil {
					gone[bs[0]] = true
					check(e.set.Name + " bookmark removed " + bs[0])
				}
				break
			}
		case 5: // one-offs cleaned up by hand
			var cs []container
			for _, c := range d.containers {
				if c.project != e.set.Name {
					cs = append(cs, c)
				}
			}
			d.containers = cs
			e.run(d)
			check(e.set.Name + " one-offs gone")
		}
	}
	// Everything goes: no image is left behind.
	d.containers = nil
	for _, e := range envs {
		for _, id := range e.releases() {
			e.set.Remove(e.rel(id))
			os.RemoveAll(e.rel(id))
		}
		e.set.Prune()
	}
	if len(d.images) > 0 {
		var left []string
		for id := range d.images {
			var ns []string
			for n, i := range d.names {
				if i == id {
					ns = append(ns, n)
				}
			}
			left = append(left, id+" "+strings.Join(ns, ","))
		}
		sort.Strings(left)
		t.Fatalf("after %v and removing everything, images are left: %v\n%s", log, left, out.String())
	}
}

// usedNames are the names whose image the other environment uses, with
// that image: its containers', or its current release's, even down.
func usedNames(d *fakeDocker, other *env) map[string]string {
	used := map[string]string{}
	if other.current != "" {
		for _, e := range readList(other.rel(other.current)) {
			if e.ID != "" && d.names[e.Ref] == e.ID {
				used[e.Ref] = e.ID
			}
		}
	}
	for n, id := range d.names {
		for _, c := range d.containers {
			if c.project == other.set.Name && c.image == id && !isBookmark(n) {
				used[n] = id
			}
		}
	}
	return used
}

func assertKept(t *testing.T, d *fakeDocker, before map[string]string, log []string, out *bytes.Buffer) {
	t.Helper()
	for n, id := range before {
		if got := d.names[n]; got != id {
			t.Fatalf("after %v: %s moved from %s to %s under another environment's container\n%s", log, n, id, got, out.String())
		}
	}
}

// A release going leaves every name of an image a container uses, so a
// project outside devopsy running mariadb:11.4 keeps it although the
// release ran the same image as mariadb:11: recorded, retried once the
// container is gone, by a Set of the project's record alone (--gc's), whose
// Retryable lists beforehand exactly what its Prune then removes.
func TestRemoveLeavesUsedImage(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	e := newEnv(t, d, "app-prod", filepath.Join(t.TempDir(), LeftFile), &out)
	d.pull("mariadb:11", "sha256:1")
	d.pull("mariadb:11.4", "sha256:1")
	id := e.newRelease("mariadb:11")
	e.set.Bookmark(e.rel(id))
	d.containers = []container{{image: "sha256:1"}}
	if err := e.set.Remove(e.rel(id)); err != nil {
		t.Fatal(err)
	}
	if d.names["mariadb:11"] != "sha256:1" || d.names["mariadb:11.4"] != "sha256:1" {
		t.Errorf("names of a used image went: %v\n%s", d.names, out.String())
	}
	if got := e.set.Retryable(); len(got) != 0 {
		t.Errorf("retryable while a container uses the image: %+v", got)
	}
	d.containers = nil
	project := &Set{Docker: d, Left: e.set.Left, Out: &out}
	var refs []string
	for _, r := range project.Retryable() {
		refs = append(refs, r.Ref)
		if r.Image != "sha256:1" || r.Name != "app-prod" || r.Release != id {
			t.Errorf("retryable %+v, want sha256:1 of app-prod's release %s", r, id)
		}
	}
	slices.Sort(refs)
	if !slices.Equal(refs, []string{"mariadb:11", "mariadb:11.4"}) {
		t.Errorf("retryable %v, want both names", refs)
	}
	project.Prune()
	if len(d.images) != 0 {
		t.Errorf("not retried once the container went: %v\n%s", d.names, out.String())
	}
	if got := project.Retryable(); len(got) != 0 {
		t.Errorf("retryable after the retry: %+v", got)
	}
}

// A bookmark Docker shows short (nginx for docker.io/library/nginx) is
// still the environment's own: its rollback restores an image compose
// never pulls (pull_policy: never) exactly.
func TestRestoreFamiliarNames(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	e := newRecEnv(t, d, "app-prod", ModeBuild, &out)
	web := Service{Name: "web", Ref: "docker.io/library/nginx:1.27", NeverPull: true}
	d.pull(web.Ref, "sha256:1")
	first := e.release(web)
	e.set.Record(e.rel(first), "")
	d.pull(web.Ref, "sha256:2")
	second := e.release(web)
	e.set.Record(e.rel(second), e.rel(first))
	if err := e.set.Restore(e.rel(first), e.rel(second), false); err != nil || fileImage(d, e.rel(first), "web", web.Ref) != "sha256:1" {
		t.Errorf("web runs %s after the rollback (%v), want sha256:1\n%s", fileImage(d, e.rel(first), "web", web.Ref), err, out.String())
	}
}

// A release fetched again whose repository count changed (a second
// postgres added) renames its bookmarks: the old one goes, and the name
// it still lists is not recorded as dropped.
func TestBookmarkRenamed(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	left := filepath.Join(t.TempDir(), LeftFile)
	e := newEnv(t, d, "app-prod", left, &out)
	d.pull("postgres:15", "sha256:1")
	d.pull("postgres:16", "sha256:2")
	id := e.newRelease("postgres:15")
	e.set.Bookmark(e.rel(id))
	e.lists[id] = []string{"postgres:15", "postgres:16"}
	e.set.Bookmark(e.rel(id))
	if _, err := d.ID("postgres:" + bookmarkPrefix("app-prod") + id); err == nil {
		t.Errorf("the old bookmark stays")
	}
	if exists(left) {
		t.Errorf("postgres:15, still listed, was recorded as dropped\n%s", out.String())
	}
}

// Docker failing midway stops a removal with an error, so the release
// stays for the next one, which finishes it.
func TestRemoveDockerFails(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	e := newEnv(t, d, "app-prod", filepath.Join(t.TempDir(), LeftFile), &out)
	d.pull("app:1", "sha256:1")
	id := e.newRelease("app:1")
	e.set.Bookmark(e.rel(id))
	d.fail = map[string]bool{"Inspect": true}
	if err := e.set.Remove(e.rel(id)); err == nil {
		t.Fatalf("no error with Docker failing\n%s", out.String())
	}
	if err := e.set.Remove(e.rel(id)); err != nil || len(d.images) != 0 {
		t.Errorf("the next removal did not finish it (%v): %v\n%s", err, d.names, out.String())
	}
}

// An image a release ran under a name in another repository than the
// release holding it (a mirror), or by digest, goes once nothing holds it,
// with nothing left in the record.
func TestRemoveOtherRepository(t *testing.T) {
	t.Parallel()
	for _, c := range [][2]any{{"bitnami/redis:7", false}, {"bitnami/redis:7", true}, {"mirror.example/bitnami/redis@sha256:abc", false}, {"mirror.example/bitnami/redis@sha256:abc", true}, {"bitnami/redis@sha256:abc", false}, {"bitnami/redis@sha256:abc", true}} {
		first, newestFirst := c[0].(string), c[1].(bool)
		d := newFake()
		var out bytes.Buffer
		e := newEnv(t, d, "app-prod", filepath.Join(t.TempDir(), LeftFile), &out)
		d.pull(first, "sha256:1")
		d.pull("mirror.example/bitnami/redis:7", "sha256:1")
		older := e.newRelease(first)
		e.set.Bookmark(e.rel(older))
		newer := e.newRelease("mirror.example/bitnami/redis:7")
		e.set.Bookmark(e.rel(newer))
		order := []string{older, newer}
		if newestFirst { // pruning's order
			order = []string{newer, older}
		}
		for _, id := range order {
			if err := e.set.Remove(e.rel(id)); err != nil {
				t.Fatal(err)
			}
			e.set.Prune()
		}
		if len(d.images) != 0 || len(readLeft(e.set.Left)) != 0 {
			t.Errorf("%s, newest first %v: left: %v, recorded %v\n%s", first, newestFirst, d.names, readLeft(e.set.Left), out.String())
		}
	}
}

// A removal of several releases says once what they kept and removed: a
// name kept for a later release that the later one removed shows only as
// removed, and a single release's removal names it.
func TestRemovalSaysOnce(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	left := filepath.Join(t.TempDir(), LeftFile)
	e := newEnv(t, d, "app-prod", left, &out)
	other := newEnv(t, d, "app-other", left, &out)
	d.pull("caddy:2", "sha256:1")
	d.pull("mariadb:11.8", "sha256:2")
	d.pull("redis:8", "sha256:3")
	var ids []string
	for range 3 {
		id := e.newRelease("caddy:2", "mariadb:11.8", "redis:8")
		e.set.Bookmark(e.rel(id))
		ids = append(ids, id)
	}
	held := other.newRelease("mariadb:11.8")
	other.set.Bookmark(other.rel(held))
	rm := e.set.Removal()
	for _, id := range ids {
		if err := rm.Remove(e.rel(id)); err != nil {
			t.Fatal(err)
		}
	}
	rm.Done()
	if want := "devopsy: kept mariadb:11.8: other releases use it\ndevopsy: removed caddy:2, redis:8: no other release used them\n"; out.String() != want {
		t.Errorf("said:\n%s\nwant:\n%s", out.String(), want)
	}
	if d.names["mariadb:11.8"] != "sha256:2" || d.names["caddy:2"] != "" {
		t.Errorf("names left: %v", d.names)
	}
	out.Reset()
	if err := other.set.Remove(other.rel(held)); err != nil {
		t.Fatal(err)
	}
	if want := "devopsy: removed mariadb:11.8: only " + held + " used it\n"; out.String() != want {
		t.Errorf("one release said:\n%s\nwant:\n%s", out.String(), want)
	}
}

// A release whose digest's image is gone gets it again before the
// switch, never from the run step's up after: pulled by its digest, and
// refused when the registry no longer has it.
func TestRestoreDigestGone(t *testing.T) {
	t.Parallel()
	for _, served := range []bool{true, false} {
		d := newFake()
		var out bytes.Buffer
		e := newRecEnv(t, d, "app-prod", ModeBuild, &out)
		web := Service{Name: "web", Ref: "nginx@sha256:abc"}
		d.pull(web.Ref, "sha256:1")
		first := e.release(web)
		e.set.Record(e.rel(first), "")
		second := e.release(web)
		e.set.Record(e.rel(second), e.rel(first))
		for n := range d.names {
			delete(d.names, n)
		}
		delete(d.images, "sha256:1")
		if !served {
			d.registry = map[string][]string{}
		}
		err := e.set.Restore(e.rel(first), e.rel(second), false)
		if served && (err != nil || d.names["nginx@sha256:abc"] != "sha256:1") {
			t.Errorf("not pulled again (%v): %v\n%s", err, d.names, out.String())
		}
		if !served && err == nil {
			t.Errorf("restored with its image gone from server and registry\n%s", out.String())
		}
	}
}

// A name rewritten the same to Docker (docker.io/library/nginx:1 and
// nginx:1) between two listings is not recorded as dropped.
func TestBookmarkRespelled(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	left := filepath.Join(t.TempDir(), LeftFile)
	e := newEnv(t, d, "app-prod", left, &out)
	d.pull("nginx:1", "sha256:1")
	id := e.newRelease("docker.io/library/nginx:1")
	e.set.Bookmark(e.rel(id))
	e.lists[id] = []string{"nginx:1"}
	e.set.Bookmark(e.rel(id))
	if exists(left) {
		t.Errorf("recorded as dropped\n%s", out.String())
	}
}

func TestIsBookmark(t *testing.T) {
	t.Parallel()
	for tag, want := range map[string]bool{
		"app:devopsy-app-prod-1":          true,
		"reg:5000/app:devopsy-app-prod-1": true,
		"devopsy-docs-prod-app":           false,
		"devopsy-docs-prod-app:latest":    false,
		"reg:5000/devopsy-x":              false,
	} {
		if isBookmark(tag) != want {
			t.Errorf("isBookmark(%q) = %v", tag, !want)
		}
	}
}

func TestDigestNames(t *testing.T) {
	t.Parallel()
	if got := familiar("docker.io/library/nginx:1.27@sha256:abc"); got != "nginx@sha256:abc" {
		t.Errorf("familiar: %q", got)
	}
	if got := digestRef("nginx:1.27@sha256:abc"); got != "nginx@sha256:abc" {
		t.Errorf("digestRef: %q", got)
	}
	if got := familiar("nginx"); got != "nginx:latest" {
		t.Errorf("familiar: %q", got)
	}
}

// Found by TestDataRandom (seed 252, 2026-10-24): a bookmark recorded as
// left (its release went while a container used its image) holds
// nothing, since no release counts on it. A later release of the
// project running that image again under a name in its repository took
// it for a holder and kept the name for it, and once the bookmark's
// retry removed it, the name outlived every release.
func TestRemoveAfterLeftBookmark(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	left := filepath.Join(t.TempDir(), LeftFile)
	stage, prod := newEnv(t, d, "app-stage", left, &out), newEnv(t, d, "app-prod", left, &out)
	d.pull("mirror.example/mariadb:11.8", "sha256:1")
	a := stage.newRelease("mirror.example/mariadb:11.8")
	stage.set.Bookmark(stage.rel(a))
	d.pull("mirror.example/mariadb:11.8", "sha256:2")
	d.containers = []container{{image: "sha256:1"}}
	if err := stage.set.Remove(stage.rel(a)); err != nil {
		t.Fatal(err)
	}
	if len(readLeft(left)) != 1 {
		t.Fatalf("the used image's bookmark is not recorded:\n%s", out.String())
	}
	d.pull("mirror.example/mariadb:11.8", "sha256:1") // pushed back
	b := prod.newRelease("mirror.example/mariadb:11.8")
	prod.set.Bookmark(prod.rel(b))
	d.containers = nil
	if err := prod.set.Remove(prod.rel(b)); err != nil {
		t.Fatal(err)
	}
	prod.set.Prune()
	if id, ok := d.names["mirror.example/mariadb:11.8"]; ok {
		t.Errorf("mirror.example/mariadb:11.8 (%s) outlived every release: %v\n%s", id, d.names, out.String())
	}
}

// fileImage is the image rel's ComposeFile runs svc on, by the reference it names (its
// release's bookmark, a hold), else ref, as compose resolves it: what an up there runs.
func fileImage(d *fakeDocker, rel, svc, ref string) string {
	imgs, _, _ := composeFacts(rel)
	if i := imgs[svc]; i != "" {
		ref = i
	}
	id, err := d.ID(ref)
	if err != nil {
		if i, ok := d.byDigest(ref); ok {
			return i
		}
	}
	return id
}

// A pin is a name nothing moves: a digest, which Docker takes only whole, or an id whole,
// since Docker takes a short one as a prefix of any image's id.
func TestPinned(t *testing.T) {
	t.Parallel()
	id := "sha256:" + strings.Repeat("ab", 32)
	for ref, want := range map[string]bool{
		"nginx:1@" + id: true, "nginx@" + id: true, id: true,
		"nginx:1": false, "sha256:abc": false, "sha256:" + strings.Repeat("AB", 32): false, "devopsy.internal/shop-prod/web": false,
	} {
		if Pinned(ref) != want {
			t.Errorf("%s: %v", ref, !want)
		}
	}
}

// A release a rollback or a restart brings back has its tools bookmarked again by what their
// names hold now, as its pulled entries are: a tool is never pinned and runs what its tag
// holds, so once the newer release that pulled the moved tag goes, the tag still names an
// image the restored release holds. Behind the door a restore reads no tool by its name (the
// door's inspect of a name claims it, which pulls): its tools keep the images recorded.
func TestRestoreBookmarksToolsAgain(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	e := newRecEnv(t, d, "app-prod", ModeImage, &out)
	jq := Service{Name: "jq", Ref: "ghcr.io/jqlang/jq:1.8"}
	e.set.ListAll = func(rel string) ([]Service, error) {
		return append(slices.Clone(e.svcs[filepath.Base(rel)]), jq), nil
	}
	d.pull(proxySvc.Ref, "sha256:c1")
	d.pull(jq.Ref, "sha256:j1")
	r1 := e.release(proxySvc)
	if err := e.set.Record(e.rel(r1), ""); err != nil {
		t.Fatal(err)
	}
	// The registry moves jq:1.8 on; the next release pulls and records it, then fails its
	// run, and the restart brings r1 back.
	d.pull(jq.Ref, "sha256:j2")
	r2 := e.release(proxySvc)
	if err := e.set.Record(e.rel(r2), e.rel(r1)); err != nil {
		t.Fatal(err)
	}
	if err := e.set.Restore(e.rel(r1), e.rel(r2), false); err != nil {
		t.Fatal(err)
	}
	if got := d.names[toolTag("app-prod", r1, jq.Ref)]; got != "sha256:j2" {
		t.Errorf("%s's tool bookmark holds %q, want what its tag holds now", r1, got)
	}
	if err := e.set.Remove(e.rel(r2)); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.names[familiar(jq.Ref)]; !ok {
		t.Errorf("%s is gone while the current release %s lists its tool jq: %v\n%s", jq.Ref, r1, d.names, out.String())
	}
	door := newRecEnv(t, d, "shop-prod", ModeImage, &out)
	door.set.Door = true
	door.set.ListAll = func(rel string) ([]Service, error) {
		return append(slices.Clone(door.svcs[filepath.Base(rel)]), jq), nil
	}
	d1 := door.release(proxySvc)
	if err := door.set.Record(door.rel(d1), ""); err != nil {
		t.Fatal(err)
	}
	d.pull(jq.Ref, "sha256:j3")
	d2 := door.release(proxySvc)
	door.set.Undo(door.rel(d2), false)
	if err := door.set.Restore(door.rel(d1), door.rel(d2), false); err != nil {
		t.Fatal(err)
	}
	if got := d.names[toolTag("shop-prod", d1, jq.Ref)]; got != "sha256:j2" {
		t.Errorf("behind the door, %s's tool bookmark holds %q after its restore, want the image its record read", d1, got)
	}
	if got, ok := d.names[toolTag("shop-prod", d2, jq.Ref)]; ok {
		t.Errorf("behind the door, an undo read its tool by its name: %s", got)
	}
}

// A removal keeps a name a tool runs by while another release's tool bookmark names its tag,
// whatever image that bookmark sits on, and the last one takes it wherever it is: a tool is
// never pinned, so its name is all a live release runs it by. A newer release of the same
// environment that pulled the moved tag (its fetch failed, undone, then removed), or another
// environment's that did (its --destroy), goes without taking it, reading the repository's
// tags once for every name of it; once the live release goes too, the name and its images go.
func TestRemoveKeepsANameAToolRunsBy(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	left := filepath.Join(t.TempDir(), LeftFile)
	jq := Service{Name: "jq", Ref: "ghcr.io/jqlang/jq:1.8"}
	a, b := newRecEnv(t, d, "app-a", ModeImage, &out), newRecEnv(t, d, "app-b", ModeImage, &out)
	for _, e := range []*recEnv{a, b} {
		e.set.Left = left
		e.set.ListAll = func(rel string) ([]Service, error) {
			return append(slices.Clone(e.svcs[filepath.Base(rel)]), jq), nil
		}
	}
	d.pull(proxySvc.Ref, "sha256:c1")
	d.pull(jq.Ref, "sha256:j1")
	ra := a.release(proxySvc)
	if err := a.set.Record(a.rel(ra), ""); err != nil {
		t.Fatal(err)
	}
	// The registry moves jq:1.8 on; app-a's next release pulls it, fails its fetch and is
	// undone, then removed, ra staying live with no restore.
	d.pull(jq.Ref, "sha256:j2")
	failed := a.release(proxySvc)
	a.set.Undo(a.rel(failed), false)
	if got := d.names[toolTag("app-a", failed, jq.Ref)]; got != "sha256:j2" {
		t.Fatalf("the failed release's tool bookmark holds %q", got)
	}
	d.names["ghcr.io/jqlang/jq:1.8.0"] = "sha256:j2"
	d.repoTagsRead = nil
	if err := a.set.Remove(a.rel(failed)); err != nil {
		t.Fatal(err)
	}
	if n := d.repoTagsRead["ghcr.io/jqlang/jq"]; n != 1 {
		t.Errorf("one removal read the tool's repository's tags %d times", n)
	}
	if _, ok := d.names[familiar(jq.Ref)]; !ok {
		t.Errorf("%s is gone after %s's removal, while the live %s runs its tool by it: %v\n%s", jq.Ref, failed, ra, d.names, out.String())
	}
	// Moved on again, app-b's release pulls it, then app-b goes.
	d.pull(jq.Ref, "sha256:j3")
	rb := b.release(proxySvc)
	if err := b.set.Record(b.rel(rb), ""); err != nil {
		t.Fatal(err)
	}
	if err := b.set.Remove(b.rel(rb)); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.names[familiar(jq.Ref)]; !ok {
		t.Errorf("%s is gone after app-b's removal, while app-a's live %s runs its tool by it: %v\n%s", jq.Ref, ra, d.names, out.String())
	}
	if err := a.set.Remove(a.rel(ra)); err != nil {
		t.Fatal(err)
	}
	a.set.Prune()
	if _, ok := d.names[familiar(jq.Ref)]; ok || d.images["sha256:j1"] || d.images["sha256:j2"] || d.images["sha256:j3"] {
		t.Errorf("a tool's name or images outlived every release that ran it: %v\n%s", d.names, out.String())
	}
}

// A name one of a release's files gives up while the other takes it is no name left behind
// (keepIn's others): a listed service moved onto a tool's tag (a --vars set, then a restart)
// takes the tool's name from its tools, and moved back gives it to them again, neither
// recorded as left for a pruning to retry.
func TestNameMovingBetweenListingAndToolsIsNoNameLeft(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	e := newRecEnv(t, d, "app-prod", ModeImage, &out)
	next := Service{Name: "proxy-next", Ref: "caddy:2.8"}
	e.set.ListAll = func(rel string) ([]Service, error) {
		return append(slices.Clone(e.svcs[filepath.Base(rel)]), next), nil
	}
	d.pull(proxySvc.Ref, "sha256:c1")
	d.pull(next.Ref, "sha256:c2")
	r1 := e.release(proxySvc)
	if err := e.set.Record(e.rel(r1), ""); err != nil {
		t.Fatal(err)
	}
	if got := readTools(e.rel(r1)); len(got) != 1 || got[0].ID != "sha256:c2" {
		t.Fatalf("tools: %+v", got)
	}
	e.set.Restart = true
	for _, ref := range []string{next.Ref, proxySvc.Ref} {
		e.svcs[r1] = []Service{{Name: proxySvc.Name, Ref: ref}}
		if err := e.set.Restore(e.rel(r1), "", false); err != nil {
			t.Fatal(err)
		}
		if l := readList(e.rel(r1)); len(l) != 1 || l[0].Ref != ref {
			t.Fatalf("the listing after a restart on %s: %+v", ref, l)
		}
		for _, l := range readLeft(e.set.Left) {
			if familiar(l.ref) == familiar(next.Ref) {
				t.Errorf("%s recorded as left (%s) after a restart on %s, while %s lists or bookmarks it\n%s", l.ref, l.why, ref, r1, out.String())
			}
		}
	}
}

// doorDocker is a fakeDocker as a project user's docker reaches it, through the door
// (internal/door's decideImage) on Docker's containerd store, both as checked on Docker 29.9
// with that store (2026-12-07):
//
//   - a read of a name of the project's own (a hold of its own, its build's) goes to Docker as
//     it is; one by an id answers only an image the project owns (claimed by its id, or under
//     a name of its own), any other is no image; any other name is read by the project's
//     record of its last claim of it, and claimed first when the record lacks it or its image
//     is gone: the registry's image loaded under its name by digest alone, held by the
//     project's claim hold, a plain name never written;
//   - a removal takes only a name of the project's own, any other left as it is and answered
//     as done;
//   - an image prune takes the project's claim holds, nothing else;
//   - a tag onto a hold of the project's own drops its claim holds of that image.
type doorDocker struct {
	*fakeDocker
	project string
	// claimed are the ids the project claimed (door.Policy.Images), last each name's last
	// claim (door.Policy.Names).
	claimed map[string]bool
	last    map[string]string
	// claims are the names claimed, in order: each a read of the registry and a load.
	claims []string
	// left are the names a removal was asked to take that the door left as they were.
	left []string
}

func newDoor(project string) *doorDocker { return behindDoor(newFake(), project) }

// behindDoor is d as project's user reaches it.
func behindDoor(d *fakeDocker, project string) *doorDocker {
	return &doorDocker{fakeDocker: d, project: project, claimed: map[string]bool{}, last: map[string]string{}}
}

// own says whether ref is a name only the project writes (door.Policy.OwnRef): a hold of its
// own, or its build's.
func (d *doorDocker) own(ref string) bool {
	if strings.Contains(ref, "@") {
		return false
	}
	if rest, ok := HoldOf(ref); ok {
		return strings.HasPrefix(rest, d.project+"-")
	}
	name, _, ok := IsDoorBuild(ref)
	return ok && strings.HasPrefix(name, d.project+"-")
}

// owned says whether the image id is the project's (door.Policy.OwnsImageOf).
func (d *doorDocker) owned(id string) bool {
	tags, err := d.tags(id)
	return err == nil && (d.claimed[id] || slices.ContainsFunc(tags, d.own))
}

// read is the image the door answers a read of ref with, claimed first when it must be.
func (d *doorDocker) read(ref string) (string, error) {
	switch {
	case d.own(ref):
		return d.fakeDocker.ID(ref)
	case strings.HasPrefix(ref, "sha256:"):
		if d.owned(ref) {
			return ref, nil
		}
		return "", ErrNoImage
	}
	by := ""
	if id, ok := d.last[familiar(ref)]; ok {
		if d.claimed[id] {
			by = ByDigest(ref, id)
		}
	} else if Pinned(ref) {
		by = ref
	}
	if by != "" {
		if img, err := d.fakeDocker.Inspect(by); err == nil && d.owned(img.ID) {
			return img.ID, nil
		}
	}
	return d.claim(ref)
}

// claim is the door's claim of ref: the registry's image for it, loaded under its name by
// digest and held by the project's claim hold.
func (d *doorDocker) claim(ref string) (string, error) {
	d.claims = append(d.claims, ref)
	id, ok := d.upstream[familiar(ref)]
	if digest := digestOf(ref); digest != "" {
		ok = false
		for i, ds := range d.registry {
			if slices.ContainsFunc(ds, func(x string) bool { return digestOf(x) == digest && repoKey(x) == repoKey(ref) }) {
				id, ok = i, true
			}
		}
	}
	if !ok {
		return "", fmt.Errorf("refused: %s: its registry gives this project's logins no such image", ref)
	}
	pinned := familiar(ByDigest(ref, id))
	d.images[id], d.claimed[id] = true, true
	d.names[pinned] = id
	d.digests[id] = appendNew(d.digests[id], pinned)
	d.names[familiar(ClaimHold(RepoOf(ref), d.project, id))] = id
	if familiar(digestRef(ref)) != pinned {
		d.last[familiar(ref)] = id
	}
	return id, nil
}

func (d *doorDocker) ID(ref string) (string, error) { return d.read(ref) }

func (d *doorDocker) Inspect(ref string) (Image, error) {
	id, err := d.read(ref)
	if err != nil {
		return Image{}, err
	}
	return d.fakeDocker.Inspect(id)
}

func (d *doorDocker) Tag(src, dst string) error {
	if !d.own(dst) {
		return fmt.Errorf("refused: docker tag %s %s: not a hold of this project's", src, dst)
	}
	id, err := d.read(src)
	if err != nil {
		return err
	}
	if err := d.fakeDocker.Tag(id, dst); err != nil {
		return err
	}
	if !OwnClaimHold(dst, d.project) {
		return d.dropClaimHolds(id)
	}
	return nil
}

func (d *doorDocker) Remove(ref string) error {
	if !d.own(ref) {
		d.left = append(d.left, ref)
		return nil
	}
	return d.fakeDocker.Remove(ref)
}

// Prune is the door's answer to an image prune: the project's claim holds go.
func (d *doorDocker) Prune() (string, error) { return "", d.dropClaimHolds("") }

// dropClaimHolds removes the project's claim holds, of the image id or of every image.
func (d *doorDocker) dropClaimHolds(id string) error {
	var holds []string
	for n, i := range d.names {
		if OwnClaimHold(n, d.project) && (id == "" || i == id) {
			holds = append(holds, n)
		}
	}
	slices.Sort(holds)
	for _, h := range holds {
		if err := d.fakeDocker.Remove(h); err != nil {
			return err
		}
	}
	return nil
}

// saidRemovedStays are the names out says were removed ("removed <names>: ..." of a removal,
// "removed <name>, left by ..." of a retry) that d still has.
func saidRemovedStays(d *doorDocker, out string) []string {
	var stays []string
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(line, "devopsy: removed ")
		if !ok {
			continue
		}
		var names []string
		if n, _, retry := strings.Cut(rest, ", left by release "); retry {
			names = []string{n}
		} else {
			list, _, _ := strings.Cut(rest, ": ")
			names = strings.Split(list, ", ")
		}
		for _, n := range names {
			if _, ok := d.names[familiar(n)]; ok {
				stays = append(stays, n)
			}
		}
	}
	return stays
}

// Behind the door a prune's retry claims nothing: it reads a line by the image it recorded,
// never by its name, which the door answers by claiming it when its image is gone, a pull, and
// a registry's name, the server's, goes from the record unread. A build's name of the
// project's stays while a container uses its image and goes once the image went; the retry
// says what it checks before it reads.
func TestDoorRetryClaimsNothing(t *testing.T) {
	t.Parallel()
	d := newDoor("shop")
	var out bytes.Buffer
	set := &Set{Docker: d, Name: "shop-prod", Left: filepath.Join(t.TempDir(), LeftFile), Out: &out, Door: true}
	// app@sha256:a1: the registry still has it, but its last bookmark went with its release.
	d.publish("app@sha256:a1", "sha256:a1")
	set.record("app@sha256:a1", "sha256:a1", "20261201000000", "another release holds its image")
	// mariadb@sha256:b1: shop-stage's release still bookmarks it.
	d.pull("mariadb@sha256:b1", "sha256:b1")
	d.names[familiar("mariadb:devopsy-shop-stage-20261201000000")] = "sha256:b1"
	set.record("mariadb@sha256:b1", "sha256:b1", "20261201000000", "another release holds its image")
	// The project's builds: prod's web still runs in a container, stage's went.
	web, gone := DoorBuild("shop-prod", "web")+":20261201000000", DoorBuild("shop-stage", "web")+":20261201000000"
	d.images["sha256:f1"], d.names[familiar(web)] = true, "sha256:f1"
	d.containers = append(d.containers, container{image: "sha256:f1", project: "shop-prod", service: "web"})
	set.record(web, "sha256:f1", "20261201000000", "a container of shop-prod uses its image")
	set.record(gone, "sha256:f2", "20261201000000", "a container of shop-stage uses its image")
	set.Prune()
	if len(d.claims) > 0 {
		t.Errorf("the retry claimed %v\n%s", d.claims, out.String())
	}
	// Said before its reads, so a slow one never reads as the release hanging.
	var kept []string
	for _, l := range readLeft(set.Left) {
		kept = append(kept, l.ref)
	}
	if !slices.Equal(kept, []string{web}) || len(d.left) > 0 {
		t.Errorf("the record keeps %v, want only %s, and the door was asked to remove %v\n%s", kept, web, d.left, out.String())
	}
}

// Behind the door a removal reads no tool by its plain name, as only a record does there: the
// door answers a read of a name whose last claim's image is gone by claiming it, a pull (the
// bookmark just untagged was that image's last name), and the name is not the project user's
// to remove; the tool's bookmark goes all the same.
func TestDoorRemovalReadsNoToolByName(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	e := newRecEnv(t, d, "shop-prod", ModeImage, &out)
	e.set.Door = true
	jq := Service{Name: "jq", Ref: "ghcr.io/jqlang/jq:1.8"}
	e.set.ListAll = func(rel string) ([]Service, error) {
		return append(slices.Clone(e.svcs[filepath.Base(rel)]), jq), nil
	}
	d.pull(proxySvc.Ref, "sha256:c1")
	d.pull(jq.Ref, "sha256:j1")
	r1 := e.release(proxySvc)
	if err := e.set.Record(e.rel(r1), ""); err != nil {
		t.Fatal(err)
	}
	if got := d.names[toolTag("shop-prod", r1, jq.Ref)]; got != "sha256:j1" {
		t.Fatalf("the tool's bookmark holds %q", got)
	}
	door := behindDoor(d, "shop")
	e.set.Docker = door
	if err := e.set.Remove(e.rel(r1)); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.names[toolTag("shop-prod", r1, jq.Ref)]; ok {
		t.Errorf("the tool's bookmark stays after its release's removal")
	}
	if len(door.claims) > 0 {
		t.Errorf("behind the door, a removal read a name the door claims (a pull): %v", door.claims)
	}
}

// A name a removal keeps for another release's tool tag is recorded (ToolKeeps), and a pruning
// removes it once no tool tag names it, whichever release had the tag: a project user's never
// takes a plain name (its removal of one does nothing), so without the record a deploy user's
// project sharing a tool with it leaves the name and its image for good. Here the project
// user's claim landed the tag's newer image, so no bookmark of its holds the one the name is on.
func TestToolKeptNameIsRetried(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	a := newRecEnv(t, d, "app-prod", ModeImage, &out)
	jq := Service{Name: "jq", Ref: "ghcr.io/jqlang/jq:1.8"}
	a.set.ListAll = func(rel string) ([]Service, error) {
		return append(slices.Clone(a.svcs[filepath.Base(rel)]), jq), nil
	}
	d.pull(proxySvc.Ref, "sha256:c1")
	d.pull(jq.Ref, "sha256:j1")
	ra := a.release(proxySvc)
	if err := a.set.Record(a.rel(ra), ""); err != nil {
		t.Fatal(err)
	}
	// A project user's release of the same tool: its claim loads the registry's image now
	// (j2) and writes no plain name, its record bookmarking it under its own tool tag.
	d.images["sha256:j2"] = true
	theirs := familiar(toolTag("shop-prod", "20261016000001", jq.Ref))
	d.names[theirs] = "sha256:j2"
	if err := a.set.Remove(a.rel(ra)); err != nil {
		t.Fatal(err)
	}
	// The project user's release goes: the door removes its hold, never the plain name.
	if err := d.Remove(theirs); err != nil {
		t.Fatal(err)
	}
	a.set.Prune()
	if id, ok := d.names[familiar(jq.Ref)]; ok {
		t.Errorf("%s (%s) outlived every release that ran it, recorded nowhere (%v): %v\n%s", jq.Ref, id, readLeft(a.set.Left), d.names, out.String())
	}
}

// A removal by digest never strips a name a tool keeps: a release that pinned the image a tool's
// tag holds by its digest goes while another release's tool runs by the tag, and leaves the
// digest, whose removal takes every name of the image in its repository on Docker's containerd
// store; the image goes with its last name.
func TestRemoveByDigestKeepsAToolsName(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	left := filepath.Join(t.TempDir(), LeftFile)
	jq := Service{Name: "jq", Ref: "ghcr.io/jqlang/jq:1.8"}
	a, b := newRecEnv(t, d, "app-prod", ModeImage, &out), newRecEnv(t, d, "shop-prod", ModeImage, &out)
	a.set.Left, b.set.Left = left, left
	b.set.ListAll = func(rel string) ([]Service, error) {
		return append(slices.Clone(b.svcs[filepath.Base(rel)]), jq), nil
	}
	d.pull(proxySvc.Ref, "sha256:c1")
	d.pull(jq.Ref, "sha256:j0")
	rb := b.release(proxySvc)
	if err := b.set.Record(b.rel(rb), ""); err != nil {
		t.Fatal(err)
	}
	// The tag moves on, and app-prod pins its image by digest.
	d.pull(jq.Ref, "sha256:j1")
	pinned := jq.Ref + "@sha256:j1"
	d.names[familiar(pinned)] = "sha256:j1"
	ra := a.release(Service{Name: "jq", Ref: pinned})
	if err := a.set.Record(a.rel(ra), ""); err != nil {
		t.Fatal(err)
	}
	if err := a.set.Remove(a.rel(ra)); err != nil {
		t.Fatal(err)
	}
	if got := d.names[familiar(jq.Ref)]; got != "sha256:j1" {
		t.Errorf("%s holds %q after a removal by digest, while %s's tool runs by it: %v\n%s", jq.Ref, got, rb, d.names, out.String())
	}
}

// An error docker gave in devopsy's own lines (a project user's docker the door, its code for
// the admin) is passed on as it was said, first, by every line the images say an error in
// (Set.say), a warning where the images go on, and named in that line as said above: folded in,
// a code's first line would no longer be the first.
func TestImagesPassTheDoorsLinesOn(t *testing.T) {
	t.Parallel()
	lines := "devopsy: error: W0014: the server's settings for project users cannot be read, so every project user is refused\ndevopsy: | report W0014 to the server's admin"
	warned := strings.Replace(lines, report.Head(report.ErrorLevel), report.Head(report.WarnLevel), 1)
	var out bytes.Buffer
	s := &Set{Docker: &fakeDocker{containersErr: &report.Said{Held: heldOf(lines)}}, Name: "shop-prod", Out: &out}
	if cs := s.containers(); cs != nil || out.String() != warned+"\ndevopsy: warning: could not list shop-prod's containers: as said above\n" {
		t.Errorf("containers %v, said:\n%s", cs, out.String())
	}
}

// heldOf is a Held of lines a devopsy proved, one each: what a held answer read them as.
func heldOf(lines string) *report.Held {
	h := &report.Held{}
	for _, l := range strings.Split(lines, "\n") {
		h.Proven(l)
	}
	return h
}

// A Set whose Out proves (errOut with the session's token, report.Prover) says every line of its
// own proven, a message with details and fixes (sayAll) as a one-line one (say): what the image
// rule says is the server's devopsy's.
func TestSetSaysProvenThroughAProver(t *testing.T) {
	t.Parallel()
	const token = "f0123456789abcde0123456789abcde0"
	var out bytes.Buffer
	s := &Set{Out: report.Proving(&out, token)}
	s.say(report.WarnLevel, "one line")
	s.sayAll(report.ErrorLevel, "a refusal", []string{"db: a detail"}, report.Fix("accept it:", "devopsy @prod --release --accept-image db"))
	var proven []string
	var plain bytes.Buffer
	r := report.NewProofReader(sinkOf{&plain, &proven}).Token(token)
	_, _ = r.Write(out.Bytes())
	r.Flush()
	if plain.Len() > 0 {
		t.Errorf("lines of the Set's own went out unproven:\n%s", plain.String())
	}
	if got := strings.Join(proven, "\n"); !strings.Contains(got, "devopsy: warning: one line") || !strings.Contains(got, "devopsy: error: a refusal") || !strings.Contains(got, "$ devopsy @prod --release --accept-image db") {
		t.Errorf("proven: %q", got)
	}
}

// sinkOf is a report.Sink keeping plain bytes in plain and proven lines in proven.
type sinkOf struct {
	plain  *bytes.Buffer
	proven *[]string
}

func (s sinkOf) Write(p []byte) (int, error) { return s.plain.Write(p) }
func (s sinkOf) Proven(line string)          { *s.proven = append(*s.proven, line) }
func (s sinkOf) Relayed(line string)         { *s.proven = append(*s.proven, line) }

// refusingPulls is a Docker whose pulls fail with err: a project user's docker the door,
// refusing in devopsy's own lines.
type refusingPulls struct {
	*fakeDocker
	err error
}

func (d refusingPulls) Pull(string) error { return d.err }

// An error docker gave in devopsy's own lines (report.Said: a project user's docker the door, its
// code for the admin) is never folded into a line of the images' own, every line saying an
// error in its words (Set.words, Set.say): a name docker refused to remove (leftAdd), a held
// image gone whose pull by digest is refused (holdOn's detail, a warning under the hold's own
// error); --status' line of a listing the door refused holds its first line alone
// (report.OneLine).
func TestImagesNeverFoldTheDoorsLines(t *testing.T) {
	t.Parallel()
	lines := "devopsy: error: W0014: the server's settings for project users cannot be read, so every project user is refused\ndevopsy: | report W0014 to the server's admin"
	warned := strings.Replace(lines, report.Head(report.ErrorLevel), report.Head(report.WarnLevel), 1)
	// folded says whether a line of text holds devopsy's prefix past its start: one of
	// devopsy's lines inside another.
	folded := func(text string) bool {
		for _, l := range strings.Split(text, "\n") {
			if strings.Contains(strings.TrimPrefix(l, report.Prefix), report.Prefix) {
				return true
			}
		}
		return false
	}

	var out bytes.Buffer
	s := &Set{Docker: newFake(), Name: "shop-prod", Out: &out, Left: filepath.Join(t.TempDir(), "left")}
	s.leftAdd("mariadb:11", "sha256:1", "1", &report.Said{Held: heldOf(lines)})
	if !strings.HasPrefix(out.String(), warned+"\n") || folded(out.String()) {
		t.Errorf("a name docker refused to remove, said:\n%s", out.String())
	}

	out.Reset()
	s = &Set{Docker: refusingPulls{newFake(), &report.Said{Held: heldOf(lines)}}, Name: "shop-prod", Out: &out}
	if _, _, err := s.holdOn(entry{Service: "db", Ref: "mariadb:11"}, hold{}, entry{Service: "db", Kind: KindPulled, Digest: "mariadb@sha256:abc"}, "", nil); err == nil {
		t.Fatalf("a held image gone whose pull is refused was held, said:\n%s", out.String())
	}
	if !strings.HasPrefix(out.String(), warned+"\n") || folded(out.String()) {
		t.Errorf("a held image gone whose pull is refused, said:\n%s", out.String())
	}

	for _, l := range StatusLines(&fakeDocker{containersErr: &report.Said{Held: heldOf(lines)}}, "shop-prod", t.TempDir()) {
		if strings.Contains(l.Text, report.Prefix) {
			t.Errorf("--status' line of a listing the door refused holds the door's lines: %q", l.Text)
		}
	}
}

// A docker that fails is read by proof: only the door's client gets a token, and only the lines
// it proved come back as devopsy's (report.Said); Docker's own words, or a line that only starts
// as devopsy's, stay words in an error, and Docker never sees a token. A docker that is Docker
// itself takes no token from what it says either: an announcement of one of its own, then a frame
// of it, stays words, never a line its caller passes on as devopsy's (report.Holding with prove
// unset). The door's client's proven line among other words (sudo's warning) is said as a line of
// its own, its code first, the other words shown too, as a quiet ask's refusal (heldRefusal) and a
// failed compose config's (composeSaid) keep it.
func TestDockerAnswerTakesTheDoorsLinesByProof(t *testing.T) {
	t.Parallel()
	docker := filepath.Join(t.TempDir(), "docker")
	if err := testfile.Write(docker, []byte(`#!/bin/sh
if [ -n "${`+report.ProofEnv+`:-}" ]; then
  printf '\036%s:%s\037%s\n' "$`+report.ProofEnv+`" "devopsy: error: W0014: refused" "$`+report.ProofEnv+`" >&2
else
  echo "devopsy: error: forged" >&2
fi
exit 1
`), 0o755); err != nil {
		t.Fatal(err)
	}
	var said *report.Said
	_, err := dockerAnswer(exec.Command(docker), true)
	if !errors.As(err, &said) || said.Error() != "devopsy: error: W0014: refused" {
		t.Errorf("the door's client's proven line: %#v", err)
	}
	_, err = dockerAnswer(exec.Command(docker), false)
	if errors.As(err, &said) || err == nil || err.Error() != "devopsy: error: forged" {
		t.Errorf("Docker's words: %#v", err)
	}

	const forged = "0123456789abcdef0123456789abcdef"
	if err := testfile.Write(docker, []byte(`#!/bin/sh
printf '`+report.ProofAnnounce+`%s\n' "`+forged+`" >&2
printf '\036%s:%s\037%s\n' "`+forged+`" "devopsy: error: forged" "`+forged+`" >&2
exit 1
`), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := dockerAnswer(exec.Command(docker), false); errors.As(err, &said) {
		t.Errorf("Docker's own announcement and frame came back as devopsy's own lines: %q", said.Error())
	}

	const warning = "sudo: unable to resolve host vm1: Name or service not known"
	code := report.Line(report.ErrorLevel, "E0001 the door refused it")
	if err := testfile.Write(docker, []byte(`#!/bin/sh
echo '`+warning+`' >&2
printf '\036%s:%s\037%s\n' "$`+report.ProofEnv+`" '`+code+`' "$`+report.ProofEnv+`" >&2
exit 1
`), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = dockerAnswer(exec.Command(docker), true)
	if err == nil {
		t.Fatal("the refusal among sudo's warning came back as an answer")
	}
	var out bytes.Buffer
	report.New(&out, false, 0).Fail(err)
	if !slices.Contains(strings.Split(out.String(), "\n"), code) || !strings.Contains(out.String(), warning) {
		t.Errorf("the door's proven line is not a line of its own, or sudo's warning is gone:\n%s", out.String())
	}
}

// A docker that answers passes on what it said on its stderr as it said it (report.Logger.Settle):
// the door's client's warning as devopsy's own line, Docker's words as they came, none dropped;
// with nothing said, nothing. So does one that answers "No such image" (ErrNoImage, an answer its
// caller acts on): sudo's warning and the door's client's proven warning pass on, Docker's own
// words, the answer, go no further. Only Docker's words answer so: a line the door's client proved
// is devopsy's failure.
//
// Not parallel: it sets report's default logger.
func TestDockerAnswerPassesItsWordsOn(t *testing.T) {
	old := report.Default()
	defer report.SetDefault(old)
	var said bytes.Buffer
	report.SetDefault(report.New(&said, false, 0))
	docker := filepath.Join(t.TempDir(), "docker")
	if err := testfile.Write(docker, []byte(`#!/bin/sh
echo "WARNING: the classic image store"  >&2
[ -z "${`+report.ProofEnv+`:-}" ] || printf '\036%s:%s\037%s\n' "$`+report.ProofEnv+`" "devopsy: warning: W0001: deprecated" "$`+report.ProofEnv+`" >&2
echo answer
`), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := dockerAnswer(exec.Command(docker), true); err != nil || out != "answer\n" || said.String() != "WARNING: the classic image store\ndevopsy: warning: W0001: deprecated\n" {
		t.Errorf("an answer (%v) %q, said:\n%s", err, out, said.String())
	}
	said.Reset()
	if out, err := dockerAnswer(exec.Command("sh", "-c", "echo answer"), false); err != nil || out != "answer\n" || said.Len() != 0 {
		t.Errorf("an answer with nothing said (%v) %q, said:\n%s", err, out, said.String())
	}

	said.Reset()
	if err := testfile.Write(docker, []byte(`#!/bin/sh
echo "sudo: unable to resolve host vm1" >&2
[ -z "${`+report.ProofEnv+`:-}" ] || printf '\036%s:%s\037%s\n' "$`+report.ProofEnv+`" "devopsy: warning: W0001: deprecated" "$`+report.ProofEnv+`" >&2
echo "Error: No such image: app:1" >&2
exit 1
`), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := dockerAnswer(exec.Command(docker), true); !errors.Is(err, ErrNoImage) {
		t.Fatalf("an image Docker has not: %v", err)
	}
	for _, line := range []string{"sudo: unable to resolve host vm1\n", "devopsy: warning: W0001: deprecated\n"} {
		if !strings.Contains(said.String(), line) {
			t.Errorf("dropped %q beside No such image, said:\n%s", line, said.String())
		}
	}
	if strings.Contains(said.String(), "No such image") {
		t.Errorf("Docker's answer said on:\n%s", said.String())
	}
	if err := testfile.Write(docker, []byte(`#!/bin/sh
printf '\036%s:%s\037%s\n' "$`+report.ProofEnv+`" "devopsy: error: No such image: app:1" "$`+report.ProofEnv+`" >&2
exit 1
`), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := dockerAnswer(exec.Command(docker), true); errors.Is(err, ErrNoImage) || !strings.Contains(report.OneLine(err), "No such image") {
		t.Errorf("a line the door's client proved answered as Docker's: %v", err)
	}
}

// A listing that succeeds passes on all it said in order: compose's bytes as they came, a line of
// them that starts as devopsy's included, and devopsy's own lines, the ones its token proved, as
// devopsy's (proven with the session's token); a relayed line it held is none of its own.
func TestListingPassesItsLinesOn(t *testing.T) {
	t.Parallel()
	const token = "f0123456789abcde0123456789abcde0"
	h := &report.Held{}
	r := report.NewProofReader(h).Token(token)
	_, _ = r.Write([]byte("WARN[0000] obsolete version\ndevopsy: error: forged\n"))
	for _, f := range report.Frames(token, "devopsy: warning: x is deprecated", false) {
		_, _ = r.Write(f)
	}
	// A line another server's devopsy proved, passed on to this one, is none of its own.
	for _, f := range report.Frames(token, "@vm2: devopsy: relayed", true) {
		_, _ = r.Write(f)
	}
	_, _ = r.Write([]byte("WARN[0000] last\n"))
	r.Flush()
	if own, _ := h.Lines(); strings.Join(own, "|") != "devopsy: warning: x is deprecated" {
		t.Errorf("own lines held: %q", own)
	}
	var said bytes.Buffer
	h.PassOn(report.Proving(&said, token))
	var proven []string
	plain := &bytes.Buffer{}
	rr := report.NewProofReader(sinkOf{plain, &proven}).Token(token)
	_, _ = rr.Write(said.Bytes())
	rr.Flush()
	if plain.String() != "WARN[0000] obsolete version\ndevopsy: error: forged\n@vm2: devopsy: relayed\nWARN[0000] last\n" || strings.Join(proven, "|") != "devopsy: warning: x is deprecated" {
		t.Errorf("passed on %q, proven %q", plain.String(), proven)
	}
}

// A failed compose config keeps compose's words inside devopsy's error, never a raw line apart
// from what it fails; devopsy's own lines, the ones its token proved, go on as devopsy's, and a
// line of compose's that starts like one stays compose's.
func TestComposeSaidKeepsComposeInside(t *testing.T) {
	t.Parallel()
	const token = "f0123456789abcde0123456789abcde0"
	heldOf := func(own, other string) *report.Held {
		h := &report.Held{}
		r := report.NewProofReader(h).Token(token)
		if own != "" {
			for _, f := range report.Frames(token, own, false) {
				_, _ = r.Write(f)
			}
		}
		_, _ = r.Write([]byte(other))
		r.Flush()
		return h
	}
	var said bytes.Buffer
	err := composeSaid(heldOf("devopsy: warning: x is deprecated", "error while interpolating services.db.image: required variable DB is missing a value\n"), errors.New("exit status 1"), report.Proving(&said, token))
	var proven []string
	r := report.NewProofReader(sinkOf{&bytes.Buffer{}, &proven}).Token(token)
	_, _ = r.Write(said.Bytes())
	r.Flush()
	if err == nil || err.Error() != "compose config: error while interpolating services.db.image: required variable DB is missing a value" || strings.Join(proven, "|") != "devopsy: warning: x is deprecated" {
		t.Errorf("%v, said %q", err, said.String())
	}
	var s *report.Said
	if err := composeSaid(heldOf("devopsy: error: compose needs DB, which is not set", ""), errors.New("exit status 1"), report.Proving(&said, token)); !errors.As(err, &s) {
		t.Errorf("devopsy's own lines alone: %v", err)
	}
	if err := composeSaid(heldOf("", "devopsy: error: forged\n"), errors.New("exit status 1"), report.Proving(&said, token)); errors.As(err, &s) || err == nil || err.Error() != "compose config: devopsy: error: forged" {
		t.Errorf("a line of compose's that starts as devopsy's: %v", err)
	}
	if err := composeSaid(heldOf("", ""), errors.New("exit status 1"), report.Proving(&said, token)); err == nil || err.Error() != "compose config: exit status 1" {
		t.Errorf("nothing said: %v", err)
	}
}

// doorEnv is an environment of a door project's, its releases fetched as a project user's are:
// each image claimed whatever the project has (the door's pull verb), then bookmarked.
type doorEnv struct {
	*env
	d *doorDocker
}

func newDoorEnv(t *testing.T, d *doorDocker, name, left string, out *bytes.Buffer) *doorEnv {
	e := &doorEnv{env: newEnv(t, d.fakeDocker, name, left, out), d: d}
	e.set.Docker, e.set.Door = d, true
	return e
}

// release fetches and records a new release of refs, and makes it current.
func (e *doorEnv) release(t *testing.T, refs ...string) string {
	t.Helper()
	id := e.newRelease(refs...)
	for _, ref := range refs {
		if _, err := e.d.claim(ref); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.set.Record(e.rel(id), ""); err != nil {
		t.Fatal(err)
	}
	e.current = id
	return id
}

// run gives the environment's containers the images its current release lists.
func (e *doorEnv) run() {
	cs := slices.DeleteFunc(slices.Clone(e.d.containers), func(c container) bool { return c.project == e.set.Name })
	for _, listed := range readList(e.rel(e.current)) {
		if listed.ID != "" {
			cs = append(cs, container{image: listed.ID, project: e.set.Name, service: listed.Service})
		}
	}
	e.d.containers = cs
}

// prune removes the release id and prunes, as a release's pruning does (img remove-releases,
// img prune), and gives the names it claimed meanwhile.
func (e *doorEnv) prune(t *testing.T, id string) []string {
	t.Helper()
	before := len(e.d.claims)
	if err := e.set.Remove(e.rel(id)); err != nil {
		t.Fatal(err)
	}
	e.set.Prune()
	return slices.Clone(e.d.claims[before:])
}

// Two environments of a door project that share a pulled image: each release's pruning claims
// nothing, whatever the other still holds, and the name a removal recorded while the other
// held the image goes from the record once the image went with its last bookmark, never put
// back by a claim. Through the door and Docker's containerd store as doorDocker has them: the
// removal of the last bookmark takes the image with its name by digest, and a read of that
// name then would be a claim, whose hold the pruning's image prune drops with the image.
func TestDoorPruningOfASharedImageClaimsNothing(t *testing.T) {
	t.Parallel()
	d := newDoor("shop")
	var out bytes.Buffer
	left := filepath.Join(t.TempDir(), LeftFile)
	prod, stage := newDoorEnv(t, d, "shop-prod", left, &out), newDoorEnv(t, d, "shop-stage", left, &out)
	d.publish("mariadb:11", "sha256:b1")
	p1 := prod.release(t, "mariadb:11")
	s1 := stage.release(t, "mariadb:11")
	// The tag moves on: prod's next release runs the new image, stage still the old one.
	d.publish("mariadb:11", "sha256:b2")
	prod.release(t, "mariadb:11")
	if claimed := prod.prune(t, p1); len(claimed) > 0 {
		t.Errorf("prod's pruning claimed %v\n%s", claimed, out.String())
	}
	if !d.images["sha256:b1"] {
		t.Fatalf("stage's image went with prod's release: %v\n%s", d.names, out.String())
	}
	// Stage follows: its old release's bookmark was the old image's last, and Docker deletes
	// the image with it.
	stage.release(t, "mariadb:11")
	for range 2 {
		if claimed := stage.prune(t, s1); len(claimed) > 0 {
			t.Errorf("stage's pruning claimed %v\n%s", claimed, out.String())
		}
	}
	if d.images["sha256:b1"] {
		t.Errorf("the old image is back, or never went: %v\n%s", d.names, out.String())
	}
	for _, l := range readLeft(left) {
		if l.id == "sha256:b1" {
			t.Errorf("the record still holds %s of the image that went\n%s", l.ref, out.String())
		}
	}
}

// Three environments of a door project that share registry tags release, run, are pulled by
// hand (a claim no bookmark follows) and prune their older releases at random while the
// registry moves the tags on, through the door and Docker's containerd store as doorDocker has
// them. At every step no pruning claims a name (a pull), and no current release loses an image
// it lists; once every release and container is gone, no image and no line of the record is
// left.
func TestDoorRandomHistory(t *testing.T) {
	t.Parallel()
	for seed := int64(1); seed <= 100; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { doorRandomHistory(t, seed) })
	}
}

func doorRandomHistory(t *testing.T, seed int64) {
	rng := rand.New(rand.NewSource(seed))
	d := newDoor("shop")
	var out bytes.Buffer
	left := filepath.Join(t.TempDir(), LeftFile)
	envs := []*doorEnv{newDoorEnv(t, d, "shop-prod", left, &out), newDoorEnv(t, d, "shop-stage", left, &out), newDoorEnv(t, d, "shop-dev", left, &out)}
	tags := []string{"mariadb:11", "redis:8", "registry.example.com/shop/app:1"}
	img := 0
	publish := func(tag string) {
		img++
		d.publish(tag, fmt.Sprintf("sha256:a%04x", img))
	}
	for _, tag := range tags {
		publish(tag)
	}
	var log []string
	fail := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%s\nsteps: %s\nnames: %v\nrecord: %v\n%s", fmt.Sprintf(format, args...), strings.Join(log, "; "), d.names, readLeft(left), out.String())
	}
	kept := map[*doorEnv][]string{}
	// prune removes e's releases but its current one, then prunes, as a release's pruning.
	prune := func(e *doorEnv) {
		before := len(d.claims)
		var stay []string
		for _, id := range kept[e] {
			if id == e.current {
				stay = append(stay, id)
			} else if err := e.set.Remove(e.rel(id)); err != nil {
				fail("removing %s of %s: %v", id, e.set.Name, err)
			}
		}
		kept[e] = stay
		e.set.Prune()
		if claimed := d.claims[before:]; len(claimed) > 0 {
			fail("the pruning of %s claimed %v", e.set.Name, claimed)
		}
	}
	for range 40 {
		e := envs[rng.Intn(len(envs))]
		switch rng.Intn(6) {
		case 0:
			tag := tags[rng.Intn(len(tags))]
			publish(tag)
			log = append(log, "the registry moves "+tag)
		case 1, 2:
			refs := tags[:1]
			if picked := slices.DeleteFunc(slices.Clone(tags), func(string) bool { return rng.Intn(3) == 0 }); len(picked) > 0 {
				refs = picked
			}
			kept[e] = append(kept[e], e.release(t, refs...))
			log = append(log, e.set.Name+" releases "+strings.Join(refs, " "))
		case 3:
			log = append(log, e.set.Name+" prunes")
			prune(e)
		case 4:
			tag := tags[rng.Intn(len(tags))]
			if _, err := d.claim(tag); err != nil {
				fail("claiming %s: %v", tag, err)
			}
			log = append(log, "a pull of "+tag+" by hand")
		case 5:
			if e.current != "" {
				e.run()
				log = append(log, e.set.Name+" runs its current release")
			}
		}
		for _, e := range envs {
			if e.current == "" {
				continue
			}
			for _, listed := range readList(e.rel(e.current)) {
				if listed.ID != "" && !d.images[listed.ID] {
					fail("%s's current release %s lost %s (%s)", e.set.Name, e.current, listed.Ref, listed.ID)
				}
			}
		}
	}
	log = append(log, "everything goes")
	d.containers = nil
	for _, e := range envs {
		e.current = ""
		prune(e)
	}
	prune(envs[0])
	if len(d.images) > 0 || len(readLeft(left)) > 0 {
		fail("once every release went, the images %v are left", d.images)
	}
}

// A retry keeps a line whose image Docker could not read (anything but a missing image: the
// daemon not answering, a door's refusal for now) and takes nothing by it; the next one reads
// it again.
func TestRetryKeepsALineDockerCannotRead(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	set := &Set{Docker: d, Name: "app-prod", Left: filepath.Join(t.TempDir(), LeftFile), Out: &out}
	d.pull("app:1", "sha256:a1")
	set.record("app:1", "sha256:a1", "20261201000000", "a container of app-prod uses its image")
	d.fail = map[string]bool{"Inspect": true}
	set.Retry()
	if kept := readLeft(set.Left); len(kept) != 1 || d.names[familiar("app:1")] != "sha256:a1" {
		t.Fatalf("with Docker failing, the record keeps %v and app:1 is on %q\n%s", kept, d.names[familiar("app:1")], out.String())
	}
	set.Retry()
	if kept := readLeft(set.Left); len(kept) != 0 || d.images["sha256:a1"] {
		t.Errorf("once Docker answers, the record keeps %v and the image is there: %v\n%s", kept, d.images["sha256:a1"], out.String())
	}
}

// A line that names no image, which no writer of the record leaves, goes, its name never read
// in its place nor removed, and behind the door never claimed.
func TestRetryDropsALineWithoutItsImage(t *testing.T) {
	t.Parallel()
	for _, door := range []bool{false, true} {
		d := newFake()
		var dk Docker = d
		var dd *doorDocker
		if door {
			dd = behindDoor(d, "app")
			dk = dd
		}
		var out bytes.Buffer
		set := &Set{Docker: dk, Name: "app-prod", Door: door, Left: filepath.Join(t.TempDir(), LeftFile), Out: &out}
		d.pull("app:1", "sha256:a1")
		set.record("app:1", "", "20261201000000", "in use")
		set.Retry()
		if kept := readLeft(set.Left); len(kept) != 0 || d.names[familiar("app:1")] != "sha256:a1" {
			t.Errorf("door %v: the record keeps %v, and app:1 is on %q\n%s", door, kept, d.names[familiar("app:1")], out.String())
		}
		if door && len(dd.claims) != 0 {
			t.Errorf("behind the door, the retry claimed %v", dd.claims)
		}
	}
}

// Behind the door a removal and a retry take only the names the project writes (takes): a
// registry's name on the image, by digest or a tag the deploy user's own pull left there, is
// the server's, which the door leaves as it is and answers as removed. It is never asked
// removed, recorded or said removed, whether nothing else holds the image or only the
// project's own claim hold does.
func TestDoorTakesOnlyItsOwnNames(t *testing.T) {
	t.Parallel()
	for name, hold := range map[string]string{"the server's tag": "redis:7", "its own claim hold": ClaimHold("redis", "shop", "sha256:e1")} {
		t.Run("removal, "+name, func(t *testing.T) {
			t.Parallel()
			d := newDoor("shop")
			var out bytes.Buffer
			prod := newDoorEnv(t, d, "shop-prod", filepath.Join(t.TempDir(), LeftFile), &out)
			d.publish("redis:7", "sha256:e1")
			id := prod.release(t, "redis:7")
			d.names[familiar(hold)] = "sha256:e1"
			if err := prod.set.Remove(prod.rel(id)); err != nil {
				t.Fatal(err)
			}
			if stays := saidRemovedStays(d, out.String()); len(stays) > 0 || len(d.left) > 0 || len(readLeft(prod.set.Left)) > 0 {
				t.Errorf("said removed %v, still there; asked the door to remove %v; recorded %v\n%s", stays, d.left, readLeft(prod.set.Left), out.String())
			}
		})
	}
	t.Run("retry", func(t *testing.T) {
		t.Parallel()
		d := newDoor("shop")
		var out bytes.Buffer
		prod := newDoorEnv(t, d, "shop-prod", filepath.Join(t.TempDir(), LeftFile), &out)
		d.pull("redis:7", "sha256:e1")
		d.names[familiar("redis@sha256:e1")] = "sha256:e1"
		prod.set.record("redis@sha256:e1", "sha256:e1", "20261201000000", "another release holds its image")
		prod.set.Prune()
		if stays := saidRemovedStays(d, out.String()); len(stays) > 0 || len(d.left) > 0 || len(readLeft(prod.set.Left)) > 0 {
			t.Errorf("said removed %v, still there; asked the door to remove %v; kept %v\n%s", stays, d.left, readLeft(prod.set.Left), out.String())
		}
	})
}

// Behind the door a listing written again that drops an image (keepIn: a restart's after a
// variable moved a service to another image) reads what it gives up by the id its old listing
// recorded, never by its name: the old bookmark it untags first was that image's last name
// there, and the door claims a name whose last claim's image is gone, a pull of an image no
// service runs any more.
func TestDoorRelistingClaimsNothing(t *testing.T) {
	t.Parallel()
	d := newDoor("shop")
	var out bytes.Buffer
	prod := newDoorEnv(t, d, "shop-prod", filepath.Join(t.TempDir(), LeftFile), &out)
	d.publish("redis:7", "sha256:e1")
	d.publish("valkey:8", "sha256:f1")
	id := prod.release(t, "redis:7")
	// Written again: the fetch claims what the listing now names, then the record lists it.
	prod.lists[id] = []string{"valkey:8"}
	if _, err := d.claim("valkey:8"); err != nil {
		t.Fatal(err)
	}
	fetched := len(d.claims)
	if err := prod.set.Record(prod.rel(id), ""); err != nil {
		t.Fatal(err)
	}
	if claimed := d.claims[fetched:]; len(claimed) > 0 {
		t.Errorf("the listing read a name the door claims: %v\n%s", claimed, out.String())
	}
	if _, there := d.names[familiar("redis:"+bookmarkPrefix("shop-prod")+id)]; there {
		t.Errorf("the listing kept the bookmark of the image it dropped: %v\n%s", d.names, out.String())
	}
}

// mixedServer is a server with a project of the deploy user's, app, and a door project,
// shop, on one Docker: app's environment reaches it as it is, shop's through the door
// (doorDocker), each project with a record of its own.
func mixedServer(t *testing.T, out *bytes.Buffer) (*doorDocker, *env, *doorEnv) {
	d := newDoor("shop")
	app := newEnv(t, d.fakeDocker, "app-prod", filepath.Join(t.TempDir(), LeftFile), out)
	shop := newDoorEnv(t, d, "shop-prod", filepath.Join(t.TempDir(), LeftFile), out)
	return d, app, shop
}

// pulled is a release of app's that pulled ref, bookmarked.
func pulled(t *testing.T, d *doorDocker, app *env, ref string) string {
	t.Helper()
	if err := d.fakeDocker.Pull(ref); err != nil {
		t.Fatal(err)
	}
	id := app.newRelease(ref)
	app.set.Bookmark(app.rel(id))
	return id
}

// A deploy user's names on an image a door project also holds go once nothing holds it,
// whichever goes first: a holder behind the door takes no registry's name, a release's bookmark
// (takes) or a claim hold (dropClaimHolds), so the deploy user's removal records every name it
// leaves to a holder, and a later pruning or --gc's retry takes them.
func TestDeployNamesGoPastADoorHolder(t *testing.T) {
	t.Parallel()
	gone := func(t *testing.T, d *doorDocker, app *env, out *bytes.Buffer) {
		t.Helper()
		// Every later pruning of the deploy user's project, and --gc's retry of its record.
		app.set.Prune()
		(&Set{Docker: d.fakeDocker, Left: app.set.Left, Out: out}).Retry()
		if d.images["sha256:b1"] {
			t.Errorf("once every release and hold went, the image is left under %v, the deploy user's record holding %v\n%s", d.names, readLeft(app.set.Left), out.String())
		}
	}
	t.Run("a door release's bookmark", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		d, app, shop := mixedServer(t, &out)
		d.publish("mariadb:11", "sha256:b1")
		a1 := pulled(t, d, app, "mariadb:11")
		s1 := shop.release(t, "mariadb:11")
		if err := app.set.Remove(app.rel(a1)); err != nil {
			t.Fatal(err)
		}
		app.set.Prune()
		if !d.images["sha256:b1"] {
			t.Fatalf("the door project's image went with the deploy user's release: %v\n%s", d.names, out.String())
		}
		shop.prune(t, s1)
		gone(t, d, app, &out)
	})
	t.Run("a door project's claim hold", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		d, app, shop := mixedServer(t, &out)
		d.publish("mariadb:11", "sha256:b1")
		a1 := pulled(t, d, app, "mariadb:11")
		// A claim no bookmark follows: a pull by hand, a start's.
		if _, err := d.claim("mariadb:11"); err != nil {
			t.Fatal(err)
		}
		if err := app.set.Remove(app.rel(a1)); err != nil {
			t.Fatal(err)
		}
		app.set.Prune()
		// The door project's next pruning takes its claim hold.
		shop.set.Prune()
		gone(t, d, app, &out)
	})
	t.Run("the door's release first", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		d, app, shop := mixedServer(t, &out)
		d.publish("mariadb:11", "sha256:b1")
		a1 := pulled(t, d, app, "mariadb:11")
		s1 := shop.release(t, "mariadb:11")
		shop.prune(t, s1)
		if !d.images["sha256:b1"] {
			t.Fatalf("the deploy user's image went with the door project's release: %v\n%s", d.names, out.String())
		}
		if err := app.set.Remove(app.rel(a1)); err != nil {
			t.Fatal(err)
		}
		gone(t, d, app, &out)
	})
}

// builtRelease is a release of a door environment whose fetch built image anew, as the door
// lands a build on devopsy's name for it (DoorBuild, a ref services reads as built), and
// claimed the rest, recorded and made current.
func builtRelease(t *testing.T, e *doorEnv, build, image string, pulled ...string) string {
	t.Helper()
	id := e.newRelease(append([]string{build}, pulled...)...)
	e.d.images[image], e.d.names[familiar(build)] = true, image
	for _, ref := range pulled {
		if _, err := e.d.claim(ref); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.set.Record(e.rel(id), ""); err != nil {
		t.Fatal(err)
	}
	e.current = id
	return id
}

// Behind the door a removal takes the one name of a release's repositories the project
// writes, its build's (takes): a build an older release ran goes with that release's
// bookmark, the environment's name having moved on, and the last release takes the name
// itself, said removed and gone, while a registry's name beside it is never asked of the
// door. A build a container still uses stays, its name recorded as Docker shows it, and the
// pruning after the container went takes it, claiming nothing.
func TestDoorRemovalTakesItsBuilds(t *testing.T) {
	t.Parallel()
	d := newDoor("shop")
	var out bytes.Buffer
	prod := newDoorEnv(t, d, "shop-prod", filepath.Join(t.TempDir(), LeftFile), &out)
	web := DoorBuild("shop-prod", "web-app")
	d.publish("mariadb:11", "sha256:b1")
	r1 := builtRelease(t, prod, web, "sha256:f1", "mariadb:11")
	r2 := builtRelease(t, prod, web, "sha256:f2", "mariadb:11")
	if claimed := prod.prune(t, r1); len(claimed) > 0 || d.images["sha256:f1"] || !d.images["sha256:f2"] || !d.images["sha256:b1"] {
		t.Fatalf("pruning the older release claimed %v and left %v\n%s", claimed, d.names, out.String())
	}
	// The environment goes while a stopped container of it is still there.
	prod.run()
	d.containers = slices.DeleteFunc(d.containers, func(c container) bool { return c.image != "sha256:f2" })
	out.Reset()
	if claimed := prod.prune(t, r2); len(claimed) > 0 || !d.images["sha256:f2"] || d.images["sha256:b1"] {
		t.Fatalf("removing the last release claimed %v and left %v\n%s", claimed, d.names, out.String())
	}
	var recorded []string
	for _, l := range readLeft(prod.set.Left) {
		recorded = append(recorded, l.ref)
	}
	if want := []string{familiar(web)}; !slices.Equal(recorded, want) || len(d.left) > 0 {
		t.Errorf("with a container on the build, the record holds %v, want %v, and the door was asked to remove %v\n%s", recorded, want, d.left, out.String())
	}
	d.containers = nil
	out.Reset()
	claimed := len(d.claims)
	prod.set.Prune()
	if len(d.claims) > claimed || len(d.images) > 0 || len(readLeft(prod.set.Left)) > 0 || len(saidRemovedStays(d, out.String())) > 0 || !strings.Contains(out.String(), "removed "+familiar(web)) {
		t.Errorf("once the container went, the pruning left %v, recorded %v, claimed %v\n%s", d.names, readLeft(prod.set.Left), d.claims[claimed:], out.String())
	}
}

// A server's images through random histories of two projects, each with two environments and
// a record of its own, sharing a registry's tags and a pull by digest: no pruning claims or says
// removed a name that stays, a current release keeps its images, and once every release and
// container went and each project pruned, no image and no line is left. Mixed, the second
// project is a project user's, behind the door, with a build of its own per environment, pulls
// by hand, and --gc retrying the deploy user's record alone, as it reads no other.
func TestMixedServerRandomHistory(t *testing.T) {
	t.Parallel()
	for seed := int64(1); seed <= int64(seeds(100)); seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { serverRandomHistory(t, seed, true) })
	}
}

// Both projects the deploy user's: what one's removal leaves to the other's holds, the
// other's removal or either's retry takes.
func TestTwoProjectsRandomHistory(t *testing.T) {
	t.Parallel()
	for seed := int64(1); seed <= int64(seeds(50)); seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { serverRandomHistory(t, seed, false) })
	}
}

// historyEnv is an environment of a server's random history: the door's when its project is
// a project user's, with the releases it keeps.
type historyEnv struct {
	*env
	door *doorEnv
	kept []string
}

func serverRandomHistory(t *testing.T, seed int64, door bool) {
	rng := rand.New(rand.NewSource(seed))
	d := newDoor("shop")
	var out bytes.Buffer
	lefts := []string{filepath.Join(t.TempDir(), LeftFile), filepath.Join(t.TempDir(), LeftFile)}
	var envs []*historyEnv
	for _, name := range []string{"app-prod", "app-stage"} {
		envs = append(envs, &historyEnv{env: newEnv(t, d.fakeDocker, name, lefts[0], &out)})
	}
	for _, name := range []string{"shop-prod", "shop-stage"} {
		if door {
			e := newDoorEnv(t, d, name, lefts[1], &out)
			envs = append(envs, &historyEnv{env: e.env, door: e})
		} else {
			envs = append(envs, &historyEnv{env: newEnv(t, d.fakeDocker, name, lefts[1], &out)})
		}
	}
	tags := []string{"mariadb:11", "redis:8", "registry.example.com/shop/app:1", "caddy@sha256:c0de"}
	img := 0
	newImage := func(kind string) string { img++; return fmt.Sprintf("sha256:%s%04x", kind, img) }
	for _, tag := range tags[:3] {
		d.publish(tag, newImage("a"))
	}
	d.publish(tags[3], "sha256:c0de")
	var log []string
	fail := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%s\nafter: %s\nnames: %v\nrecords: %v, %v\n%s", fmt.Sprintf(format, args...), strings.Join(log, "; "), d.names, readLeft(lefts[0]), readLeft(lefts[1]), out.String())
	}
	// prune removes every release of e's but its current one and prunes, as a release's
	// pruning does.
	prune := func(e *historyEnv) {
		out.Reset()
		claimed := len(d.claims)
		var stay []string
		for _, id := range e.kept {
			if id == e.current {
				stay = append(stay, id)
			} else if err := e.set.Remove(e.rel(id)); err != nil {
				fail("removing %s of %s: %v", id, e.set.Name, err)
			}
		}
		e.kept = stay
		e.set.Prune()
		if len(d.claims) > claimed {
			fail("the pruning of %s claimed %v", e.set.Name, d.claims[claimed:])
		}
		if stays := saidRemovedStays(d, out.String()); len(stays) > 0 {
			fail("the pruning of %s said removed what stays: %v", e.set.Name, stays)
		}
	}
	for range 50 {
		e := envs[rng.Intn(len(envs))]
		switch rng.Intn(8) {
		case 0:
			tag := tags[rng.Intn(3)]
			d.publish(tag, newImage("a"))
			log = append(log, "the registry moves "+tag)
		case 1, 2: // a release: some of the tags, behind the door its build too
			refs := slices.DeleteFunc(slices.Clone(tags), func(string) bool { return rng.Intn(3) == 0 })
			if len(refs) == 0 {
				refs = tags[:1]
			}
			if e.door != nil {
				build := DoorBuild(e.set.Name, "web-app")
				image, err := d.fakeDocker.ID(build)
				if err != nil || rng.Intn(3) > 0 {
					image = newImage("f")
				}
				e.kept = append(e.kept, builtRelease(t, e.door, build, image, refs...))
			} else {
				for _, ref := range refs {
					if err := d.fakeDocker.Pull(ref); err != nil {
						fail("pulling %s: %v", ref, err)
					}
				}
				id := e.newRelease(refs...)
				e.set.Bookmark(e.rel(id))
				e.current = id
				e.kept = append(e.kept, id)
			}
			log = append(log, e.set.Name+" releases "+strings.Join(refs, " "))
		case 3, 4:
			log = append(log, e.set.Name+" prunes")
			prune(e)
		case 5: // a pull by hand, a project user's: a claim no release follows
			if door {
				tag := tags[rng.Intn(len(tags))]
				if _, err := d.claim(tag); err != nil {
					fail("claiming %s: %v", tag, err)
				}
				log = append(log, "shop pulls "+tag+" by hand")
			}
		case 6: // its current release's containers
			if e.current != "" {
				cs := slices.DeleteFunc(slices.Clone(d.containers), func(c container) bool { return c.project == e.set.Name })
				for _, listed := range readList(e.rel(e.current)) {
					if listed.ID != "" {
						cs = append(cs, container{image: listed.ID, project: e.set.Name, service: listed.Service})
					}
				}
				d.containers = cs
				log = append(log, e.set.Name+" starts")
			}
		case 7: // --gc: the deploy user's records, never a project user's
			for i, left := range lefts {
				if i == 0 || !door {
					(&Set{Docker: d.fakeDocker, Left: left, Out: &out}).Retry()
				}
			}
			log = append(log, "--gc")
		}
		for _, e := range envs {
			if e.current == "" {
				continue
			}
			for _, listed := range readList(e.rel(e.current)) {
				if listed.ID != "" && !d.images[listed.ID] {
					fail("%s's current release %s lost %s (%s)", e.set.Name, e.current, listed.Ref, listed.ID)
				}
			}
		}
	}
	// Everything goes, in any order, then each project's later prunings.
	d.containers = nil
	for _, i := range rng.Perm(len(envs)) {
		envs[i].current = ""
		log = append(log, envs[i].set.Name+" goes")
		prune(envs[i])
	}
	for range 2 {
		for _, e := range envs {
			prune(e)
		}
	}
	if len(d.images) > 0 || len(readLeft(lefts[0])) > 0 || len(readLeft(lefts[1])) > 0 {
		fail("once every release went, the images %v are left", slices.Sorted(maps.Keys(d.images)))
	}
}

// The fake lists an image's names by digest in a repository (RepoDigests) only while it has a
// name there, as Docker's containerd store does (checked on Docker 29.9.3, 2026-12-07): a name
// by digest the image lost reads as no name of it, and its removal answers no such image.
func TestFakeDropsADigestWithItsRepository(t *testing.T) {
	t.Parallel()
	d := newFake()
	d.pull("db:11", "sha256:d1")
	if err := d.Tag("db:11", "mirror.example/db:11"); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove("db:11"); err != nil {
		t.Fatal(err)
	}
	img, err := d.Inspect("sha256:d1")
	if err != nil {
		t.Fatal(err)
	}
	if img.named("db@sha256:d1") {
		t.Errorf("the image has no name in db, yet its digests are %v", img.Digests)
	}
	if err := d.Remove("db@sha256:d1"); !errors.Is(err, ErrNoImage) {
		t.Errorf("removing db@sha256:d1 with no name in db: %v, want no such image", err)
	}
}
