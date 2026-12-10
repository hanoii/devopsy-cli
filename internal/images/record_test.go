package images

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// recEnv is one environment whose releases list services given by the
// test: a build-mode app, a pulled database with data, a stateless
// pulled proxy. Each release's record says its mode (RecordFile, as the
// upload writes it): the environment's, unless a test writes another.
type recEnv struct {
	*env
	svcs map[string][]Service
	mode string
}

func newRecEnv(t *testing.T, d *fakeDocker, name, mode string, out *bytes.Buffer) *recEnv {
	e := &recEnv{env: newEnv(t, d, name, filepath.Join(t.TempDir(), LeftFile), out), svcs: map[string][]Service{}, mode: mode}
	e.set.List = func(rel string) ([]Service, error) { return e.svcs[filepath.Base(rel)], nil }
	return e
}

func (e *recEnv) release(svcs ...Service) string {
	id := e.newRelease()
	e.svcs[id] = svcs
	writeRecord(e.rel(id), e.mode)
	return id
}

// writeRecord writes rel's record (RecordFile) saying mode, as the
// upload does.
func writeRecord(rel, mode string) {
	if err := os.WriteFile(filepath.Join(rel, RecordFile), []byte(`{"mode":"`+mode+`","time":"2026-11-02T00:00:00Z","by":"ci"}`), 0o644); err != nil {
		panic(err)
	}
}

var (
	appSvc = Service{Name: "app", Ref: "app-prod-app", Build: true, Data: true, DataVersion: AnyVersion}
	// dbSvc's label is its tag's version, one variable for both.
	dbSvc = func(ref string) Service {
		return Service{Name: "database", Ref: ref, Data: true, Method: CopyVolumes, DataVersion: VersionHint(ref, false)}
	}
	proxySvc = Service{Name: "alwaysup", Ref: "caddy:2-alpine"}
)

// The listing records each service's kind, digest and version: the app
// is built (own, whatever its data label), the database and the proxy
// pulled (data is the labels', never a kind); a data service's version
// and, without build:, its tag (the built app has none); a listing from
// before them still reads.
func TestRecordListing(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	e := newRecEnv(t, d, "app-prod", ModeBuild, &out)
	d.pull("app-prod-app", "sha256:a1")
	d.pull("mariadb:11.8", "sha256:m1")
	d.versions["sha256:m1"] = "11.8.9"
	d.pull("caddy:2-alpine", "sha256:c1")
	id := e.release(appSvc, dbSvc("mariadb:11.8"), proxySvc)
	if err := e.set.Record(e.rel(id), ""); err != nil {
		t.Fatal(err)
	}
	got := readList(e.rel(id))
	want := []entry{
		{Ref: "app-prod-app", ID: "sha256:a1", Service: "app", Kind: KindOwn, DataVersion: AnyVersion},
		{Ref: "mariadb:11.8", ID: "sha256:m1", Service: "database", Kind: KindPulled, Digest: "mariadb@sha256:m1", Version: "11.8.9", DataVersion: "11.8", Tag: "11.8"},
		{Ref: "caddy:2-alpine", ID: "sha256:c1", Service: "alwaysup", Kind: KindPulled, Digest: "caddy@sha256:c1"},
	}
	if len(got) != len(want) {
		t.Fatalf("listing: %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	if d.names["mariadb:"+bookmarkPrefix("app-prod")+id] != "sha256:m1" {
		t.Errorf("not bookmarked: %v", d.names)
	}
	// ComposeFile pins each pulled service to the digest its listing records, as
	// image:, in the service's own spelling with the digest after it (the tag kept, so
	// docker ps shows it; Docker takes repo:tag@digest and resolves the digest): the run
	// step, a plain up or a reload resolves the name again otherwise, and a name is
	// anyone's on the server to have moved since the fetch (another project's pull of a tag
	// its registry moved, the deploy user's build of a Docker Hub name). An own image goes by
	// its release's bookmark, a name only that release writes.
	// The label stays the digest alone, as Docker spells it.
	imgs, labels, _ := composeFacts(e.rel(id))
	for svc, want := range map[string]string{"app": "app-prod-app:devopsy-app-prod-" + id, "database": "mariadb:11.8@sha256:m1", "alwaysup": "caddy:2-alpine@sha256:c1"} {
		if imgs[svc] != want {
			t.Errorf("%s's image: in %s is %q, want %q", svc, ComposeFile, imgs[svc], want)
		}
	}
	if labels["database"] != "mariadb@sha256:m1" || labels["app"] != "sha256:a1" {
		t.Errorf("labels: %v", labels)
	}
	// In image mode the app is pulled: no data service for having a
	// build: section, and pinned like any pulled image.
	e2 := newRecEnv(t, d, "app-stage", ModeImage, &out)
	id2 := e2.release(appSvc)
	if err := e2.set.Record(e2.rel(id2), ""); err != nil {
		t.Fatal(err)
	}
	if got := readList(e2.rel(id2)); got[0].Kind != KindPulled || got[0].Digest != "app-prod-app@sha256:a1" {
		t.Errorf("image mode app: %+v", got[0])
	}
	if imgs, _, _ := composeFacts(e2.rel(id2)); imgs["app"] != "app-prod-app@sha256:a1" {
		t.Errorf("image mode app's image: in %s is %q", ComposeFile, imgs["app"])
	}
}

// A release records the tools it pulled (every profile's services that neither build nor
// share an image it lists) with their bookmarks, and only those, one in a listed service's
// repository under another tag by a bookmark of its own: each goes with its release by the
// rules of any image, kept while another environment's release holds it, recorded while a
// container uses it, and its image gone with the last release that holds it.
func TestRecordTools(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	left := filepath.Join(t.TempDir(), LeftFile)
	jq := Service{Name: "jq", Ref: "ghcr.io/jqlang/jq:1.8.1"}
	tools := []Service{
		jq,
		{Name: "builder", Ref: "app-prod-builder", Build: true},
		{Name: "local", Ref: "local-tool", NeverPull: true},
		{Name: "worker", Ref: "app-prod-app"},
		{Name: "proxy-debug", Ref: "caddy:2-alpine"},
		{Name: "proxy-next", Ref: "caddy:2.8"},
	}
	envs := []*recEnv{newRecEnv(t, d, "app-prod", ModeBuild, &out), newRecEnv(t, d, "shop-prod", ModeBuild, &out)}
	ids := make([]string, len(envs))
	for _, e := range envs {
		e.set.Left = left
		e.set.ListAll = func(rel string) ([]Service, error) {
			return append(slices.Clone(e.svcs[filepath.Base(rel)]), tools...), nil
		}
	}
	d.pull("app-prod-app", "sha256:a1")
	d.pull("caddy:2-alpine", "sha256:c1")
	d.pull("ghcr.io/jqlang/jq:1.8.1", "sha256:j1")
	d.pull("caddy:2.8", "sha256:c2")
	for i, e := range envs {
		ids[i] = e.release(appSvc, proxySvc)
		if err := e.set.Record(e.rel(ids[i]), ""); err != nil {
			t.Fatal(err)
		}
	}
	got := readTools(envs[0].rel(ids[0]))
	if want := []entry{{Ref: jq.Ref, ID: "sha256:j1", Service: "jq", Kind: KindPulled}, {Ref: "caddy:2.8", ID: "sha256:c2", Service: "proxy-next", Kind: KindPulled}}; !slices.Equal(got, want) {
		t.Fatalf("tools: %+v", got)
	}
	if b := toolTag("app-prod", ids[0], "caddy:2.8"); d.names[b] != "sha256:c2" || d.names["caddy:"+bookmarkPrefix("app-prod")+ids[0]] != "sha256:c1" {
		t.Errorf("caddy's tool and listed bookmarks: %v", d.names)
	}
	tag := "ghcr.io/jqlang/jq:" + bookmarkPrefix("app-prod") + ids[0] + "-t"
	var bms []string
	for n, id := range d.names {
		if strings.HasPrefix(n, tag) && id == "sha256:j1" {
			bms = append(bms, n)
		}
	}
	if len(bms) != 1 {
		t.Fatalf("jq's bookmark %s...: %v", tag, d.names)
	}
	if name, ok := NameOfTag(bms[0]); !ok || name != "app-prod" {
		t.Errorf("NameOfTag(%s) = %q %v", bms[0], name, ok)
	}
	// Nothing that judges or restores reads it: the listing is the release's services.
	if l := readList(envs[0].rel(ids[0])); len(l) != 2 {
		t.Errorf("listing: %+v", l)
	}
	if err := envs[0].set.Remove(envs[0].rel(ids[0])); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.names[bms[0]]; ok || d.names[jq.Ref] != "sha256:j1" {
		t.Errorf("jq while shop-prod's release holds it: %v\n%s", d.names, out.String())
	}
	d.containers = []container{{image: "sha256:j1", project: "shop-prod"}}
	if err := envs[1].set.Remove(envs[1].rel(ids[1])); err != nil {
		t.Fatal(err)
	}
	if d.names[jq.Ref] != "sha256:j1" || len(readLeft(left)) == 0 {
		t.Errorf("jq under a container's use: %v, recorded %v\n%s", d.names, readLeft(left), out.String())
	}
	d.containers = nil
	envs[1].set.Prune()
	if d.images["sha256:j1"] || d.images["sha256:c2"] {
		t.Errorf("a tool outlived its releases: %v\n%s", d.names, out.String())
	}
}

// A tool costs a release nothing when it cannot be recorded: its image gone (listed with no
// image, no bookmark), its bookmark refused, every profile's listing failing (its tools as
// they were) are each said or quiet, and the record goes on.
func TestRecordToolsFailures(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	e := newRecEnv(t, d, "app-prod", ModeImage, &out)
	jq := Service{Name: "jq", Ref: "ghcr.io/jqlang/jq:1.8"}
	var listErr error
	e.set.ListAll = func(rel string) ([]Service, error) {
		return append(slices.Clone(e.svcs[filepath.Base(rel)]), jq), listErr
	}
	gone := e.release()
	if err := e.set.Record(e.rel(gone), ""); err != nil {
		t.Fatal(err)
	}
	if got := readTools(e.rel(gone)); len(got) != 1 || got[0].ID != "" || strings.Contains(out.String(), "jq") {
		t.Errorf("a tool with no image: %+v\n%s", got, out.String())
	}
	d.pull(jq.Ref, "sha256:j1")
	d.fail = map[string]bool{"Tag": true}
	refused := e.release()
	if err := e.set.Record(e.rel(refused), e.rel(gone)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "could not bookmark "+jq.Ref+" as "+toolTag("app-prod", refused, jq.Ref)) || !strings.Contains(out.String(), "another release's removal may take the name "+refused+" runs it by") {
		t.Errorf("a refused tool bookmark, said:\n%s", out.String())
	}
	listErr = errors.New("compose config: exit status 1")
	unlisted := e.release()
	if err := e.set.Record(e.rel(unlisted), e.rel(refused)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(e.rel(unlisted), ToolsFile)); err == nil || !strings.Contains(out.String(), "could not list every profile's services of "+unlisted) {
		t.Errorf("tools with every profile unlisted:\n%s", out.String())
	}
}

// A release's record lists every profile's services once: the sharers of its own images
// (resolveBookmarks) and its tools (keepTools) are both what sits beside its listing (beside),
// even with an own image and no fetch file, where the sharers come from that listing too. A
// landing that changes nothing (derive) lists none when no sharer needs them, and one whose
// listing fails says what that costs its tools too.
func TestRecordListsEveryProfileOnce(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	e := newRecEnv(t, d, "app-prod", ModeImage, &out)
	local := Service{Name: "local", Ref: "local-app", NeverPull: true}
	jq := Service{Name: "jq", Ref: "ghcr.io/jqlang/jq:1.8"}
	calls := 0
	e.set.ListAll = func(rel string) ([]Service, error) {
		calls++
		return append(slices.Clone(e.svcs[filepath.Base(rel)]), jq), nil
	}
	d.pull(local.Ref, "sha256:l1")
	d.pull(jq.Ref, "sha256:j1")
	id := e.release(local)
	if err := e.set.Record(e.rel(id), ""); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("every profile listed %d times in one record\n%s", calls, out.String())
	}
	pulled := e.release(proxySvc)
	d.pull(proxySvc.Ref, "sha256:c1")
	if err := e.set.Record(e.rel(pulled), e.rel(id)); err != nil {
		t.Fatal(err)
	}
	calls = 0
	if err := e.set.derive(filepath.Dir(e.dir), e.rel(pulled), map[string]Service{proxySvc.Name: proxySvc}, false); err != nil || calls != 0 {
		t.Errorf("a landing that changed nothing (%v) listed every profile %d times\n%s", err, calls, out.String())
	}
	e.set.ListAll = func(string) ([]Service, error) { return nil, errors.New("compose config: exit status 1") }
	out.Reset()
	if err := e.set.derive(filepath.Dir(e.dir), e.rel(id), map[string]Service{local.Name: local}, false); err != nil || !strings.Contains(out.String(), "its tools stay as they were recorded, and one sharing a build's image may not run that build") {
		t.Errorf("a landing whose profiles could not be listed (%v) said:\n%s", err, out.String())
	}
}

// A release says what moved since the one it replaces: a pulled image by
// version, else by short digest, once however many services run it, an
// own one rebuilt, nothing for what stayed; an image the project builds that changed under the same name
// in image mode is said to stay forward on a rollback.
func TestRecordMoved(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	e := newRecEnv(t, d, "app-prod", ModeBuild, &out)
	d.pull("app-prod-app", "sha256:a1")
	d.pull("mariadb:11.8", "sha256:m1")
	d.versions["sha256:m1"] = "11.8.9"
	d.pull("caddy:2-alpine", "sha256:c1aaaaaaaaaaaaaaaa")
	// Two services on one image, as an anchor shared in compose gives.
	proxy2 := Service{Name: "proxy2", Ref: proxySvc.Ref}
	r1 := e.release(appSvc, dbSvc("mariadb:11.8"), proxySvc, proxy2)
	if err := e.set.Record(e.rel(r1), ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "changed") {
		t.Errorf("a first release says what changed:\n%s", out.String())
	}
	d.pull("app-prod-app", "sha256:a2")
	d.pull("mariadb:11.8", "sha256:m2")
	d.versions["sha256:m2"] = "11.8.10"
	d.pull("caddy:2-alpine", "sha256:c2bbbbbbbbbbbbbbbb")
	r2 := e.release(appSvc, dbSvc("mariadb:11.8"), proxySvc, proxy2)
	out.Reset()
	if err := e.set.Record(e.rel(r2), e.rel(r1)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"images that changed:", "| app: rebuilt", "| mariadb:11.8: 11.8.9 -> 11.8.10", "| caddy:2-alpine: sha256:c1aaaaaaaaaa -> sha256:c2bbbbbbbbbb"} {
		if n := strings.Count(out.String(), want); n != 1 {
			t.Errorf("%q said %d times:\n%s", want, n, out.String())
		}
	}
	r3 := e.release(appSvc, dbSvc("mariadb:11.8"), proxySvc)
	out.Reset()
	if err := e.set.Record(e.rel(r3), e.rel(r2)); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Errorf("nothing moved, yet:\n%s", out.String())
	}
	// A new build of the same version is said by its digests: a version
	// alone on both sides reads as nothing changed.
	d.pull("mariadb:11.8", "sha256:m3")
	d.versions["sha256:m3"] = "11.8.10"
	r4 := e.release(appSvc, dbSvc("mariadb:11.8"), proxySvc)
	out.Reset()
	if err := e.set.Record(e.rel(r4), e.rel(r3)); err != nil {
		t.Fatal(err)
	}
	if want := "| mariadb:11.8: 11.8.10 (sha256:m2 -> sha256:m3)\n"; !strings.Contains(out.String(), want) {
		t.Errorf("missing %q:\n%s", want, out.String())
	}

	// Image mode: the app is a registry's image under a fixed name.
	i := newRecEnv(t, d, "app-stage", ModeImage, &out)
	a := Service{Name: "app", Ref: "registry/app:prod", Build: true}
	d.pull("registry/app:prod", "sha256:p1")
	i1 := i.release(a)
	i.set.Record(i.rel(i1), "")
	d.pull("registry/app:prod", "sha256:p2")
	i2 := i.release(a)
	out.Reset()
	i.set.Record(i.rel(i2), i.rel(i1))
	if !strings.Contains(out.String(), "warning: app: a new image under the same name registry/app:prod, which no rollback takes back") || !strings.Contains(out.String(), "${DEVOPSY_RELEASE_COMMIT}") {
		t.Errorf("same tag:\n%s", out.String())
	}
	// Under a commit tag, nothing to say but what moved.
	d.pull("registry/app:c3", "sha256:p3")
	i3 := i.release(Service{Name: "app", Ref: "registry/app:c3", Build: true})
	out.Reset()
	i.set.Record(i.rel(i3), i.rel(i2))
	if strings.Contains(out.String(), "same name") || !strings.Contains(out.String(), "registry/app:prod -> registry/app:c3") {
		t.Errorf("commit tag:\n%s", out.String())
	}
}

// An image the project builds and pulls (image mode) that stayed the
// same for over StaleAfter while releases go on: a rebuild would bring
// its base's patches. Never in build mode, which rebuilds on every
// release, nor for a third party's image.
func TestRecordStale(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	now := time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC)
	for _, mode := range []string{ModeImage, ModeBuild} {
		e := newRecEnv(t, d, "app-"+mode, mode, &out)
		e.set.Now = func() time.Time { return now }
		a := Service{Name: "app", Ref: "registry/app:c1", Build: true}
		d.pull("registry/app:c1", "sha256:p1")
		d.created["sha256:p1"] = now.Add(-41 * 24 * time.Hour)
		d.pull("caddy:2-alpine", "sha256:c1")
		d.created["sha256:c1"] = now.Add(-100 * 24 * time.Hour)
		r1 := e.release(a, proxySvc)
		e.set.Record(e.rel(r1), "")
		r2 := e.release(a, proxySvc)
		out.Reset()
		e.set.Record(e.rel(r2), e.rel(r1))
		stale := strings.Contains(out.String(), "warning: app's image was built 41 days ago: its base may have patches")
		if stale != (mode == ModeImage) || strings.Contains(out.String(), "alwaysup") {
			t.Errorf("%s mode:\n%s", mode, out.String())
		}
	}
}

func TestParseComposeConfig(t *testing.T) {
	t.Parallel()
	svcs, err := ParseComposeConfig([]byte(`{"name":"x-prod","services":{
		"db":{"image":"mariadb:11.8","labels":{"devopsy.data":"true","devopsy.data.copy":"none"}},
		"plain":{"image":"busybox","labels":{"devopsy.data":"false","devopsy.data.copy":"custom"}},
		"app":{"build":{"context":"."},"labels":{"devopsy.data":"true","devopsy.data.exclude":"logs tmp"},"volumes":[
			{"type":"bind","source":"/srv/x/prod/current/.devopsy/mnt/storage"},
			{"type":"bind","source":"/srv/x/prod/current/.devopsy/mnt/storage/sub"},
			{"type":"bind","source":"/srv/x/prod/current/.devopsy/mnt/logs"},
			{"type":"bind","source":"/srv/x/prod/current/.devopsy/config"},
			{"type":"volume","source":"cache"},
			{"type":"volume","source":"tmp"},
			{"type":"volume","source":""}]},
		"whole":{"image":"busybox","labels":{"devopsy.data":"true"},"volumes":[{"type":"bind","source":"/srv/x/prod/current/.devopsy/mnt"}]},
		"tool":{"image":"local/tool","pull_policy":"never"},
		"web":{"image":"caddy:2"}}}`), false)
	if err != nil {
		t.Fatal(err)
	}
	want := []Service{
		{Name: "app", Ref: "x-prod-app", Build: true, BuildSpec: json.RawMessage(`{"context":"."}`), Data: true, Method: "volumes"},
		{Name: "db", Ref: "mariadb:11.8", Data: true, Method: "none"},
		{Name: "plain", Ref: "busybox"},
		{Name: "tool", Ref: "local/tool", NeverPull: true},
		{Name: "web", Ref: "caddy:2"},
		{Name: "whole", Ref: "busybox", Data: true, Method: "volumes"},
	}
	if len(svcs) != len(want) {
		t.Fatalf("%+v", svcs)
	}
	for i := range want {
		if fmt.Sprint(svcs[i]) != fmt.Sprint(want[i]) {
			t.Errorf("%d: %+v, want %+v", i, svcs[i], want[i])
		}
	}
	if _, err := ParseComposeConfig([]byte(""), false); err == nil {
		t.Error("no error for no config")
	}
}

// Own against pulled follows the release's own record (its mode, written
// at its upload), never the mode the operator's checkout has now: a
// release made in image mode lists its built-and-pushed app as pulled,
// and a rollback to it from a checkout now in build mode keeps it so (it
// runs what its name holds, nothing built again); one made in build mode
// lists it as own, and a rollback from a checkout now in image mode puts
// its bookmark back on the name. The scripts' side (the fetch by the
// record's mode) is remote's TestRollbackModeByRecord.
func TestModeFromRecord(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	app := func(ref string) Service { return Service{Name: "app", Ref: ref, Build: true} }
	record := func(e *recEnv, id, mode string) { writeRecord(e.rel(id), mode) }

	// Image-mode releases, a build-mode checkout (the default Set).
	e := newRecEnv(t, d, "app-prod", ModeBuild, &out)
	d.pull("registry/app:1", "sha256:p1")
	r1 := e.release(app("registry/app:1"))
	record(e, r1, ModeImage)
	if err := e.set.Record(e.rel(r1), ""); err != nil {
		t.Fatal(err)
	}
	if got := readList(e.rel(r1)); len(got) != 1 || got[0].Kind != KindPulled || got[0].Digest != "registry/app@sha256:p1" {
		t.Errorf("an image-mode release recorded from a build-mode checkout: %+v, want pulled", got)
	}
	d.pull("registry/app:2", "sha256:p2")
	r2 := e.release(app("registry/app:2"))
	record(e, r2, ModeImage)
	if err := e.set.Record(e.rel(r2), e.rel(r1)); err != nil {
		t.Fatal(err)
	}
	if err := e.set.Restore(e.rel(r1), e.rel(r2), false); err != nil {
		t.Fatalf("rollback to an image-mode release from a build-mode checkout: %v\n%s", err, out.String())
	}
	if got := readList(e.rel(r1)); got[0].Kind != KindPulled || strings.Contains(out.String(), "building") {
		t.Errorf("after the rollback: %+v, want pulled, nothing built\n%s", got[0], out.String())
	}

	// Build-mode releases, an image-mode checkout.
	i := newRecEnv(t, d, "app-stage", ModeImage, &out)
	d.pull("registry/app:prod", "sha256:b1")
	b1 := i.release(app("registry/app:prod"))
	record(i, b1, ModeBuild)
	if err := i.set.Record(i.rel(b1), ""); err != nil {
		t.Fatal(err)
	}
	if got := readList(i.rel(b1)); len(got) != 1 || got[0].Kind != KindOwn {
		t.Errorf("a build-mode release recorded from an image-mode checkout: %+v, want own", got)
	}
	d.pull("registry/app:prod", "sha256:b2")
	b2 := i.release(app("registry/app:prod"))
	record(i, b2, ModeBuild)
	if err := i.set.Record(i.rel(b2), i.rel(b1)); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := i.set.Restore(i.rel(b1), i.rel(b2), false); err != nil {
		t.Fatalf("rollback to a build-mode release from an image-mode checkout: %v\n%s", err, out.String())
	}
	if id := fileImage(d, i.rel(b1), "app", "registry/app:prod"); id != "sha256:b1" {
		t.Errorf("after the rollback app runs %s, want sha256:b1, by its bookmark\n%s", id, out.String())
	}
}

// A fix offers its command by the environment's address, and without one by the environment's
// placeholder, which its text names: never the arguments alone as a command, which copied fails.
func TestFixNeedsAnAddressForACommand(t *testing.T) {
	t.Parallel()
	on := (&Set{Address: "vm1:prod"}).fix("a release builds it:", "--release")
	if on.Text != "a release builds it:" || len(on.Cmds) != 1 || on.Cmds[0] != "devopsy @vm1:prod --release" {
		t.Errorf("with an address: %+v", on)
	}
	none := (&Set{}).fix("a release builds it:", "--release")
	if !strings.Contains(none.Text, report.EnvironmentPlaceholder.Named) || len(none.Cmds) != 1 || none.Cmds[0] != "devopsy @{environment} --release" {
		t.Errorf("without an address: %+v", none)
	}
}

// A release whose record fails on its own image's bookmark still records the tools its fetch
// pulled (keepWithTools): its listing is written before the bookmarks, so its undo keeps the
// listing and bookmarks nothing, and the record is that release's one write of its tools.
func TestFailedRecordKeepsItsTools(t *testing.T) {
	t.Parallel()
	d := newFake()
	var out bytes.Buffer
	e := newRecEnv(t, d, "app-prod", ModeImage, &out)
	local := Service{Name: "local", Ref: "local-app", NeverPull: true}
	jq := Service{Name: "jq", Ref: "ghcr.io/jqlang/jq:1.8"}
	e.set.ListAll = func(rel string) ([]Service, error) {
		return append(slices.Clone(e.svcs[filepath.Base(rel)]), jq), nil
	}
	d.pull(local.Ref, "sha256:l1")
	d.pull(jq.Ref, "sha256:j1")
	r1 := e.release(local)
	if err := e.set.Record(e.rel(r1), ""); err != nil {
		t.Fatal(err)
	}
	// The next release's fetch pulls jq:1.8's new image; its own image's bookmark is refused
	// (the first Tag), so its record fails, and the release is undone.
	d.pull(jq.Ref, "sha256:j2")
	r2 := e.release(local)
	d.fail = map[string]bool{"Tag": true}
	if err := e.set.Record(e.rel(r2), e.rel(r1)); err == nil {
		t.Fatal("the record went through a refused own bookmark")
	}
	e.set.Undo(e.rel(r2), false)
	if got := d.names[toolTag("app-prod", r2, jq.Ref)]; got != "sha256:j2" {
		t.Errorf("the failed release's tool bookmark holds %q, want the image its fetch pulled: %v\n%s", got, d.names, out.String())
	}
}

// refusedTag is a Docker whose every tag fails with err.
type refusedTag struct {
	*fakeDocker
	err error
}

func (d refusedTag) Tag(src, dst string) error { return d.err }

// refusedInspect is a Docker whose inspect of the image id fails with err: a project user's docker
// the door's client, refusing in devopsy's own lines (report.Said).
type refusedInspect struct {
	*fakeDocker
	id  string
	err error
}

func (d refusedInspect) ID(ref string) (string, error) {
	if ref == d.id {
		return "", d.err
	}
	return d.fakeDocker.ID(ref)
}

// A held devopsy's error line (report.Said: the door's refusal of a project user's docker) in a
// record is said once, however many of the set's messages wrap it: a record whose own bookmark
// the door refused fails, saying the door's line once; a record whose check of an image by id the
// door refused goes on to bookmark it, saying the door's line once, as a warning
// (report.Logger.GoesOn), never dropped.
func TestRecordSaysTheDoorsLineOnce(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		line   string
		docker func(d *fakeDocker, err error) Docker
		fails  bool
		// levels are those the door's line may be said at, once.
		levels []report.Level
	}{
		{"a refused own bookmark", "devopsy: error: refused: a tag of another project's image",
			func(d *fakeDocker, err error) Docker { return refusedTag{d, err} }, true, []report.Level{report.ErrorLevel}},
		{"a refused check of an image", "devopsy: error: W0014: the server's settings for project users cannot be read, so every project user is refused",
			func(d *fakeDocker, err error) Docker { return refusedInspect{d, "sha256:l1", err} }, false, []report.Level{report.WarnLevel, report.ErrorLevel}},
	} {
		const token = "f0123456789abcde0123456789abcde0"
		h := &report.Held{}
		r := report.NewProofReader(h).Token(token)
		for _, f := range report.Frames(token, c.line, false) {
			_, _ = r.Write(f)
		}
		r.Flush()
		d := newFake()
		var out bytes.Buffer
		e := newRecEnv(t, d, "app-prod", ModeImage, &out)
		local := Service{Name: "local", Ref: "local-app", NeverPull: true}
		d.pull(local.Ref, "sha256:l1")
		id := e.release(local)
		e.set.Docker = c.docker(d, &report.Said{Held: h, Err: errors.New("exit status 1")})
		err := e.set.Record(e.rel(id), "")
		if c.fails && err == nil {
			t.Errorf("%s: the record went through", c.name)
		}
		said, n := strings.TrimPrefix(c.line, report.Head(report.ErrorLevel)), 0
		for _, lv := range c.levels {
			n += strings.Count(out.String(), report.Head(lv)+said+"\n")
		}
		if n != 1 {
			t.Errorf("%s: the door's line said %d times (the record: %v):\n%s", c.name, n, err, out.String())
		}
	}
}

// A listing that fails is said where a check, a record or a restore reads it: a refusal of the
// listing's own (a report.Failure, a sharer of two builds) as devopsy's usual error, its
// detail and its fix on lines of their own; any other failure after the words saying which
// listing failed.
func TestListingFailureSaidWithItsFix(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	e := newRecEnv(t, newFake(), "app-prod", ModeBuild, &out)
	id := e.release(Service{Name: "web", Ref: "shop-web", Build: true})
	e.set.List = func(string) ([]Service, error) {
		return nil, SharedTwice("migrate", "shop-web", []string{"web", "worker"})
	}
	if err := e.set.Check(e.rel(id)); err == nil {
		t.Fatal("a check of a listing that failed passed")
	}
	want := []string{
		"devopsy: error: migrate runs shop-web, which both web and worker build",
		"devopsy: | for a project user each build is an image of its own, so devopsy cannot tell which one migrate should run",
		"devopsy: | to fix it:",
		"devopsy: | give web and worker different image: names, or keep build: on one of them and let the other use its image",
	}
	if got := strings.Split(strings.TrimSpace(out.String()), "\n"); !slices.Equal(got, want) {
		t.Errorf("a listing's refusal said:\n%s", out.String())
	}
	out.Reset()
	e.set.List = func(string) ([]Service, error) { return nil, errors.New("compose config: exit status 1") }
	if err := e.set.Record(e.rel(id), ""); err == nil || !strings.Contains(out.String(), "devopsy: error: could not list the images of "+id+": compose config: exit status 1") {
		t.Errorf("a listing that failed (%v) said:\n%s", err, out.String())
	}
}
