package images

import (
	"bytes"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// doorRemoves is a fakeDocker behind the door's image rm (door.decideImage): a name only the
// project writes (door.Policy.OwnRef: a hold of its own, its build's under DoorHost) goes to
// Docker, and any other, a registry's tag or a name by digest, is left as it is and answered
// as a success, with nothing run.
type doorRemoves struct {
	*fakeDocker
	project string
}

func (d *doorRemoves) Remove(ref string) error {
	if strings.Contains(ref, "@") {
		return nil
	}
	if rest, ok := HoldOf(ref); ok && strings.HasPrefix(rest, d.project+"-") {
		return d.fakeDocker.Remove(ref)
	}
	if name, _, ok := IsDoorBuild(ref); ok && strings.HasPrefix(name, d.project+"-") {
		return d.fakeDocker.Remove(ref)
	}
	return nil
}

// saidRemovedStays are the names out says were removed ("removed <names>: ..." of a removal,
// "removed <name>, left by ..." of a retry) that d still has.
func saidRemovedStays(d *fakeDocker, out string) []string {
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

// claimHeldRelease is a project user's release of shop-prod running redis:7, as the door left
// it: its claim's load named the image by digest alone (redis@sha256:e1, no plain name), the
// record bookmarked it, and a start's claim of shop-stage's since put the project's own claim
// hold on it, which the project's next pruning takes (dropClaimHolds).
func claimHeldRelease(t *testing.T) (*doorRemoves, *env, string, *bytes.Buffer) {
	d := &doorRemoves{fakeDocker: newFake(), project: "shop"}
	var out bytes.Buffer
	e := newEnv(t, d.fakeDocker, "shop-prod", filepath.Join(t.TempDir(), LeftFile), &out)
	e.set.Door, e.set.Project = true, "shop"
	d.pull("redis:7", "sha256:e1")
	d.names[familiar("redis@sha256:e1")] = "sha256:e1"
	id := e.newRelease("redis:7")
	e.set.Bookmark(e.rel(id))
	delete(d.names, familiar("redis:7"))
	d.names[familiar(ClaimHold("redis", "shop", "sha256:e1"))] = "sha256:e1"
	e.set.Docker = d
	return d, e, id, &out
}

// Bug (review round 1 of fix/prune-retry, Set.holding): behind the door a project's own claim
// hold no longer holds its image for the project's removals and retries, so a removal or a
// retry of an image only that hold keeps goes on to remove its names in the registry's
// repository, which the door leaves as they are (decideImage's rm takes only OwnRef names)
// and answers as done: devopsy says it removed redis@sha256:e1 while the name, and the image,
// are still there. Before the change the hold counted and the name stayed recorded, said as
// kept.
func TestReviewOpusDoorClaimHeldImageSaysRemovedWhatStays(t *testing.T) {
	t.Parallel()
	t.Run("removal", func(t *testing.T) {
		t.Parallel()
		d, e, id, out := claimHeldRelease(t)
		if err := e.set.Remove(e.rel(id)); err != nil {
			t.Fatal(err)
		}
		if stays := saidRemovedStays(d.fakeDocker, out.String()); len(stays) > 0 {
			t.Errorf("said removed, still there: %v (%v)\n%s", stays, d.names, out.String())
		}
	})
	t.Run("retry", func(t *testing.T) {
		t.Parallel()
		d, e, id, out := claimHeldRelease(t)
		// The release went while another release's bookmark held the image, which went since.
		delete(d.names, familiar("redis:"+bookmarkPrefix("shop-prod")+id))
		e.set.record("redis@sha256:e1", "sha256:e1", id, "another release holds its image under another name")
		e.set.Retry()
		if stays := saidRemovedStays(d.fakeDocker, out.String()); len(stays) > 0 {
			t.Errorf("said removed, still there: %v (%v)\n%s", stays, d.names, out.String())
		}
	})
}

// Bug (pre-existing, review round 1 of fix/prune-retry, Set.remove and Set.RetryOnly): behind
// the door a removal and a retry take a name the project does not write (a registry's tag, a
// name by digest) as removed once the door answers its rm, which leaves such a name as it is:
// here the deploy user's own pull of the same single-platform image left redis:7 on the one the
// project's release ran, and
// devopsy says it removed redis:7 and redis@sha256:e1, both still there.
func TestReviewOpusDoorSaysRemovedTheServersNames(t *testing.T) {
	t.Parallel()
	d := &doorRemoves{fakeDocker: newFake(), project: "shop"}
	var out bytes.Buffer
	e := newEnv(t, d.fakeDocker, "shop-prod", filepath.Join(t.TempDir(), LeftFile), &out)
	e.set.Door, e.set.Project = true, "shop"
	d.pull("redis:7", "sha256:e1")
	d.names[familiar("redis@sha256:e1")] = "sha256:e1"
	id := e.newRelease("redis:7")
	e.set.Bookmark(e.rel(id))
	e.set.Docker = d
	if err := e.set.Remove(e.rel(id)); err != nil {
		t.Fatal(err)
	}
	if stays := saidRemovedStays(d.fakeDocker, out.String()); len(stays) > 0 {
		t.Errorf("said removed, still there: %v (%v)\n%s", stays, d.names, out.String())
	}
}

// Bug (pre-existing, review round 1 of fix/prune-retry, Set.Undo through Bookmark's entries):
// behind the door the undo of a fetch that failed or was cut before its record (img undo, and
// img recover at the next activation, --destroy and --releases remove) reads every service's
// image by its name to bookmark it, which the door answers by claiming a name it has no claim
// of: a pull of every image the fetch did not get, the one a Ctrl-C meant to stop.
func TestReviewOpusDoorUndoClaimsNothing(t *testing.T) {
	t.Parallel()
	d := &namesRead{fakeDocker: newFake(), project: "shop"}
	var out bytes.Buffer
	e := newEnv(t, d.fakeDocker, "shop-prod", filepath.Join(t.TempDir(), LeftFile), &out)
	e.set.Docker, e.set.Door, e.set.Project = d, true, "shop"
	d.publish("redis:7", "sha256:r1")
	id := e.newRelease("redis:7")
	e.set.Undo(e.rel(id), false)
	if len(d.read) > 0 || d.images["sha256:r1"] {
		t.Errorf("the undo claimed %v, a pull: %v\n%s", d.read, d.names, out.String())
	}
}

// Behind the door a listing written again that drops an image (keepIn: a restart's after a
// variable moved a service to another image) reads what it gives up by the id its old listing
// recorded, never by its name: the old bookmark it untags first was that image's last name
// there, and the door claims a name whose last claim's image is gone, a pull of an image no
// service runs any more. The fix's change to keepIn, which no test of the fix reached.
func TestReviewOpusDoorRelistingClaimsNothing(t *testing.T) {
	t.Parallel()
	d := &namesRead{fakeDocker: newFake(), project: "shop"}
	var out bytes.Buffer
	e := newEnv(t, d.fakeDocker, "shop-prod", filepath.Join(t.TempDir(), LeftFile), &out)
	e.set.Door, e.set.Project = true, "shop"
	d.pull("redis:7", "sha256:r1")
	d.names[familiar("redis@sha256:r1")] = "sha256:r1"
	d.pull("valkey:8", "sha256:v1")
	id := e.newRelease("redis:7")
	e.set.Bookmark(e.rel(id))
	delete(d.names, familiar("redis:7")) // a claim writes no plain name
	e.set.Docker = d
	e.lists[id] = []string{"valkey:8"}
	e.set.Bookmark(e.rel(id))
	if slices.Contains(d.read, "redis:7") {
		t.Errorf("the listing read redis:7 by its name, which the door claims: %v\n%s", d.read, out.String())
	}
}
