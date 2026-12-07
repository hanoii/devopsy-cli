package images

import (
	"bytes"
	"fmt"
	"maps"
	"math/rand"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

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

// BUG (review round 2 of fix/prune-retry, Mythos; Set.remove since 422e1bd): the names of the
// deploy user's pull outlive every release when a door project's hold was on their image as
// the deploy user's release went. The removal takes a holder in the names' repository for
// one whose own removal takes them, and no longer records the name by digest there; a door
// project's hold, a release's bookmark or a claim's, takes no name of a registry's (takes,
// the door's image rm), so once it goes mariadb:11 and mariadb@sha256:b1 stay on an image
// nothing holds, and no line of any record has a pruning or --gc take them. Before 422e1bd
// the name by digest was recorded, and its retry, a removal by digest, took the repository's
// names on the image once nothing held it. The other order goes: the deploy user's removal
// takes its repository's names once the door's hold went.
func TestServersNamesOutliveADoorHolder(t *testing.T) {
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

// BUG (review round 2 of fix/prune-retry, Mythos; Set.entries, the undo's skip): behind the
// door, in image mode, the undo of a fetch that failed, was cut or never began (a refused img
// check) still claims the image of every service with a build: section. The skip tells a
// registry's name by the service having no build:, and in image mode a registry serves the
// builds, under the image: the file says (doorBuildsIn), or under compose's own name for one
// with none, which no registry has. So the undo pulls the release's own images, the ones its
// fetch never got, signals ignored, and asks the door for a name it refuses. The names a
// project writes are told one way by takes (IsDoorBuild) and another here.
func TestDoorUndoInImageModeReadsNoBuildsName(t *testing.T) {
	t.Parallel()
	d := newDoor("shop")
	var out bytes.Buffer
	prod := newDoorEnv(t, d, "shop-prod", filepath.Join(t.TempDir(), LeftFile), &out)
	// services reads a ref ending in -app as a service with a build: section.
	pushed, unnamed := "registry.example.com/shop/web-app", "shop-prod-worker-app"
	d.publish(pushed, "sha256:c1")
	id := prod.newRelease(pushed, unnamed, "mariadb:11")
	writeRecord(prod.rel(id), ModeImage)
	prod.set.Undo(prod.rel(id), false)
	if len(d.claims) > 0 || d.images["sha256:c1"] {
		t.Errorf("the undo of a fetch that got nothing claimed %v: %v\n%s", d.claims, d.names, out.String())
	}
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

// BUG (review round 2 of fix/prune-retry, Mythos): the mixed history fails for the bug
// TestServersNamesOutliveADoorHolder names, the deploy user's names left for good once a door
// project's hold on their image went, in about two seeds of three. A server's images through
// random histories of two projects, each with two environments and a record of its own,
// sharing a registry's tags and a pull by digest: no pruning claims or says removed a name
// that stays, a current release keeps its images, and once every release and container went
// and each project pruned, no image and no line is left. Mixed, the second project is a
// project user's, behind the door, with a build of its own per environment, pulls by hand,
// and --gc retrying the deploy user's record alone, as it reads no other.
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
