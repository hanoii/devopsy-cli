package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// The build cache --gc counts is what docker buildx prune -a --filter until removes: records
// last used before the cutoff and not in use, each only with every record built on it, so an
// old base under a layer used since stays, and never one a child going was made on after its
// last use; the size counts what no image shares.
func TestCacheGoing(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	old, fresh := now.Add(-40*24*time.Hour), now.Add(-time.Hour)
	records := []cacheRecord{
		{ID: "base", LastUsed: old, Size: 100, Shared: true},
		{ID: "layer", Parents: []string{"base"}, LastUsed: old, Size: 10},
		{ID: "top", Parents: []string{"layer"}, LastUsed: fresh, Size: 1},
		{ID: "gone-base", LastUsed: old, Created: old.Add(-time.Hour), Size: 200},
		{ID: "gone-leaf", Parents: []string{"gone-base"}, LastUsed: old, Created: old.Add(-time.Minute), Size: 20},
		{ID: "running", LastUsed: old, Size: 1000, InUse: true},
		{ID: "never", Size: 5000},
	}
	n, size := cacheGoing(records, now, 30*24*time.Hour)
	if n != 2 || size != 220 {
		t.Errorf("%d records, %d bytes going; want gone-base and gone-leaf, 220", n, size)
	}
	// A record a child was made on after its own last use, which a builder's restart in between
	// leaves (BuildKit v0.34.2, the docker driver's and a docker-container builder's), is last
	// used when that child goes, so it stays, and with it its own parents. As on a server: the
	// base the build after a restart reused stayed, its two local sources and its layer going.
	at := func(s string) time.Time { return time.Date(2026, 11, 12, 4, 0, 0, 0, time.UTC).Add(mustDuration(t, s)) }
	n, size = cacheGoing([]cacheRecord{
		{ID: "hcj", LastUsed: at("8m1s"), Created: at("7m50s"), Size: 6766266},
		{ID: "39p", Parents: []string{"hcj"}, LastUsed: at("16m35s"), Created: at("16m34s"), Size: 16800516},
		{ID: "cp5", LastUsed: at("16m35s"), Created: at("16m30s"), Size: 4096},
		{ID: "vmg", LastUsed: at("16m35s"), Created: at("16m30s"), Size: 8192},
	}, at("18m53s"), time.Minute)
	if n != 3 || size != 16800516+4096+8192 {
		t.Errorf("%d records, %d bytes going; want 39p, cp5 and vmg, the base staying", n, size)
	}
	// Deeper: a reused layer stays for its child made after the restart, its base for it, and
	// its child made with it before the restart goes, as the chain made after it does.
	n, _ = cacheGoing([]cacheRecord{
		{ID: "base", LastUsed: at("16.841s"), Created: at("16.430s")},
		{ID: "a", Parents: []string{"base"}, LastUsed: at("16.842s"), Created: at("16.754s")},
		{ID: "a2", Parents: []string{"a"}, LastUsed: at("16.845s"), Created: at("16.787s")},
		{ID: "b2", Parents: []string{"a"}, LastUsed: at("21.526s"), Created: at("21.390s")},
		{ID: "b3", Parents: []string{"b2"}, LastUsed: at("21.529s"), Created: at("21.425s")},
	}, at("24s"), 2*time.Second)
	if n != 3 {
		t.Errorf("%d records going; want a2, b2 and b3", n)
	}
	// The cutoff itself goes, as prune's until does.
	if n, _ := cacheGoing([]cacheRecord{{ID: "x", LastUsed: now.Add(-24 * time.Hour)}}, now, 24*time.Hour); n != 1 {
		t.Errorf("a record last used exactly the age ago stays")
	}
}

func mustDuration(t *testing.T, s string) time.Duration {
	t.Helper()
	d, err := time.ParseDuration(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Sizes as docker prints them, in units of 1000.
func TestParseDockerSize(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]int64{"0B": 0, "32B": 32, "4.096kB": 4096, "6.06MB": 6060000, "1.2GB": 1200000000, " 3.154MB": 3154000, "2TB": 2e12, "x": 0, "1.2XB": 0} {
		if got := parseDockerSize(in); got != want {
			t.Errorf("%q: %d, want %d", in, got, want)
		}
	}
}

// What --gc lists: each kind under its key with sizes, what does not read warned, the total
// last; nothing to remove lists no total.
func TestGCPlanEntries(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)
	p := gcPlan{Now: now, Containers: 24 * time.Hour, BuildCache: 30 * 24 * time.Hour,
		OneOffs:   []gcOneOff{{ID: "c1", Name: "shop-prod-web-run-1a2b", Project: "shop-prod", Finished: now.Add(-72 * time.Hour), Size: 12e6}},
		Builders:  []gcBuilder{{Records: 34, Size: 1.2e9}, {Name: "devopsy-blog", Project: "blog", Records: 2, Size: 3e6}},
		Snapshots: []gcSnapshot{{Env: "shop/prod", ID: "20261101120000", Release: "20261020120000", Size: 300e6}},
		Left:      []gcLeft{{Retried: images.Retried{Ref: "shop-web:old", Release: "20261020120000", Name: "shop-prod"}, Last: true, Size: 100e6}, {Retried: images.Retried{Ref: "app:2", Release: "1", Name: "shop-stage"}}},
		Util:      []gcTag{{Ref: "devopsy.internal/util:4", ID: "u4", Last: true, Size: 25e6}, {Ref: "devopsy.internal/util:3", ID: "u5"}},
		Dangling:  gcDangling{Images: []gcImage{{"d1", 150e6}, {"d2", 150e6}, {"d3", 150e6}, {"d4", 150e6}}},
		Starts:    []gcStarts{{Project: "shop", Files: 3}, {Project: "blog", Gone: true}},
		Unread:    []string{"the environments of /home/devopsy/blog: permission denied"},
	}
	if p.count() != 14 {
		t.Errorf("count %d, want 14", p.count())
	}
	var lines []string
	for _, e := range p.entries() {
		for _, l := range e.Lines {
			lines = append(lines, e.Key+": "+l)
		}
	}
	want := []string{
		"one-offs: shop-prod-web-run-1a2b (shop-prod), exited 3 days ago, 12.0 MB",
		"build cache: the server's Docker: 34 records unused for 30 days, 1.2 GB of them no image shares",
		"build cache: devopsy-blog (blog's builder): 2 records unused for 30 days, 3.0 MB of them no image shares",
		"snapshots: shop/prod 20261101120000, its release 20261020120000 gone, 300.0 MB",
		"images: shop-web:old, left by release 20261020120000 of shop-prod, 100.0 MB",
		"images: app:2, left by release 1 of shop-stage, a name only (the image has others)",
		"images: devopsy.internal/util:4, an old util image, 25.0 MB",
		"images: devopsy.internal/util:3, an old util image, a name only (the image has others)",
		"images: 4 dangling images no container uses, 600.0 MB",
		"door: shop: 3 lock files of its starts that ended",
		"door: blog: the record of its starts, no project user's any more",
		"not read: the environments of /home/devopsy/blog: permission denied: nothing of it removed",
		"total: up to 2.2 GB",
	}
	if !slices.Equal(lines, want) {
		t.Errorf("entries:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	if es := (gcPlan{Now: now}).entries(); len(es) != 0 {
		t.Errorf("nothing to remove listed: %+v", es)
	}
}

// The one-offs --gc removes: exited, of a listed environment (a deploy user's directory's
// compose name, or one under a project user's names), finished more than the age ago; never
// a created one (no finish time), a recent one, another's, or a service's container. One gone
// since the listing is none, any other failure of docker's an error.
func TestGCOneOffs(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)
	line := func(id, project, status, finished string, oneOff bool) string {
		o := "False"
		if oneOff {
			o = "True"
		}
		return `{"Id":"` + id + `","Name":"/` + id + `","SizeRw":5,"State":{"Status":"` + status + `","FinishedAt":"` + finished + `"},"Config":{"Labels":{"com.docker.compose.project":"` + project + `","com.docker.compose.oneoff":"` + o + `"}}}`
	}
	old, recent, zero := "2026-11-10T12:00:00Z", "2026-11-12T11:00:00Z", "0001-01-01T00:00:00Z"
	inspect := strings.Join([]string{
		line("deploy", "shop-prod", "exited", old, true),
		line("door", "blog-dev", "exited", old, true),
		line("recent", "shop-prod", "exited", recent, true),
		line("created", "shop-prod", "created", zero, true),
		line("other", "other-prod", "exited", old, true),
		line("extends", "blog-x-prod", "exited", old, true),
		line("service", "shop-prod", "exited", old, false),
	}, "\n")
	docker := filepath.Join(t.TempDir(), "docker")
	write(t, docker, "#!/bin/sh\ncase \"$*\" in\n  'ps -a -q --no-trunc --filter label=com.docker.compose.oneoff=True --filter status=exited') echo deploy; echo door; echo gone ;;\n  'container inspect --size --format {{json .}} deploy door gone') cat <<'EOF'\n"+inspect+"\nEOF\n    echo 'Error response from daemon: No such container: gone' >&2; exit 1 ;;\n  'container inspect --size --format {{json .}} broken') echo 'error during connect' >&2; exit 1 ;;\n  *) echo \"unexpected: $*\" >&2; exit 9 ;;\nesac\n", 0o755)
	g := &gcScope{docker: docker, now: now, ages: remote.ServerGC{Containers: 24 * time.Hour}, names: map[string]bool{"shop-prod": true},
		policies: []door.Policy{{Project: "blog", User: "devopsy-blog", Others: []string{"blog", "blog-x", "shop"}}}}
	cs, err := g.oneOffs()
	var ids []string
	for _, c := range cs {
		ids = append(ids, c.ID)
	}
	if err != nil || !slices.Equal(ids, []string{"deploy", "door"}) {
		t.Errorf("one-offs %v (%v), want deploy and door", ids, err)
	}
	if cs, err := g.inspectOneOffs([]string{"broken"}); err == nil || len(cs) != 0 {
		t.Errorf("a failure of docker's read as none: %v", cs)
	}
}

// The builders --gc goes over: the daemon's own by its records' times (docker system df), named
// for the current Docker context (docker context show), as buildx names the docker driver's
// builder, each project user's project's under the door's BUILDX_CONFIG by buildctl in its
// container, booted for the listing, one at a time, and stopped before the next boots (one
// never booted, with no container, left alone); one with nothing old and a project with no
// builder left out; one that does not read is an error, the rest listed. The removals read
// none of them here: each is pruned where it is booted, once.
//
// Not parallel: it checks that --gc takes a lock it let go at once, which a parallel test's
// fork holds until its exec.
func TestGCBuilders(t *testing.T) {
	now := time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	space := filepath.Join(dir, "space")
	df := `[{"ID":"a","Parent":"","Size":"6.06MB","LastUsedAt":"2026-09-01 10:00:00.5 +0000 UTC","InUse":"false","Shared":"false"},` +
		`{"ID":"b","Parent":"a","Size":"1kB","LastUsedAt":"","CreatedAt":"2026-09-01 10:00:00 +0000 UTC","InUse":"false","Shared":"true"},` +
		`{"ID":"c","Parent":"","Size":"1GB","LastUsedAt":"2026-11-12 10:00:00 +0000 UTC","InUse":"false","Shared":"false"}]`
	du := `[{"id":"x","inUse":false,"size":3000,"createdAt":"2026-09-01T00:00:00Z","lastUsedAt":"2026-09-02T00:00:00Z","parents":null,"shared":false}]`
	// shop's and news's builders are stopped, wiki's runs, blog's was never booted.
	ls := `{"Name":"devopsy-shop","Nodes":[{"Name":"devopsy-shop0","Status":"stopped"}]}
{"Name":"devopsy-blog","Nodes":[{"Name":"devopsy-blog0","Status":"inactive"}]}
{"Name":"devopsy-wiki","Nodes":[{"Name":"devopsy-wiki0","Status":"running"}]}
{"Name":"devopsy-news","Nodes":[{"Name":"devopsy-news0","Status":"stopped"}]}`
	log := filepath.Join(dir, "docker.log")
	docker := filepath.Join(dir, "docker")
	write(t, docker, `#!/bin/sh
case "$*" in
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":`+df+`}' ;;
  'buildx ls --format json') [ "$BUILDX_CONFIG" = '`+space+`/buildx' ] || exit 7; cat <<'EOF'
`+ls+`
EOF
  ;;
  'container inspect --format {{.HostConfig.RestartPolicy.Name}} buildx_buildkit_devopsy-blog0') exit 1 ;;
  'container inspect --format {{range .NetworkSettings.Networks}}'*|'network ls -q --no-trunc --filter '*) echo netid ;;
  'container inspect '*) ;;
  'buildx inspect --bootstrap '*) [ "$BUILDX_CONFIG" = '`+space+`/buildx' ] || exit 7; echo "$*" >>`+log+` ;;
  'ps -q '*) echo c0ffee ;;
  'stop '*) echo "$*" >>`+log+` ;;
  'exec buildx_buildkit_devopsy-shop0 buildctl du --format {{json .}}') echo "$*" >>`+log+`; echo '`+du+`' ;;
  'exec buildx_buildkit_devopsy-wiki0 buildctl du --format {{json .}}') echo "$*" >>`+log+`; echo '[]' ;;
  'exec buildx_buildkit_devopsy-news0 buildctl du --format {{json .}}') echo "$*" >>`+log+`; echo 'connection refused' >&2; exit 1 ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
`, 0o755)
	// A stopper that answers another holds the builder's stopper lock, and ends.
	stopper := filepath.Join(dir, "stopper")
	write(t, stopper, "#!/bin/sh\nprintf d >&3\n", 0o755)
	users := map[string]remote.DoorUser{}
	for _, p := range []string{"shop", "blog", "wiki", "news", "mail"} {
		users[door.UserOf(p)] = remote.DoorUser{Project: p}
	}
	g := &gcScope{docker: docker, now: now, ages: remote.ServerGC{BuildCache: 30 * 24 * time.Hour}, door: &remote.Door{Space: space, Users: users},
		mode: "list", self: stopper, timing: testBuilderTiming}
	bs, errs := g.builders()
	want := []gcBuilder{{Name: "ctx1", Records: 2, Size: 6060000}, {Name: "devopsy-shop", Project: "shop", Records: 1, Size: 3000}}
	if !slices.Equal(bs, want) {
		t.Errorf("builders %+v, want %+v", bs, want)
	}
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "the build cache of devopsy-news") || !strings.Contains(errs[0].Error(), "connection refused") {
		t.Errorf("errors %v, want news's", errs)
	}
	// Each booted, read and stopped before the next boots; the one never booted left alone.
	var calls []string
	for _, p := range []string{"news", "shop", "wiki"} {
		calls = append(calls, "buildx inspect --bootstrap devopsy-"+p, "exec buildx_buildkit_devopsy-"+p+"0 buildctl du --format {{json .}}", "stop buildx_buildkit_devopsy-"+p+"0")
	}
	if got := readString(log); got != strings.Join(calls, "\n")+"\n" {
		t.Errorf("docker was asked:\n%s\nwant:\n%s", got, strings.Join(calls, "\n"))
	}
	// The removals read no builder here: each is a candidate, pruned where it is booted once.
	os.Remove(log)
	g.mode = "remove-listed"
	bs, errs = g.builders()
	want = []gcBuilder{{Name: "ctx1", Records: 2, Size: 6060000}, {Name: "devopsy-news", Project: "news"}, {Name: "devopsy-shop", Project: "shop"}, {Name: "devopsy-wiki", Project: "wiki"}}
	if !slices.Equal(bs, want) || len(errs) != 0 || readString(log) != "" {
		t.Errorf("a removal's builders %+v, %v, asked:\n%s", bs, errs, readString(log))
	}
}

// The listed removal prunes a builder's cache only as its listing listed it: never one the
// listing did not list, nor the daemon's under another name than the listing's, its Docker
// context's, which would be another daemon's.
func TestGCOnlyBuildersAsListed(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		listed, now gcBuilder
		pruned      bool
	}{
		"another's listed":                   {gcBuilder{Name: "devopsy-wiki", Project: "wiki", Records: 3}, gcBuilder{Name: "devopsy-blog", Project: "blog"}, false},
		"listed":                             {gcBuilder{Name: "devopsy-blog", Project: "blog", Records: 3}, gcBuilder{Name: "devopsy-blog", Project: "blog", Records: 4}, true},
		"the daemon's under another context": {gcBuilder{Name: "ctx1", Records: 2}, gcBuilder{Name: "ctx2", Records: 2}, false},
		"the daemon's":                       {gcBuilder{Name: "ctx1", Records: 2}, gcBuilder{Name: "ctx1", Records: 2}, true},
	} {
		got := gcPlan{Builders: []gcBuilder{c.now}}.only(gcPlan{Builders: []gcBuilder{c.listed}})
		if pruned := got.count() > 0; pruned != c.pruned {
			t.Errorf("%s: pruned %v, want %v", name, pruned, c.pruned)
		}
	}
}

// The dangling images --gc counts are those docker image prune removes: untagged, no container
// using them.
func TestGCDangling(t *testing.T) {
	t.Parallel()
	docker := filepath.Join(t.TempDir(), "docker")
	write(t, docker, `#!/bin/sh
case "$*" in
  'image ls -q --no-trunc --filter dangling=true') echo sha256:d1; echo sha256:d2; echo sha256:d1 ;;
  'ps -aq --no-trunc') echo c1 ;;
  'container inspect --format {{.Image}} c1') echo sha256:d2 ;;
  'image inspect --format {{.Id}} {{.Size}} sha256:d1 sha256:d2') echo 'sha256:d1 1000'; echo 'sha256:d2 5' ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
`, 0o755)
	d, err := (&gcScope{docker: docker}).dangling()
	if err != nil || !slices.Equal(d.Images, []gcImage{{ID: "sha256:d1", Size: 1000}}) {
		t.Errorf("dangling %+v (%v), want d1 alone", d, err)
	}
}

// The old util images --gc removes: every tag of remote.UtilRepo but remote.UtilImage's, by
// its name, that no container uses, its size only when the image has no other name (the
// current tag's included), since then the name takes the image; never another repository's,
// the util image's name before devopsy.internal/util included, which only an upgrade left.
func TestGCOldUtil(t *testing.T) {
	t.Parallel()
	docker := filepath.Join(t.TempDir(), "docker")
	write(t, docker, `#!/bin/sh
case "$*" in
  'image ls --no-trunc --format {{.ID}} {{.Repository}}:{{.Tag}} {{.Size}}')
    echo 'sha256:u5 `+remote.UtilImage+` 25MB'; echo 'sha256:u4 devopsy.internal/util:4 24MB'
    echo 'sha256:u3 devopsy.internal/util:3 23MB'; echo 'sha256:u5 devopsy.internal/util:2 25MB'
    echo 'sha256:x devopsy.internal/util:<none> 1MB'; echo 'sha256:o devopsy-util:4 22MB'
    echo 'sha256:y devopsy.internal/util2:1 1MB' ;;
  'ps -aq --no-trunc') echo c1 ;;
  'container inspect --format {{.Image}} c1') echo sha256:u3 ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
`, 0o755)
	tags, err := (&gcScope{docker: docker}).oldUtil()
	want := []gcTag{{Ref: "devopsy.internal/util:4", ID: "sha256:u4", Last: true, Size: 24e6}, {Ref: "devopsy.internal/util:2", ID: "sha256:u5"}}
	if err != nil || !slices.Equal(tags, want) {
		t.Errorf("old util %+v (%v), want %+v", tags, err, want)
	}
}

// --gc end to end through a session that runs here: --dry-run lists with sizes and exits 3,
// removing nothing; without a terminal it asks nothing and removes nothing, naming --yes.
// The removal after an answer removes only what its listing listed, each decided again: what
// came to qualify since (a one-off, a release snapshot, a name a project's record left, an old
// util image, a dangling image) stays, and the build cache goes by the listing's cutoff. --yes removes in
// one session what it lists: the old one-off (never with -v), the daemon's old build cache by
// prune's own rule on the builder its Docker context names, the release snapshot of a release
// gone, the name a project's record left, the old util image by its name, then the dangling
// images; an environment whose
// snapshot lock is held is skipped and exits 3, its snapshot kept for the next run; a project
// user is refused before anything. A removal with something listed is the server's operation in
// its activity log: a start, the release snapshots it pruned as notes, and an end saying what
// went, counted by kind, the bytes freed and what stays; a listing and a --dry-run write nothing.
func TestGC(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"$s\"\n", 0o755)
	// What is removed is marked in state (rm-<id>, : and / as _); what came to qualify after
	// the listing shows once state/new is there: one-off c2, image shop-web:older, old util image
	// devopsy.internal/util:3, dangling d2.
	log, state := filepath.Join(tmp, "docker.log"), t.TempDir()
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
echo "$*" >>`+log+`
gone() { [ -e "`+state+`/rm-$(printf %s "$1" | tr :/ __)" ]; }
new() { [ -e "`+state+`/new" ]; }
case "$*" in
  version) ;;
  'ps -a -q --no-trunc --filter label=com.docker.compose.oneoff=True --filter status=exited') gone c1 || echo c1; new && ! gone c2 && echo c2; true ;;
  'container inspect --size --format {{json .}} '*) shift 5; rc=0
    for c; do
      if gone "$c"; then echo "No such container: $c" >&2; rc=1; continue; fi
      n=1a2b; [ "$c" = c2 ] && n=3c4d
      echo '{"Id":"'"$c"'","Name":"/shop-prod-web-run-'"$n"'","SizeRw":12000000,"State":{"Status":"exited","FinishedAt":"2026-01-01T00:00:00Z"},"Config":{"Labels":{"com.docker.compose.project":"shop-prod","com.docker.compose.oneoff":"True"}}}'
    done; exit $rc ;;
  'rm '*) touch "`+state+`/rm-$2" ;;
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[{"ID":"a","Size":"1.5MB","LastUsedAt":"2026-01-01 00:00:00 +0000 UTC","InUse":"false","Shared":"false"}]}' ;;
  'buildx prune --builder ctx1 -a -f --filter until='*) printf 'ID\tRECLAIMABLE\nTotal:\t1.5MB\n' ;;
  'image inspect --format {{.Id}} shop-web:'*) gone "$5" && { echo "Error: No such image: $5" >&2; exit 1; }; [ "$5" = shop-web:old ] && echo sha256:aaa || echo sha256:bbb ;;
  'ps -a --filter ancestor=sha256:'*) ;;
  # By name or by id (the retry's read of a recorded image), no image once its name went.
  'image inspect --format {{json .}} shop-web:old'|'image inspect --format {{json .}} sha256:aaa') gone shop-web:old && { echo "Error: No such image: $5" >&2; exit 1; }; echo '{"Id":"sha256:aaa","RepoTags":["shop-web:old"],"Size":100000000}' ;;
  'image inspect --format {{json .}} shop-web:older'|'image inspect --format {{json .}} sha256:bbb') gone shop-web:older && { echo "Error: No such image: $5" >&2; exit 1; }; echo '{"Id":"sha256:bbb","RepoTags":["shop-web:older"],"Size":100000000}' ;;
  'image rm '*) touch "`+state+`/rm-$(printf %s "$3" | tr :/ __)" ;;
  'image ls -q --no-trunc --filter dangling=true') gone sha256:d1 || echo sha256:d1; new && ! gone sha256:d2 && echo sha256:d2; true ;;
  'image ls --no-trunc --format {{.ID}} {{.Repository}}:{{.Tag}} {{.Size}}') echo 'sha256:u5 '`+remote.UtilImage+`' 25MB'
    gone devopsy.internal/util:4 || echo 'sha256:u4 devopsy.internal/util:4 24MB'; new && ! gone devopsy.internal/util:3 && echo 'sha256:u3 devopsy.internal/util:3 23MB'; true ;;
  'ps -aq --no-trunc') ;;
  'image ls --format {{.Repository}}:{{.Tag}} '*) ;;
  'image inspect --format {{.Id}} {{.Size}} '*) shift 4; for i; do echo "$i 600000000"; done ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
`, 0o755)
	// The deploy user's release root is its home, tmp: shop/prod with a release snapshot of a
	// release gone and one of its live release, shop/stage with one of a release gone, and
	// shop's record of a name left.
	for _, env := range []string{"prod", "stage"} {
		base := filepath.Join(tmp, "shop", env)
		write(t, filepath.Join(base, "releases", "20261101000000", "code", "x"), "", 0o644)
		if err := os.Symlink(filepath.Join(base, "releases", "20261101000000", "code"), filepath.Join(base, "current")); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(base, "snapshots", "20261020000001", remote.SnapshotManifest), "format\t1\nkind\trelease\nrelease\t20261001000000\n", 0o600)
		write(t, filepath.Join(base, "snapshots", "20261020000001", "data", "mnt.x.tar.zst"), strings.Repeat("x", 3000), 0o600)
	}
	write(t, filepath.Join(tmp, "shop", "prod", "snapshots", "20261102000000", remote.SnapshotManifest), "format\t1\nkind\trelease\nrelease\t20261101000000\n", 0o600)
	write(t, filepath.Join(tmp, "shop", images.LeftFile), "1700000000\tshop-prod\t20261001000000\tshop-web:old\tsha256:aaa\tin use\n", 0o644)
	// A server set up, its activity log in host.
	home, host := t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	env := []string{"DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "fakessh"), "PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + tmp, remote.HostRootEnv + "=" + host}
	exit := func(err error) int {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		return 0
	}
	run := func(args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(binary, append([]string{"@devopsy@server:", "--gc"}, args...)...)
		cmd.Dir = tmp
		cmd.Env = append([]string{"DEVOPSY_HOME=" + home}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), exit(err)
	}
	// step runs the hidden step as the deploy user, as a session runs it, stdin in.
	step := func(stdin []byte, args ...string) ([]byte, string, int) {
		t.Helper()
		cmd := exec.Command(binary, append([]string{remote.GCStepFlag}, args...)...)
		cmd.Dir = tmp
		cmd.Env = append([]string{"DEVOPSY_HOME=" + home}, env...)
		cmd.Stdin = bytes.NewReader(stdin)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		return stdout.Bytes(), stderr.String(), exit(err)
	}
	removals := func() []string {
		b, _ := os.ReadFile(log)
		var rs []string
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, "rm ") || strings.Contains(l, "prune") || strings.HasPrefix(l, "image rm ") {
				rs = append(rs, l)
			}
		}
		return rs
	}
	// pruned are the removals but the build cache's prune, and its until (0 for none).
	pruned := func() ([]string, time.Duration) {
		rs, until := removals(), time.Duration(0)
		const prune = "buildx prune --builder ctx1 -a -f --filter until="
		if i := slices.IndexFunc(rs, func(r string) bool { return strings.HasPrefix(r, prune) }); i >= 0 {
			until, _ = time.ParseDuration(strings.TrimPrefix(rs[i], prune))
			rs = slices.Delete(rs, i, i+1)
		}
		return rs, until
	}
	snap := func(env, id string) bool { return fileExists(filepath.Join(tmp, "shop", env, "snapshots", id)) }

	out, code := run("--dry-run")
	for _, want := range []string{
		"one-offs     shop-prod-web-run-1a2b (shop-prod), exited ",
		"build cache  the server's Docker: 1 record unused for 30 days, 1.5 MB of them no image shares",
		"snapshots    shop/prod 20261020000001, its release 20261001000000 gone, 3.0 kB",
		"             shop/stage 20261020000001, its release 20261001000000 gone, 3.0 kB",
		"images       shop-web:old, left by release 20261001000000 of shop-prod, 100.0 MB",
		"             devopsy.internal/util:4, an old util image, 24.0 MB",
		"             1 dangling image no container uses, 600.0 MB",
		"total        up to 737.5 MB",
		"$ devopsy @devopsy@server: --server-info",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("--dry-run: no %q in (%d):\n%s", want, code, out)
		}
	}
	if code != gcLeftWarned || strings.Contains(out, "20261102000000") || len(removals()) != 0 {
		t.Fatalf("--dry-run (%d) removed %v or listed the live release's snapshot:\n%s", code, removals(), out)
	}
	if out, code := run(); code != 1 || !strings.Contains(out, "nothing removed: no terminal to confirm it on") || !strings.Contains(out, "add --yes") || len(removals()) != 0 {
		t.Fatalf("without a terminal (%d), removed %v:\n%s", code, removals(), out)
	}

	// The listing, then what comes to qualify before the answer: a one-off, a release
	// snapshot, a name left, a dangling image. stage's snapshot lock held: its snapshot stays,
	// the run exits 3.
	listing, errs, code := step(nil, "list")
	if code != 0 {
		t.Fatalf("list (%d):\n%s", code, errs)
	}
	if ls := activityLines(t, host); len(ls) != 0 {
		t.Errorf("a listing and a --dry-run wrote %+v", ls)
	}
	write(t, filepath.Join(state, "new"), "", 0o644)
	write(t, filepath.Join(tmp, "shop", "prod", "snapshots", "20261020000002", remote.SnapshotManifest), "format\t1\nkind\trelease\nrelease\t20261002000000\n", 0o600)
	f, err := os.OpenFile(filepath.Join(tmp, "shop", images.LeftFile), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("1700000001\tshop-prod\t20261002000000\tshop-web:older\tsha256:bbb\tin use\n")
	f.Close()
	lock, err := os.OpenFile(filepath.Join(tmp, "shop", "stage", remote.SnapshotLockFile), os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	_, errs, code = step(listing, "remove-listed")
	rs, until := pruned()
	want := []string{"rm c1", "image rm shop-web:old", "image rm devopsy.internal/util:4", "image rm sha256:d1"}
	if code != gcLeftWarned || !slices.Equal(rs, want) || until < 720*time.Hour || until > 721*time.Hour ||
		snap("prod", "20261020000001") || !snap("prod", "20261020000002") || !snap("prod", "20261102000000") || !snap("stage", "20261020000001") ||
		!strings.Contains(errs, "the release snapshots of shop/stage stay") || !strings.Contains(errs, "removing snapshot shop/prod 20261020000001 (its release 20261001000000 is gone)") ||
		!strings.Contains(errs, "removed shop-web:old, left by release 20261001000000 of shop-prod") {
		t.Fatalf("the listed removal (%d) removed %v, the build cache until %s:\n%s", code, removals(), until, errs)
	}
	// Freed: the one-off, the build cache, the util image, the dangling one, shop-web:old's image
	// (its last name went), the snapshot's tars.
	ls := activityLines(t, host)
	wentWords := []string{"1 one-off", "the build cache of 1 builder", "1 release snapshot", "1 image name", "1 old util image", "1 dangling image"}
	if len(ls) != 3 || ls[0].Kind != activity.KindGC || ls[0].Phase != activity.PhaseStart || ls[0].Env != "" ||
		ls[1].Kind != activity.KindSnapshotPruned || ls[1].Env != "shop/prod" || ls[1].Snapshot != "20261020000001" || ls[1].Op != ls[0].Op ||
		ls[2].Kind != activity.KindGC || ls[2].Result != activity.ResultOK || !slices.Equal(ls[2].Changed, wentWords) ||
		ls[2].Freed != 12e6+1.5e6+24e6+600e6+100e6+3045 || ls[2].Left != 1 || !strings.HasSuffix(ls[2].Msg, "; 1 thing stays, for the next --gc") {
		t.Errorf("the listed removal's lines: %+v", ls)
	}

	// --yes: what came since goes now, stage's too once its lock is free; again, nothing.
	os.Remove(log)
	lock.Close()
	out, code = run("--yes")
	rs, until = pruned()
	want = []string{"rm c2", "image rm shop-web:older", "image rm devopsy.internal/util:3", "image rm sha256:d2"}
	if code != 0 || !slices.Equal(rs, want) || until < 720*time.Hour || until > 721*time.Hour || snap("prod", "20261020000002") || snap("stage", "20261020000001") || !snap("prod", "20261102000000") ||
		!strings.Contains(out, "removed shop-web:older, left by release 20261002000000 of shop-prod") || !strings.Contains(out, "$ devopsy @devopsy@server: --server-info") {
		t.Fatalf("--yes (%d) removed %v:\n%s", code, removals(), out)
	}
	// Its start, the two release snapshots it pruned, its end.
	if ls := activityLines(t, host); len(ls) != 7 || ls[6].Kind != activity.KindGC || ls[6].Result != activity.ResultOK || ls[6].Left != 0 {
		t.Errorf("--yes's lines: %+v", ls[3:])
	}
	if out, code := run("--yes"); code != 0 || strings.Contains(out, "rm c") {
		t.Fatalf("--yes again (%d):\n%s", code, out)
	}
	// A listing with nothing in it removes nothing, and writes nothing.
	before := len(activityLines(t, host))
	if _, errs, code := step([]byte("{}"), "remove-listed"); code != 0 || len(activityLines(t, host)) != before {
		t.Errorf("an empty listing's removal (%d) wrote %+v:\n%s", code, activityLines(t, host)[before:], errs)
	}
	// A listing that does not read removes nothing.
	if _, errs, code := step([]byte("{"), "remove-listed"); code != 1 || !strings.Contains(errs, "nothing removed") {
		t.Errorf("a listing cut short (%d):\n%s", code, errs)
	}

	// A project user is refused, naming the deploy user's command, before anything.
	write(t, filepath.Join(bin, "id"), "#!/bin/sh\necho "+remote.DoorGroup+"\n", 0o755)
	if out, code := run("--dry-run"); code != 1 || !strings.Contains(out, "is a project user, and only the server's deploy user may clean up the server") {
		t.Errorf("a project user (%d):\n%s", code, out)
	}
}

// An interrupt during a --gc's removal ends it between two removals, what is left staying for
// the next one, exit 130: its line cancelled before anything was removed, else failed after
// what it removed, said in its words.
func TestGCInterrupted(t *testing.T) {
	t.Parallel()
	for name, rm := range map[string]string{"cancelled": "exit 1", "failed": "exit 0"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tmp, bin, home, host := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
			write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
			write(t, filepath.Join(host, activity.Path), "", 0o640)
			// One old one-off, whose rm holds until hold goes, and the daemon's old build cache,
			// which an interrupt leaves.
			started, hold := filepath.Join(tmp, "rm-started"), filepath.Join(tmp, "hold")
			write(t, hold, "", 0o644)
			write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+testfile.Waits+`case "$*" in
  'ps -a -q --no-trunc --filter label=com.docker.compose.oneoff=True --filter status=exited') echo c1 ;;
  'container inspect --size --format {{json .}} c1') echo '{"Id":"c1","Name":"/shop-prod-web-run-1a2b","SizeRw":12000000,"State":{"Status":"exited","FinishedAt":"2026-01-01T00:00:00Z"},"Config":{"Labels":{"com.docker.compose.project":"shop-prod","com.docker.compose.oneoff":"True"}}}' ;;
  'rm c1') : >`+started+`; waitGone `+hold+`; `+rm+` ;;
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[{"ID":"a","Size":"1.5MB","LastUsedAt":"2026-01-01 00:00:00 +0000 UTC","InUse":"false","Shared":"false"}]}' ;;
  'buildx prune '*) echo "pruned" >`+filepath.Join(tmp, "pruned")+` ;;
  *) ;;
esac
`, 0o755)
			write(t, filepath.Join(tmp, "shop", "prod", "releases", "1", "code", "x"), "", 0o644)
			cmd := exec.Command(binary, remote.GCStepFlag, "remove")
			cmd.Dir = tmp
			cmd.Env = []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host, "DEVOPSY_VERBOSE=1"}
			log := filepath.Join(tmp, "said")
			f, err := os.Create(log)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			cmd.Stderr = f
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waitFile(t, started, "the one-off's rm", startWait, func() string { return readString(log) })
			_ = cmd.Process.Signal(syscall.SIGINT)
			// The interrupt taken before the rm ends, as one that comes during a removal is.
			waitText(t, log, "debug: interrupted by interrupt", "the interrupt taken")
			os.Remove(hold)
			_ = cmd.Wait()
			ls := activityLines(t, host)
			if code := cmd.ProcessState.ExitCode(); code != 130 || fileExists(filepath.Join(tmp, "pruned")) || len(ls) != 2 || ls[1].Result != name {
				t.Fatalf("(%d), its lines %+v:\n%s", code, ls, readString(log))
			}
			if name == "failed" && (!slices.Equal(ls[1].Changed, []string{"1 one-off"}) || ls[1].Msg != "the server's clean-up failed (its one-offs step, exit 130), after it removed 1 one-off (12.0 MB)") {
				t.Errorf("its end: %+v", ls[1])
			}
		})
	}
}

// A project user's builder's prune goes by the listing's cutoff as it stands when the prune
// runs: its boot (and the previous builder's stop, the lock's waits) comes between the start
// of the removal and the prune, and each second of it would move a cutoff taken before it past
// the listing's, removing records used after it.
func TestGCPruneCutoffCountsTheBoot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	space := filepath.Join(dir, "space")
	until := filepath.Join(dir, "until")
	docker := filepath.Join(dir, "docker")
	write(t, docker, `#!/bin/sh
case "$*" in
  'buildx inspect --bootstrap '*) sleep 2 ;;
  'buildx prune '*) echo "${8#until=}" >`+until+` ;;
esac
`, 0o755)
	stopper := filepath.Join(dir, "stopper")
	write(t, stopper, "#!/bin/sh\nprintf d >&3\n", 0o755)
	listed := time.Now()
	g := &gcScope{docker: docker, now: listed, listedAt: listed, ages: remote.ServerGC{BuildCache: time.Hour},
		door: &remote.Door{Space: space, Users: map[string]remote.DoorUser{door.UserOf("shop"): {Project: "shop"}}},
		mode: "remove-listed", self: stopper, timing: testBuilderTiming}
	g.remove(gcPlan{Builders: []gcBuilder{{Name: "devopsy-shop", Project: "shop"}}})
	got := mustDuration(t, strings.TrimSpace(readString(until)))
	// The prune ran at least the boot's 2 s after the listing: a cutoff of the listing's
	// takes at least those 2 s over the age.
	if got < time.Hour+2*time.Second {
		t.Errorf("pruned with until=%s at least 2s after the listing: past the listing's cutoff", got)
	}
}

// gcOnBuilderHelper is --gc's use of shop's builder (onBuilder) in dir's space, by dir/bin/docker,
// for a test to cut mid-boot as a session's end cuts a --gc step
// (TestGCCutMidBootLeavesTheBuilderStopped).
func gcOnBuilderHelper(dir string) {
	g := &gcScope{docker: filepath.Join(dir, "bin", "docker"), self: os.Args[0],
		door:   &remote.Door{Space: filepath.Join(dir, "space"), Users: map[string]remote.DoorUser{door.UserOf("shop"): {Project: "shop"}}},
		timing: builderTiming{lock: time.Minute, answer: 5 * time.Second, every: time.Second, bound: time.Minute, stop: 3 * time.Second}}
	_ = g.onBuilder("shop", func(*os.File) error { return nil })
	os.Exit(0)
}

// A --gc step cut while it boots a project user's builder (the session gone: its group sent
// SIGTERM, as the watcher and sshd do) leaves the builder stopped, its stopper the backstop:
// every command of --gc's on the builder holds its lock (builderCmd), as a build's compose
// does, so the stopper waits for the boot to end.
func TestGCCutMidBootLeavesTheBuilderStopped(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	space := filepath.Join(dir, "space")
	bin := filepath.Join(dir, "bin")
	booting, running, booted := filepath.Join(dir, "booting"), filepath.Join(dir, "running"), filepath.Join(dir, "booted")
	// The boot's start lands seconds after it began, as a loaded Docker's does; booted says the
	// boot is over, which the builder's stop leaves (running goes with the stop).
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
case "$*" in
  'buildx inspect --bootstrap devopsy-shop') : >`+booting+`; sleep 3; : >`+running+`; : >`+booted+` ;;
  'ps -q --filter name=^/buildx_buildkit_devopsy-shop0$ --filter status=running') if [ -e `+running+` ]; then echo c0ffee; fi ;;
  'stop buildx_buildkit_devopsy-shop0') rm -f `+running+` ;;
  'network ls -q --no-trunc --filter name=^devopsy-shop-build$') echo netid ;;
  *) exit 9 ;;
esac
`, 0o755)
	c := exec.Command(os.Args[0])
	c.Env = []string{"DEVOPSY_TEST_GC_ON_BUILDER=" + dir, "PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "DEVOPSY_HOME=" + doorHome(dir)}
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, booting, "--gc's boot of the builder", startWait, func() string { return "" })
	_ = syscall.Kill(-c.Process.Pid, syscall.SIGTERM)
	_ = c.Wait()
	waitFile(t, booted, "the boot's end", startWait, func() string { return "" })
	waitStoppersGone(t, space, "shop")
	if _, err := os.Stat(running); err == nil {
		t.Error("a --gc cut mid-boot left the builder running with no stopper")
	}
}

// --gc lists a project's lock files below its counter, and its removal sweeps those no start
// holds, keeping one a start holds and the counter's own. It lists the whole record of a
// project no project user that exists is of (an entry or a door: users: line, a bump racing a
// destroy's last step making it again), and removes it when that is still so then, decided
// from the project users, never from the live users' list, which leaves out a user with no id:
// a user made before ids keeps its record, a start's lock file in it held.
func TestGCSweepsEndedStarts(t *testing.T) {
	t.Parallel()
	doorDir := filepath.Join(t.TempDir(), "door")
	users := map[string]remote.DoorUser{"devopsy-shop": {Project: "shop"}, "devopsy-old": {Project: "old"}}
	g := &gcScope{gens: generations{doorDir: doorDir, read: func() (*remote.Door, error) { return &remote.Door{Users: users}, nil }}}
	write(t, door.LiveUsersOf(doorDir), "devopsy-shop shop 00000000000000aa\n", 0o600)
	for _, project := range []string{"blog", "news", "old"} {
		write(t, door.GenerationCounterOf(doorDir, project), "2\n", 0o600)
		write(t, door.GenerationLockOf(doorDir, project, 1), "", 0o600)
	}
	write(t, door.GenerationCounterOf(doorDir, "shop"), "3\n", 0o600)
	for _, n := range []uint64{0, 1, 2, 3} {
		write(t, door.GenerationLockOf(doorDir, "shop", n), "", 0o600)
	}
	for _, held := range []string{door.GenerationLockOf(doorDir, "shop", 1), door.GenerationLockOf(doorDir, "old", 2)} {
		l, err := pathlock.Take(held, "", syscall.LOCK_SH, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
	}
	if drained, err := g.gens.drained(); err != nil || drained["shop"] != 3 {
		t.Errorf("listed %v (%v), want shop's 3 below its counter", drained, err)
	}
	if gone, err := g.gens.gone(); err != nil || !slices.Equal(gone, []string{"blog", "news"}) {
		t.Errorf("listed %v gone (%v), want blog and news", gone, err)
	}
	// news is a project user's again by the removal: kept, as old, listed gone by a listing
	// that read the live users' list.
	users["devopsy-news"] = remote.DoorUser{Project: "news"}
	if code := g.remove(gcPlan{Starts: []gcStarts{{Project: "shop", Files: 3}, {Project: "blog", Gone: true}, {Project: "news", Gone: true}, {Project: "old", Gone: true}}}); code != 0 {
		t.Errorf("the removal: exit %d", code)
	}
	if fileExists(door.GenerationsOf(doorDir, "blog")) || !fileExists(door.GenerationCounterOf(doorDir, "news")) || !fileExists(door.GenerationLockOf(doorDir, "old", 2)) {
		t.Errorf("blog's record there: %v, news' gone: %v, old's held lock file gone: %v", fileExists(door.GenerationsOf(doorDir, "blog")),
			!fileExists(door.GenerationCounterOf(doorDir, "news")), !fileExists(door.GenerationLockOf(doorDir, "old", 2)))
	}
	for n, want := range map[uint64]bool{0: false, 1: true, 2: false, 3: true} {
		if fileExists(door.GenerationLockOf(doorDir, "shop", n)) != want {
			t.Errorf("lock file %d there: %v, want %v", n, !want, want)
		}
	}
}

// --gc's listing says why it could not judge a release snapshot: goneSnapshots' Failure with
// its cause (the Lstat's permission denied), which any text of a Failure keeps.
func TestGCUnreadSnapshotsSayWhy(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root reads a directory with no permissions")
	}
	root := t.TempDir()
	base := filepath.Join(root, "shop", "prod")
	write(t, filepath.Join(base, "snapshots", "20261025000001", remote.SnapshotManifest), "format\t1\nkind\trelease\nrelease\t20261024000001\n", 0o600)
	rels := filepath.Join(base, "releases")
	if err := os.MkdirAll(filepath.Join(rels, "20261024000001"), 0o755); err != nil {
		t.Fatal(err)
	}
	// releases cannot be searched: whether a release is there does not read.
	if err := os.Chmod(rels, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(rels, 0o755) })
	g := &gcScope{docker: "true", root: root, counts: true}
	p := g.find()
	var line string
	for _, u := range p.Unread {
		if strings.HasPrefix(u, "the release snapshots of shop/prod") {
			line = u
		}
	}
	if line == "" {
		t.Fatalf("no unread line for shop/prod's release snapshots: %q", p.Unread)
	}
	if !strings.Contains(line, "permission denied") {
		t.Errorf("the unread line says no reason: %q", line)
	}
}

// A builder whose prune removed nothing (its cache used again since the listing, BuildKit's
// Total: 0B) is none removed: with nothing else, the removal writes nothing.
func TestGCPruneThatRemovedNothingWritesNothing(t *testing.T) {
	t.Parallel()
	tmp, bin, home, host := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	// The daemon's build cache old at the listing; by the prune a build used it again, so
	// BuildKit removes nothing and says so.
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
case "$*" in
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[{"ID":"a","Size":"1.5MB","LastUsedAt":"2026-01-01 00:00:00 +0000 UTC","InUse":"false","Shared":"false"}]}' ;;
  'buildx prune '*) printf 'Total:\t0B\n' ;;
  *) ;;
esac
`, 0o755)
	write(t, filepath.Join(tmp, "shop", "prod", "releases", "1", "code", "x"), "", 0o644)
	cmd := exec.Command(binary, remote.GCStepFlag, "remove")
	cmd.Dir = tmp
	cmd.Env = []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if !strings.Contains(string(out), "0 B removed, as Docker counts it") {
		t.Fatalf("no prune:\n%s", out)
	}
	if ls := activityLines(t, host); len(ls) != 0 {
		t.Errorf("a prune that removed nothing wrote %+v", ls)
	}
}

// A listed release snapshot gone by its turn (another's prune, here as the one-off's rm runs)
// is not counted as staying: the end says nothing stays, and the exit is 0.
func TestGCSnapshotGoneMeanwhileIsNotLeft(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin, home, host := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	// shop/prod with a release snapshot of a release gone, and one old one-off: its rm, which
	// comes before the snapshots' turn, is when the snapshot's own environment prunes it.
	base := filepath.Join(tmp, "shop", "prod")
	write(t, filepath.Join(base, "releases", "20261101000000", "code", "x"), "", 0o644)
	if err := os.Symlink(filepath.Join(base, "releases", "20261101000000", "code"), filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(base, "snapshots", "20261020000001")
	write(t, filepath.Join(snapshot, remote.SnapshotManifest), "format\t1\nkind\trelease\nrelease\t20261001000000\n", 0o600)
	write(t, filepath.Join(snapshot, "data", "mnt.x.tar.zst"), strings.Repeat("x", 3000), 0o600)
	removed := filepath.Join(tmp, "c1-removed")
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
case "$*" in
  'ps -a -q --no-trunc --filter label=com.docker.compose.oneoff=True --filter status=exited') [ -e `+removed+` ] || echo c1 ;;
  'container inspect --size --format {{json .}} c1') echo '{"Id":"c1","Name":"/shop-prod-web-run-1a2b","SizeRw":12000000,"State":{"Status":"exited","FinishedAt":"2026-01-01T00:00:00Z"},"Config":{"Labels":{"com.docker.compose.project":"shop-prod","com.docker.compose.oneoff":"True"}}}' ;;
  'rm c1') rm -rf `+snapshot+`; : >`+removed+` ;;
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[]}' ;;
  *) ;;
esac
`, 0o755)
	cmd := exec.Command(binary, remote.GCStepFlag, "remove")
	cmd.Dir = tmp
	cmd.Env = []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}
	out, _ := cmd.CombinedOutput()
	code, ls := cmd.ProcessState.ExitCode(), activityLines(t, host)
	// The setup holds: the snapshot was listed, the one-off went, and its rm took the snapshot.
	if len(ls) != 2 || ls[1].Kind != activity.KindGC || ls[1].Result != activity.ResultOK || !slices.Equal(ls[1].Changed, []string{"1 one-off"}) || fileExists(snapshot) {
		t.Fatalf("(%d) its lines %+v, the snapshot there %v:\n%s", code, ls, fileExists(snapshot), out)
	}
	if code != 0 || ls[1].Left != 0 {
		t.Errorf("a listed snapshot gone by its turn counts as left: exit %d, left %d, %q:\n%s", code, ls[1].Left, ls[1].Msg, out)
	}
}

// A --gc --yes on a clean server writes nothing, a project user's builder booted once
// included: read where it is booted, with nothing old, nothing of it goes and nothing stays.
func TestGCOnACleanServerWithABuilderWritesNothing(t *testing.T) {
	t.Parallel()
	tmp, bin, home, host, space := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	// shop's project user, its builder booted once and stopped, with nothing in its cache.
	write(t, filepath.Join(home, remote.ConfigFile), "door:\n  space: "+space+"\n", 0o600)
	write(t, filepath.Join(home, "door", "users", door.UserOf("shop")+".yaml"), "project: shop\n", 0o600)
	log := filepath.Join(tmp, "docker.log")
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
echo "$*" >>`+log+`
case "$*" in
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[]}' ;;
  'buildx ls --format json') echo '{"Name":"devopsy-shop","Nodes":[{"Name":"devopsy-shop0","Status":"stopped"}]}' ;;
  'container inspect --format {{range .NetworkSettings.Networks}}'*|'network ls -q --no-trunc --filter '*) echo netid ;;
  'exec buildx_buildkit_devopsy-shop0 buildctl du --format {{json .}}') echo '[]' ;;
  *) ;;
esac
`, 0o755)
	cmd := exec.Command(binary, remote.GCStepFlag, "remove")
	cmd.Dir = tmp
	cmd.Env = []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}
	out, _ := cmd.CombinedOutput()
	// The builder's stopper, which --gc started for its read, ends once the builder is free:
	// awaited, so the test leaves no process.
	idle, err := os.OpenFile(door.BuilderIdleLockOf(space, "shop"), os.O_RDONLY, 0)
	if err == nil {
		defer idle.Close()
		for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
			if ok, err := tryFlock(idle, syscall.LOCK_EX); ok || err != nil {
				break
			}
			if time.Since(start) > startWait {
				t.Fatalf("the builder's stopper never ended:\n%s", readString(log))
			}
		}
	}
	// The setup holds: the builder was read where it was booted, and nothing was pruned.
	calls := readString(log)
	if code := cmd.ProcessState.ExitCode(); code != 0 || !strings.Contains(calls, "buildctl du") || strings.Contains(calls, "prune") {
		t.Fatalf("(%d) docker was asked:\n%s\n%s", code, calls, out)
	}
	if ls := activityLines(t, host); len(ls) != 0 {
		t.Errorf("a --gc with nothing to remove wrote %d lines, the last %q:\n%s", len(ls), ls[len(ls)-1].Msg, out)
	}
}

// A --gc whose first thing gone is a release snapshot starts before that snapshot's pruned note,
// so the view shows the note under the --gc that pruned it.
func TestGCOwnsTheSnapshotItPrunesFirst(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin, home, host := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	// Nothing on Docker to remove: the release snapshot is the first and only thing that goes.
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
case "$*" in
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[]}' ;;
  *) ;;
esac
`, 0o755)
	base := filepath.Join(tmp, "shop", "prod")
	write(t, filepath.Join(base, "releases", "20261101000000", "code", "x"), "", 0o644)
	if err := os.Symlink(filepath.Join(base, "releases", "20261101000000", "code"), filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(base, "snapshots", "20261020000001")
	write(t, filepath.Join(snap, remote.SnapshotManifest), "format\t1\nkind\trelease\nrelease\t20261001000000\n", 0o600)
	write(t, filepath.Join(snap, "data", "mnt.x.tar.zst"), strings.Repeat("x", 3000), 0o600)
	cmd := exec.Command(binary, remote.GCStepFlag, "remove")
	cmd.Dir = tmp
	cmd.Env = []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}
	if out, err := cmd.CombinedOutput(); err != nil || fileExists(snap) {
		t.Fatalf("the removal (%v) left the snapshot %v:\n%s", err, fileExists(snap), out)
	}
	var rows []string
	for _, op := range activityOps(activityEntries(readString(filepath.Join(host, activity.Path)))) {
		c := op.cells(time.UTC)
		row := c[1] + " " + c[2] + " " + c[3]
		for _, n := range op.notes {
			row += " +" + n.Line.Kind
		}
		rows = append(rows, row)
	}
	if want := []string{"(server) gc ok +" + activity.KindSnapshotPruned}; !slices.Equal(rows, want) {
		t.Errorf("the view's rows %q, want %q; the lines:\n%s", rows, want, readString(filepath.Join(host, activity.Path)))
	}
}

// A --gc that removes nothing and warns that something stays (the one-offs unread) writes its
// line, how many things stay in it.
func TestGCThatOnlyWarnsWritesItsLine(t *testing.T) {
	t.Parallel()
	tmp, bin, home, host := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	// The one-offs do not read; nothing else is there to remove.
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
case "$*" in
  'ps -a -q --no-trunc --filter label=com.docker.compose.oneoff=True --filter status=exited') echo "error during connect" >&2; exit 1 ;;
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[]}' ;;
  *) ;;
esac
`, 0o755)
	write(t, filepath.Join(tmp, "shop", "prod", "releases", "1", "code", "x"), "", 0o644)
	cmd := exec.Command(binary, remote.GCStepFlag, "remove")
	cmd.Dir = tmp
	cmd.Env = []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}
	out, _ := cmd.CombinedOutput()
	if code := cmd.ProcessState.ExitCode(); code != gcLeftWarned || !strings.Contains(string(out), "the one-off containers") {
		t.Fatalf("the removal (%d) warned of no one-offs left:\n%s", code, out)
	}
	ls := activityLines(t, host)
	if len(ls) != 2 || ls[1].Kind != activity.KindGC || ls[1].Result != activity.ResultOK || ls[1].Left != 1 {
		t.Errorf("a removal that warned that 1 thing stays wrote %+v", ls)
	}
}

// A --gc killed among its images (a reboot, a KILL) leaves a record naming each image that
// went before the kill: each is counted as it goes, never a batch at its end.
func TestGCCutAmongItsImagesNamesThoseThatWent(t *testing.T) {
	t.Parallel()
	tmp, bin, home, host, state := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	// Two dangling images, nothing else: the first's rm goes, the second's holds until hold goes.
	started, hold := filepath.Join(state, "rm-started"), filepath.Join(state, "hold")
	write(t, hold, "", 0o644)
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+testfile.Waits+`gone() { [ -e "`+state+`/rm-$1" ]; }
case "$*" in
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[]}' ;;
  'image ls -q --no-trunc --filter dangling=true') gone d1 || echo sha256:d1; gone d2 || echo sha256:d2; true ;;
  'image inspect --format {{.Id}} {{.Size}} '*) shift 4; for i; do echo "$i 1000"; done ;;
  'image rm sha256:d1') : >`+state+`/rm-d1 ;;
  'image rm sha256:d2') : >`+started+`; waitGone `+hold+`; : >`+state+`/rm-d2 ;;
  *) ;;
esac
`, 0o755)
	env := []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}
	said := filepath.Join(t.TempDir(), "said")
	f, err := os.Create(said)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.Command(binary, remote.GCStepFlag, "remove")
	cmd.Dir, cmd.Env, cmd.Stderr = tmp, env, f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	waitFile(t, started, "the second dangling image's rm", startWait, func() string { return readString(said) })
	if !fileExists(filepath.Join(state, "rm-d1")) {
		t.Fatalf("the first dangling image did not go:\n%s", readString(said))
	}
	// Killed as a reboot ends it, once the first image went.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	os.Remove(hold)
	// The next sweep ends its record as cut, as the next server operation's start does.
	if out, code := activityWrite(t, env, "sweep", t.TempDir()); code != 0 {
		t.Fatalf("the sweep (%d):\n%s", code, out)
	}
	var ends []activity.Line
	for _, l := range activityLines(t, host) {
		if l.Kind == activity.KindGC && l.Phase == activity.PhaseEnd {
			ends = append(ends, l)
		}
	}
	if len(ends) != 1 || ends[0].Result != activity.ResultCut {
		t.Fatalf("the --gc's ends %+v:\n%s", ends, readString(said))
	}
	if !slices.Equal(ends[0].Changed, []string{"1 dangling image"}) || ends[0].Freed != 1000 {
		t.Errorf("a --gc killed once a dangling image went is cut with changed %q, freed %d: %q", ends[0].Changed, ends[0].Freed, ends[0].Msg)
	}
}

// A --gc whose last removal (a builder's prune) fails as the interrupt comes (a Ctrl-C at a
// terminal on the server and a session's TERM both reach its docker) is interrupted, exit 130,
// never a thing that stays: with build cache alone it writes nothing, and after a one-off went
// it ends failed with what went.
func TestGCInterruptedInItsLastPruneIsInterrupted(t *testing.T) {
	t.Parallel()
	for name, oneOff := range map[string]string{activity.ResultCancelled: "", activity.ResultFailed: "echo c1"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tmp, bin, home, host := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
			write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
			write(t, filepath.Join(host, activity.Path), "", 0o640)
			// The daemon's old build cache, whose prune holds until hold goes and then fails, as
			// one its signal ended does; in the failed case one old one-off goes before it.
			started, hold := filepath.Join(tmp, "prune-started"), filepath.Join(tmp, "hold")
			write(t, hold, "", 0o644)
			write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+testfile.Waits+`case "$*" in
  'ps -a -q --no-trunc --filter label=com.docker.compose.oneoff=True --filter status=exited') `+oneOff+` ;;
  'container inspect --size --format {{json .}} c1') echo '{"Id":"c1","Name":"/shop-prod-web-run-1a2b","SizeRw":12000000,"State":{"Status":"exited","FinishedAt":"2026-01-01T00:00:00Z"},"Config":{"Labels":{"com.docker.compose.project":"shop-prod","com.docker.compose.oneoff":"True"}}}' ;;
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[{"ID":"a","Size":"1.5MB","LastUsedAt":"2026-01-01 00:00:00 +0000 UTC","InUse":"false","Shared":"false"}]}' ;;
  'buildx prune '*) : >`+started+`; waitGone `+hold+`; echo "signal: interrupt" >&2; exit 1 ;;
  *) ;;
esac
`, 0o755)
			write(t, filepath.Join(tmp, "shop", "prod", "releases", "1", "code", "x"), "", 0o644)
			cmd := exec.Command(binary, remote.GCStepFlag, "remove")
			cmd.Dir = tmp
			cmd.Env = []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host, "DEVOPSY_VERBOSE=1"}
			log := filepath.Join(tmp, "said")
			f, err := os.Create(log)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			cmd.Stderr = f
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			// Ended already, but where the test stops before its end.
			defer func() { _ = cmd.Process.Kill() }()
			waitFile(t, started, "the build cache's prune", startWait, func() string { return readString(log) })
			_ = cmd.Process.Signal(syscall.SIGINT)
			// The interrupt taken before the prune ends, as one that comes during a removal is.
			waitText(t, log, "debug: interrupted by interrupt", "the interrupt taken")
			os.Remove(hold)
			_ = cmd.Wait()
			code, ls := cmd.ProcessState.ExitCode(), activityLines(t, host)
			if code != 130 {
				t.Errorf("a --gc interrupted in its last prune, which failed as the interrupt came, exits %d, want 130, an interrupt's; its lines %+v:\n%s", code, ls, readString(log))
			}
			for _, l := range ls {
				if l.Phase == activity.PhaseEnd && l.Result == activity.ResultOK {
					t.Errorf("a --gc interrupted in its last prune ends ok: %q", l.Msg)
				}
			}
			// What went before the interrupt is in its end, failed in the build cache's step: a Go
			// operation's own end, unformed, so its step is gc's word though no Steps lists it.
			if name == activity.ResultFailed && (len(ls) != 2 || ls[1].Result != activity.ResultFailed || !slices.Equal(ls[1].Changed, []string{"1 one-off"}) || ls[1].Step != "build-cache") {
				t.Errorf("its lines, want a start and an end failed after 1 one-off: %+v", ls)
			}
		})
	}
}
