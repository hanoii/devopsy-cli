package images

import (
	"bytes"
	"path/filepath"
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
