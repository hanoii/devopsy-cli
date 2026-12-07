package images

import (
	"bytes"
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

// Review round 2 (Opus). Each test below fails on fix/prune-retry at 422e1bd and names the
// bug it proves.

// Bug: behind the door the undo of a failed or cut fetch in image mode claims a buildable
// service's image, which its fetch never got. entries skips a registry's name only for a
// service with no build: (svc.Build false); in image mode a service with build: is listed by
// its image:, a registry's name the door claims (doorBuildsIn), so the undo's Inspect of it is
// a registry read and a full pull, with the signals ignored, after the Ctrl-C meant to stop
// the fetch.
func TestReview2DoorUndoInImageModeClaimsNothing(t *testing.T) {
	t.Parallel()
	d := newDoor("shop")
	var out bytes.Buffer
	prod := newDoorEnv(t, d, "shop-prod", filepath.Join(t.TempDir(), LeftFile), &out)
	// In image mode a registry serves the project's builds, under the image: its file says.
	d.publish("registry.example.com/shop/web-app", "sha256:w1")
	d.publish("caddy:2-alpine", "sha256:c1")
	id := prod.newRelease("caddy:2-alpine", "registry.example.com/shop/web-app")
	writeRecord(prod.rel(id), ModeImage)
	// The fetch claimed the proxy and was cut before the build's image.
	if _, err := d.claim("caddy:2-alpine"); err != nil {
		t.Fatal(err)
	}
	fetched := len(d.claims)
	prod.set.Undo(prod.rel(id), false)
	if claimed := d.claims[fetched:]; len(claimed) > 0 || d.images["sha256:w1"] {
		t.Errorf("the undo claimed %v, which its fetch never got\n%s", claimed, out.String())
	}
}

// Bug: 422e1bd stops recording a name by digest in a repository a holder is in, on the
// premise that the holder's own removal takes it. A door project's hold takes no registry
// name: its removal takes only its own names (takes), and the drop of a claim hold removes the
// hold alone. When the deploy user's release ran the same image under a tag (a single
// manifest, which the door's claim loads to the same image under its name by digest), the
// deploy user's removal while the door project held the image recorded nothing, and once the
// door project's hold went, the tag and the claim's name by digest keep the image for good:
// no release lists it, no record line names it, and neither user's pruning takes it. Before
// 422e1bd the deploy user's line of the name by digest removed it once nothing held the
// image, and every name of its repository with it.
func TestReview2DigestNameOutlivesADoorHolder(t *testing.T) {
	t.Parallel()
	for _, holder := range []string{"bookmark", "claim hold"} {
		t.Run(holder, func(t *testing.T) {
			t.Parallel()
			d := newFake()
			door := behindDoor(d, "shop")
			var out bytes.Buffer
			web := newEnv(t, d, "web-prod", filepath.Join(t.TempDir(), LeftFile), &out)
			shop := newDoorEnv(t, door, "shop-prod", filepath.Join(t.TempDir(), LeftFile), &out)
			// The deploy user's release pulls the tag.
			d.pull("mariadb:11", "sha256:b1")
			w1 := web.newRelease("mariadb:11")
			web.set.Bookmark(web.rel(w1))
			// The door project claims the same image: a release that bookmarks it, or a claim no
			// bookmark follows (an inspect's, a start's).
			var s1 string
			if holder == "bookmark" {
				s1 = shop.release(t, "mariadb:11")
			} else if _, err := door.claim("mariadb:11"); err != nil {
				t.Fatal(err)
			}
			// The deploy user's release goes while the door project holds the image.
			if err := web.set.Remove(web.rel(w1)); err != nil {
				t.Fatal(err)
			}
			web.set.Prune()
			// Then the door project's hold goes, with its release or at its pruning.
			if s1 != "" {
				if err := shop.set.Remove(shop.rel(s1)); err != nil {
					t.Fatal(err)
				}
			}
			shop.set.Prune()
			// Every later pruning of either user.
			web.set.Prune()
			shop.set.Prune()
			if d.images["sha256:b1"] {
				t.Errorf("no release holds the image, yet it stays under %v; the deploy user's record: %v\n%s", namesOf(d, "sha256:b1"), readLeft(web.set.Left), out.String())
			}
		})
	}
}

// Bug: behind the door the restart's last resort (img hold, LastHold) records the registry's
// name of the image its hold replaces in the listing, a name the door's Set never takes
// (takes), against what internals/images.md says of a door Set's record: the door's next
// retry drops it unread (no one else retries a door project's record: --gc reads only the
// deploy user's own projects, ownProjects), and until then --releases lists it as a name the
// project left. One writer of the record of four not going through takes.
func TestReview2DoorLastHoldRecordsOnlyItsOwnNames(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	m := newSim(t, d, "shop-prod", &out)
	d.publish("mariadb:11.8", "I1")
	r1, _ := m.release(false, db118)
	d.publish("mariadb:12.1", "J1")
	r2 := m.e.release(dbSvc("mariadb:12.1"))
	if err := m.e.set.Check(m.e.rel(r2)); err != nil {
		m.fail("r2: %v", err)
	}
	m.fetchID(r2)
	if err := m.e.set.Record(m.e.rel(r2), m.prev()); err != nil {
		m.fail("r2's record: %v", err)
	}
	m.cur = r2
	m.up()
	m.e.set.Ran(m.base(), m.e.rel(r2))
	before := len(readLeft(m.e.set.Left))
	// A project user's restart: LastHold reads no Docker, so only the Set's Door changes.
	m.e.set.Door = true
	if err := m.e.set.LastHold(m.e.rel(r1), m.e.rel(r2)); err != nil {
		m.fail("the last resort: %v", err)
	}
	for _, l := range readLeft(m.e.set.Left)[before:] {
		if !isBookmark(l.ref) && !m.e.set.takes(l.ref) {
			t.Errorf("behind the door the last resort recorded %s, a name the door's Set never takes\n%s", l.ref, out.String())
		}
	}
}

// namesOf are the names d has for the image id, sorted.
func namesOf(d *fakeDocker, id string) []string {
	var ns []string
	for n, i := range d.names {
		if i == id {
			ns = append(ns, n)
		}
	}
	slices.Sort(ns)
	return ns
}

// Bug (the fake): fakeDocker keeps an image's names by digest in a repository (RepoDigests,
// fakeDocker.digests) once it has no name left there, which Docker's containerd store drops
// (checked on Docker 29.9.3 with that store, 2026-12-07: RepoDigests lists a repository only
// while the image has a name in it, and an inspect or a removal by that digest then answers
// "No such image"). On the fake Image.named reads such a name as the image's still, so a retry
// "removes" it and says so, and Remove answers done where Docker answers no such image.
func TestReview2FakeDropsADigestWithItsRepository(t *testing.T) {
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
