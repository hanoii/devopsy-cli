package images

import (
	"bytes"
	"fmt"
	"math/rand"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// doorDocker is a fakeDocker as a project user's docker reaches it, through the door
// (internal/door's decideImage) on Docker's containerd store, both as checked on Docker 29.9
// with that store (2026-12-07):
//
//   - a read of a hold of the project's own goes to Docker as it is; one by an id answers only
//     an image the project owns (claimed by its id, or under a hold of its own), any other is
//     no image; any other name is read by the project's record of its last claim of it, and
//     claimed first when the record lacks it or its image is gone: the registry's image loaded
//     under its name by digest alone, held by the project's claim hold, a plain name never
//     written;
//   - a removal takes only a hold of the project's own, any other name left as it is and
//     answered as done;
//   - an image prune takes the project's claim holds, nothing else;
//   - a tag onto a hold of the project's own drops its claim holds of that image;
//   - a tag's removal takes its repository's names by digest with it when it is the image's
//     last tag there, and the image once no name is left.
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

func newDoor(project string) *doorDocker {
	return &doorDocker{fakeDocker: newFake(), project: project, claimed: map[string]bool{}, last: map[string]string{}}
}

// own says whether ref is a hold of the project's own (door.Policy.OwnRef, without a build's
// name, which these tests have none of).
func (d *doorDocker) own(ref string) bool {
	rest, ok := HoldOf(ref)
	return ok && !strings.Contains(ref, "@") && strings.HasPrefix(rest, d.project+"-")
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

func (d *doorDocker) Tags(id string) ([]string, error) {
	if _, err := d.read(id); err != nil {
		return nil, err
	}
	return d.fakeDocker.Tags(id)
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
	return d.untag(ref)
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
		if err := d.untag(h); err != nil {
			return err
		}
	}
	return nil
}

// untag removes a tag as Docker's containerd store does: with it its repository's names by
// digest when the image has no other tag there, and the image once no name is left, refused
// whole while a container uses it.
func (d *doorDocker) untag(tag string) error {
	tag = familiar(tag)
	id, ok := d.names[tag]
	if !ok {
		return ErrNoImage
	}
	same, digests, all, lastTag := []string{tag}, []string(nil), 0, true
	for n, i := range d.names {
		if i != id {
			continue
		}
		all++
		switch {
		case n == tag || repoKey(n) != repoKey(tag):
		case strings.Contains(n, "@"):
			digests = append(digests, n)
		default:
			lastTag = false
		}
	}
	if lastTag {
		same = append(same, digests...)
	}
	if len(same) == all {
		for _, c := range d.containers {
			if c.image == id {
				return fmt.Errorf("conflict: unable to delete %s (must be forced) - container is using its referenced image %s", tag, id)
			}
		}
		delete(d.images, id)
	}
	for _, n := range same {
		delete(d.names, n)
	}
	return nil
}

// doorEnv is an environment of a door project's, its releases fetched as a project user's are:
// each image claimed whatever the project has (the door's pull verb), then bookmarked.
type doorEnv struct {
	*env
	d *doorDocker
}

func newDoorEnv(t *testing.T, d *doorDocker, name, left string, out *bytes.Buffer) *doorEnv {
	e := &doorEnv{env: newEnv(t, d.fakeDocker, name, left, out), d: d}
	e.set.Docker, e.set.Door, e.set.Project = d, true, d.project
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
	e.set.Bookmark(e.rel(id))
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

// A line that names no image, which no writer of the record leaves, goes unread: its name is
// never read in its place, which behind the door would claim it.
func TestRetryDropsALineWithoutItsImageUnread(t *testing.T) {
	t.Parallel()
	d := &namesRead{fakeDocker: newFake(), project: "shop"}
	var out bytes.Buffer
	set := &Set{Docker: d, Name: "shop-prod", Left: filepath.Join(t.TempDir(), LeftFile), Out: &out, Door: true, Project: "shop"}
	d.publish("app:1", "sha256:a1")
	set.record("app:1", "", "20261201000000", "in use")
	set.Retry()
	if kept := readLeft(set.Left); len(kept) != 0 || len(d.read) > 0 || d.images["sha256:a1"] {
		t.Errorf("the record keeps %v, and the retry claimed %v\n%s", kept, d.read, out.String())
	}
}

// BUG (behind the door, before this branch too): a retry says it removed a name the door left
// as it was. The door takes only a hold of the project's own (door.Policy.OwnRef) and answers
// any other removal as done, so Retry's Remove of a registry's name or one by digest does
// nothing, and the retry says "removed <name>" and drops the line while the name is still on
// its image. Here the image stays for good, under a tag the deploy user's own pull gave it. A
// removal (Set.remove) says the same of such a name in what it removed.
func TestDoorRetrySaysRemovedOnlyWhatWent(t *testing.T) {
	t.Parallel()
	d := newDoor("shop")
	var out bytes.Buffer
	prod := newDoorEnv(t, d, "shop-prod", filepath.Join(t.TempDir(), LeftFile), &out)
	d.publish("redis:8", "sha256:e1")
	if _, err := d.claim("redis:8"); err != nil {
		t.Fatal(err)
	}
	// The deploy user pulled the same image by its tag, and an earlier pruning took the claim's
	// hold: no hold of anyone's, and no container.
	d.names[familiar("redis:8")] = "sha256:e1"
	if _, err := d.Prune(); err != nil {
		t.Fatal(err)
	}
	prod.set.record("redis@sha256:e1", "sha256:e1", "20261201000000", "another release holds its image under another name")
	prod.set.Prune()
	if _, there := d.names[familiar("redis@sha256:e1")]; there && strings.Contains(out.String(), "removed redis@sha256:e1") {
		t.Errorf("the retry says it removed a name the door left on its image (%v):\n%s", d.left, out.String())
	}
}

// BUG (behind the door, before this branch too): the undo of a fetch that failed or was cut
// claims the images the fetch never got. Undo bookmarks what the release's names hold
// (Bookmark, entries), reading each service's image by its name, and the door answers a read
// of a name the project has not claimed, or whose image is gone, by claiming it: the registry
// read and the whole image loaded, for a release that failed, with the signals ignored
// (runImages). img recover does the same for a fetch cut without a signal, before a release,
// a --releases remove and a --destroy. The same pattern as the retry's read of a recorded
// name: a read that asks whether an image is there is, behind the door, a fetch of it.
func TestDoorUndoClaimsNothing(t *testing.T) {
	t.Parallel()
	d := newDoor("shop")
	var out bytes.Buffer
	prod := newDoorEnv(t, d, "shop-prod", filepath.Join(t.TempDir(), LeftFile), &out)
	d.publish("caddy:2-alpine", "sha256:c1")
	d.publish("mariadb:11", "sha256:b1")
	// The fetch claimed its first image and was cut before the second.
	id := prod.newRelease("caddy:2-alpine", "mariadb:11")
	if _, err := d.claim("caddy:2-alpine"); err != nil {
		t.Fatal(err)
	}
	fetched := len(d.claims)
	prod.set.Undo(prod.rel(id), false)
	if claimed := d.claims[fetched:]; len(claimed) > 0 || d.images["sha256:b1"] {
		t.Errorf("the undo claimed %v, which its fetch never got: %v\n%s", claimed, d.names, out.String())
	}
	if got := d.names[familiar("caddy:devopsy-shop-prod-"+id)]; got != "sha256:c1" {
		t.Errorf("the undo left what the fetch got without its bookmark (%q): %v\n%s", got, d.names, out.String())
	}
}
