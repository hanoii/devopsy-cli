package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// SyncServices reads compose's configuration: data and stop from the
// labels, binds under mnt as their top-level entries, profile services
// included, depends_on and the restart policy. Labels it refuses are a
// check's refusal (report.Refusal), what it could not read (no project,
// compose failing) no refusal.
//
// Not parallel: it sets ComposeConfig.
func TestSyncServices(t *testing.T) {
	root := project(t, "app", map[string]string{"compose.yaml": minimalCompose})
	dot := filepath.Join(root, ProjectDirName)
	// On servers mnt is a link to shared/mnt, which compose may resolve.
	shared := filepath.Join(filepath.Dir(root), "shared", "mnt")
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shared, filepath.Join(dot, "mnt")); err != nil {
		t.Fatal(err)
	}
	resolved, _ := filepath.EvalSymlinks(shared)
	bind := func(src string) map[string]string {
		return map[string]string{"type": "bind", "source": src, "target": "/x"}
	}
	// Named volumes by their key: the environment's own as compose names
	// them (<project>_<key>), an external one only on a service without
	// data.
	config := map[string]any{"name": "app", "volumes": map[string]any{
		"dbdata": map[string]any{"name": "app_dbdata", "driver": "local", "driver_opts": map[string]string{"type": "tmpfs"}, "labels": map[string]string{"x": "1"}},
		"cache":  map[string]any{"name": "app_cache"},
		"shared": map[string]any{"name": "shared", "external": true},
	}, "services": map[string]any{
		"app": map[string]any{
			"labels":     map[string]string{DataLabel: "true", images.DataVersionLabel: "any", DataStopLabel: "import", DataExcludeLabel: "logs, cache", DataCopyReflinkLabel: "true"},
			"volumes":    []any{bind(dot + "/mnt/storage/files"), bind(dot + "/mnt/logs"), bind("/etc/hosts"), map[string]string{"type": "volume", "source": "cache"}},
			"depends_on": map[string]any{"database": map[string]any{"condition": "service_healthy"}},
			"restart":    "always",
		},
		"database": map[string]any{
			"labels":  map[string]string{DataLabel: "true", images.DataVersionLabel: "11.8", DataCopyLabel: "custom", DataStopLabel: "never", DataCopyReflinkLabel: "true"},
			"volumes": []any{bind(dot + "/mnt/database"), map[string]string{"type": "volume", "source": "dbdata"}, map[string]string{"type": "volume", "source": ""}},
		},
		"goaccess": map[string]any{"profiles": []string{"tools"}, "labels": map[string]string{DataLabel: "true", images.DataVersionLabel: "1.2.3"}, "volumes": []any{bind(resolved + "/report")}},
		// Data no copy carries: own (from a variable) is never, its
		// entries are still its own.
		"kept": map[string]any{"labels": map[string]string{DataLabel: "true", images.DataVersionLabel: "any", DataCopyLabel: "none", DataStopLabel: "own"}, "volumes": []any{bind(dot + "/mnt/kept")}},
		// A copy label without data is ignored, not an error.
		"mntnot": map[string]any{"labels": map[string]string{DataCopyLabel: "pipe", DataCopyReflinkLabel: "yes", images.DataVersionLabel: "nonsense"}, "volumes": []any{bind(dot + "/mntx/a"), map[string]string{"type": "volume", "source": "shared"}}},
		// false: no data, its own (from a variable) ignored, and its
		// exclude.
		"plain":  map[string]any{"labels": map[string]string{DataLabel: "false", DataStopLabel: "own", DataExcludeLabel: "a/b"}, "volumes": []any{bind(dot + "/mnt/plain")}},
		"search": map[string]any{"labels": map[string]string{DataLabel: "true", images.DataVersionLabel: "16", DataCopyLabel: "custom", DataStopLabel: "own"}, "volumes": []any{bind(dot + "/mnt/index")}, "depends_on": map[string]any{"database": map[string]any{}}},
		// No data and a stop: an app without data of its own.
		"worker": map[string]any{"labels": map[string]string{DataStopLabel: "always"}},
	}}
	out, _ := json.Marshal(config)
	var gotEnv []string
	old := ComposeConfig
	defer func() { ComposeConfig = old }()
	ComposeConfig = func(cwd string, environ []string) ([]byte, error) { gotEnv = environ; return out, nil }

	dir, services, err := SyncServices(root, []string{"A=1"})
	if err != nil || dir != dot || len(gotEnv) != 1 {
		t.Fatalf("%v %s %v", err, dir, gotEnv)
	}
	for name, c := range map[string]struct {
		cwd     string
		config  func(string, []string) ([]byte, error)
		refusal bool
	}{
		"labels": {root, func(string, []string) ([]byte, error) {
			return []byte(`{"services":{"x":{"labels":{"devopsy.data":"pause"}}}}`), nil
		}, true},
		"compose":    {root, func(string, []string) ([]byte, error) { return nil, ErrComposeConfig }, false},
		"no project": {t.TempDir(), ComposeConfig, false},
	} {
		was := ComposeConfig
		ComposeConfig = c.config
		_, _, err := SyncServices(c.cwd, nil)
		ComposeConfig = was
		if err == nil || errors.As(err, new(*report.Refusal)) != c.refusal {
			t.Errorf("%s: %v, a refusal %v, want %v", name, err, errors.As(err, new(*report.Refusal)), c.refusal)
		}
	}
	want := []SyncService{
		// logs excluded by its label.
		{Name: "app", Copy: CopyVolumes, Stop: StopImport, StopLabeled: true, Dirs: []string{"storage"}, HasData: true, Version: "any", DependsOn: []string{"database"}, Restart: "always"},
		{Name: "database", Copy: CopyCustom, Stop: StopNever, StopLabeled: true, Dirs: []string{"database"}, HasData: true, Version: "11.8"},
		{Name: "goaccess", Copy: CopyVolumes, Stop: StopNever, Dirs: []string{"report"}, HasData: true, Version: "1.2.3", Profiles: []string{"tools"}},
		{Name: "kept", Copy: CopyNone, Stop: StopNever, StopLabeled: true, Dirs: []string{"kept"}, HasData: true, Version: "any"},
		{Name: "mntnot", Copy: CopyNone, Stop: StopNever},
		{Name: "plain", Copy: CopyNone, Stop: StopNever, StopLabeled: true, Dirs: []string{"plain"}},
		{Name: "search", Copy: CopyCustom, Stop: StopOwn, StopLabeled: true, Dirs: []string{"index"}, HasData: true, Version: "16", DependsOn: []string{"database"}},
		{Name: "worker", Copy: CopyNone, Stop: StopAlways, StopLabeled: true},
	}
	if len(services) != len(want) {
		t.Fatalf("services: %+v", services)
	}
	for i, s := range services {
		w := want[i]
		if s.Name != w.Name || s.Copy != w.Copy || s.Stop != w.Stop || s.StopLabeled != w.StopLabeled || s.HasData != w.HasData || s.Version != w.Version || s.Restart != w.Restart || strings.Join(s.Dirs, ",") != strings.Join(w.Dirs, ",") || strings.Join(s.DependsOn, ",") != strings.Join(w.DependsOn, ",") || strings.Join(s.Profiles, ",") != strings.Join(w.Profiles, ",") {
			t.Errorf("%d: %+v, want %+v", i, s, w)
		}
	}
	// The reflink label on a volumes copy only: a custom one's, and one
	// without data, ignored.
	for _, s := range services {
		if s.Reflink != (s.Name == "app") {
			t.Errorf("%s: reflink %v", s.Name, s.Reflink)
		}
	}
	for v, want := range map[string]string{"": "devopsy.data.copy.reflink is empty: true or false", "yes": "devopsy.data.copy.reflink=yes: true or false"} {
		if _, err := parseSyncServices([]byte(`{"services":{"x":{"labels":{"devopsy.data":"true","devopsy.data.version":"any","devopsy.data.copy.reflink":"`+v+`"}}}}`), dot); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("reflink %q: %v", v, err)
		}
	}
	// The version label, required with data: a version of dotted numbers
	// or any; empty or anything else refused (the missing label's lines:
	// TestDataVersionMissing).
	for labels, want := range map[string][]string{
		`"image":"postgres:16","labels":{"devopsy.data":"true","devopsy.data.version":""}`:    {"service x: devopsy.data.version is empty: a version like 16, or any"},
		`"image":"postgres:16","labels":{"devopsy.data":"true","devopsy.data.version":"v16"}`: {"service x: devopsy.data.version=v16: a version of dotted numbers like 16, or any"},
		`"labels":{"devopsy.data":"true","devopsy.data.version":"16."}`:                       {"devopsy.data.version=16.:"},
		`"labels":{"devopsy.data":"true","devopsy.data.version":"false"}`:                     {"devopsy.data.version=false:"},
	} {
		_, err := parseSyncServices([]byte(`{"services":{"x":{`+labels+`}}}`), dot)
		got := ""
		if err != nil {
			got = strings.Join(append([]string{err.Error()}, report.Details(err)...), "\n")
		}
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q, want %q", labels, got, w)
			}
		}
	}
	// Volumes: cache excluded by app's label, dbdata the database's with
	// what Docker makes it with, an anonymous one none, shared kept on a
	// service without data.
	vols := map[string]string{}
	for _, s := range services {
		vols[s.Name] = strings.Join(VolumeKeys(s.Volumes), ",")
	}
	if vols["app"] != "" || vols["database"] != "dbdata" || vols["mntnot"] != "shared" {
		t.Errorf("volumes: %v", vols)
	}
	if db, _ := SyncFind(services, "database"); db.Volumes[0].Name != "app_dbdata" || db.Volumes[0].Driver != "local" || db.Volumes[0].Opts["type"] != "tmpfs" || db.Volumes[0].Labels["x"] != "1" {
		t.Errorf("dbdata: %+v", db.Volumes[0])
	}
	if a, _ := SyncFind(services, "app"); !slices.Contains(a.Excluded, "cache") || strings.Join(a.OutsideBinds, ",") != resolvePath("/etc/hosts") {
		t.Errorf("app's excluded %v, its writable binds from outside the project %v", a.Excluded, a.OutsideBinds)
	}
	if got := strings.Join(SyncVolumes(services), ","); got != "" {
		t.Errorf("custom and excluded volumes are not rsynced: %s", got)
	}
	// A service in a profile is up only with it (COMPOSE_PROFILES).
	goaccess, _ := SyncFind(services, "goaccess")
	app, _ := SyncFind(services, "app")
	for profiles, want := range map[string]bool{"": false, "web": false, "web, tools": true, "*": true} {
		if goaccess.Active(profiles) != want || !app.Active(profiles) {
			t.Errorf("active with %q: goaccess %v, app %v", profiles, goaccess.Active(profiles), app.Active(profiles))
		}
	}
	if got := strings.Join(SyncDirs(services), ","); got != "report,storage" {
		t.Errorf("dirs, custom, none and excluded left out: %s", got)
	}
	if got := strings.Join(DataVolumesServices(services), ","); got != "app,goaccess" {
		t.Errorf("mnt: %s", got)
	}
	if s, ok := SyncFind(services, "search"); !ok || s.Copy != CopyCustom {
		t.Errorf("find: %+v %v", s, ok)
	}
	mnt, stream, stop := DataLists(services, []string{"worker", "app"})
	if mnt != "app goaccess" || stream != "database search" || stop != "worker app" {
		t.Errorf("lists: %q %q %q", mnt, stream, stop)
	}

	// mnt whole is no entry: refused as a service with data's, ignored on
	// one without data (a read-only tool).
	whole := `"volumes":[{"type":"bind","source":"` + dot + `/mnt"}]`
	if _, err := parseSyncServices([]byte(`{"services":{"x":{"labels":{"devopsy.data":"true","devopsy.data.version":"any"},`+whole+`}}}`), dot); err == nil || !strings.Contains(err.Error(), "service x: devopsy.data=true mounts ./mnt whole: mount its entries (./mnt/<name>)") {
		t.Errorf("mnt whole as data: %v", err)
	}
	if got, err := parseSyncServices([]byte(`{"services":{"x":{`+whole+`}}}`), dot); err != nil || len(got[0].Dirs) != 0 {
		t.Errorf("mnt whole without data: %+v %v", got, err)
	}
	// An entry with whitespace in its name would split in the lists and
	// modules that name it: refused on a service with data, whatever its
	// copy (a snapshot lists its entries too), fine without data.
	spaced := `"volumes":[{"type":"bind","source":"` + dot + `/mnt/my files"}]`
	if _, err := parseSyncServices([]byte(`{"services":{"x":{"labels":{"devopsy.data":"true","devopsy.data.version":"any"},`+spaced+`}}}`), dot); err == nil || !strings.Contains(err.Error(), "service x: ./mnt/my files: an entry of mnt a copy carries cannot have whitespace") {
		t.Errorf("an entry with a space: %v", err)
	}
	if _, err := parseSyncServices([]byte(`{"services":{"x":{"labels":{"devopsy.data":"true","devopsy.data.version":"any","devopsy.data.copy":"custom"},`+spaced+`}}}`), dot); err == nil {
		t.Errorf("an entry with a space on a custom service: %v", err)
	}
	if _, err := parseSyncServices([]byte(`{"services":{"x":{"labels":{"devopsy.data":"false"},`+spaced+`}}}`), dot); err != nil {
		t.Errorf("an entry with a space without data: %v", err)
	}

	// A volume on a service with data must be the environment's own, and
	// never named like an entry of mnt a service with data mounts.
	vol := func(top, mount string) string {
		return `{"name":"app","volumes":{` + top + `},"services":{"db":{"labels":{"devopsy.data":"true","devopsy.data.version":"any"},"volumes":[{"type":"volume","source":"v"}` + mount + `]}}}`
	}
	for config, want := range map[string]string{
		vol(`"v":{"name":"v","external":true}`, ""):                              "service db: devopsy.data=true mounts the volume v, which is external: a copy into it would write another project's data, or every environment's",
		vol(`"v":{"name":"fixed"}`, ""):                                          "mounts the volume v, which is named fixed",
		vol(`"v":{"name":"app_v"}`, `,{"type":"bind","source":"`+dot+`/mnt/v"}`): "service db: the volume v is named like the entry ./mnt/v db mounts: a copy carries both by that name",
	} {
		if _, err := parseSyncServices([]byte(config), dot); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", config, err)
		}
	}
	if got, err := parseSyncServices([]byte(vol(`"v":{"name":"app_v"}`, "")), dot); err != nil || strings.Join(SyncVolumes(got), ",") != "v" {
		t.Errorf("a volume of a service with data: %+v %v", got, err)
	}

	// Values devopsy does not know are errors naming the service; an
	// empty devopsy.data or copy (a variable left unset) is no way to
	// turn copying off; own needs data to stop for.
	for label, want := range map[string]string{
		`"devopsy.data":"pause"`: "service db: devopsy.data=pause: true or false",
		`"devopsy.data":""`:      "service db: devopsy.data is empty: true, or false for no data",
		`"devopsy.data":"true","devopsy.data.version":"any","devopsy.data.copy":"mnt"`: "service db: devopsy.data.copy=mnt: volumes, custom or none",
		`"devopsy.data":"true","devopsy.data.version":"any","devopsy.data.copy":""`:    "service db: devopsy.data.copy is empty: volumes, custom or none",
		`"devopsy.data":"true","devopsy.data.version":"any","devopsy.data.stop":"yes"`: "service db: devopsy.data.stop=yes: never, own, import or always",
		`"devopsy.data":"true","devopsy.data.version":"any","devopsy.data.stop":""`:    "service db: devopsy.data.stop=: never, own, import or always",
		`"devopsy.data.stop":"own"`: "service db: devopsy.data.stop=own needs a devopsy.data label",
		`"devopsy.data":"true","devopsy.data.version":"any","devopsy.data.exclude":"a/b"`: "service db: devopsy.data.exclude=a/b: entries of mnt or named volumes only",
	} {
		if _, err := parseSyncServices([]byte(`{"services":{"db":{"labels":{`+label+`}}}}`), dot); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", label, err)
		}
	}

}

// devopsy.mnt.owner covers the entries a service mounts writable,
// excluded ones too, in every profile; a read-only mount claims none;
// numbers, or user for the service's own numeric user:; two owners on
// one entry conflict, an unlabeled writer does not.
func TestMntOwners(t *testing.T) {
	t.Parallel()
	dot := filepath.Join(t.TempDir(), ProjectDirName)
	parse := func(services string) ([]SyncService, error) {
		return parseSyncServices([]byte(`{"services":{`+services+`}}`), dot)
	}
	bind := func(src string, ro bool) string {
		return fmt.Sprintf(`{"type":"bind","source":%q,"target":"/x","read_only":%v}`, dot+"/"+src, ro)
	}
	services, err := parse(`"app":{"labels":{"devopsy.data":"true","devopsy.data.version":"any","devopsy.data.exclude":"logs","devopsy.mnt.owner":"10001:10001"},"volumes":[` + bind("mnt/storage", false) + `,` + bind("mnt/logs", false) + `,` + bind("mnt/config", true) + `]},
"goaccess":{"labels":{"devopsy.mnt.owner":"20000:20000"},"volumes":[` + bind("mnt/logs", true) + `,` + bind("mnt/report", false) + `]},
"database":{"profiles":["db"],"labels":{"devopsy.data":"true","devopsy.data.version":"any","devopsy.data.copy":"custom","devopsy.mnt.owner":"999:999"},"volumes":[` + bind("mnt/database", false) + `]},
"sqlite":{"profiles":["tools"],"volumes":[` + bind("mnt/storage", false) + `]}`)
	if err != nil {
		t.Fatal(err)
	}
	app, _ := SyncFind(services, "app")
	if app.Owner != "10001:10001" || strings.Join(app.Writable, ",") != "logs,storage" || strings.Join(app.Dirs, ",") != "config,storage" {
		t.Errorf("app: %+v", app)
	}
	owners, err := MntOwners(services)
	if err != nil || fmt.Sprint(owners) != "map[database:999:999 logs:10001:10001 report:20000:20000 storage:10001:10001]" {
		t.Errorf("owners: %v %v", owners, err)
	}
	if err := CheckMounts(services); err != nil {
		t.Errorf("an unlabeled writer of an owned entry, read-only readers: %v", err)
	}
	// Two owners on one entry.
	services, err = parse(`"app":{"labels":{"devopsy.mnt.owner":"10001:10001"},"volumes":[` + bind("mnt/logs", false) + `]},
"goaccess":{"labels":{"devopsy.mnt.owner":"20000:20000"},"volumes":[` + bind("mnt/logs", false) + `]}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := MntOwners(services); err == nil || err.Error() != "./mnt/logs is written by app (devopsy.mnt.owner=10001:10001) and goaccess (20000:20000): one owner per entry" {
		t.Errorf("two owners: %v", err)
	}
	if err := CheckMounts(services); err == nil || !strings.Contains(strings.Join(report.Details(err), "\n"), "one owner per entry") {
		t.Errorf("the mounts check, two owners: %v", err)
	}
	for label, want := range map[string]string{
		`"devopsy.mnt.owner":"app"`:       "service x: devopsy.mnt.owner=app: <uid>:<gid> in numbers",
		`"devopsy.mnt.owner":""`:          "service x: devopsy.mnt.owner=: <uid>:<gid> in numbers",
		`"devopsy.mnt.owner":"10001"`:     "service x: devopsy.mnt.owner=10001: <uid>:<gid>",
		`"devopsy.mnt.owner":"10001:app"`: "service x: devopsy.mnt.owner=10001:app: <uid>:<gid>",
		`"devopsy.mnt.owner":"+1:1"`:      "service x: devopsy.mnt.owner=+1:1: <uid>:<gid> in numbers from 0 to 4294967294",
		// Owners no uid_t holds, which find and chown refuse after the
		// switch (review of 2026-10-23), and chown's -1.
		`"devopsy.mnt.owner":"4294967296:0"`:           "service x: devopsy.mnt.owner=4294967296:0: <uid>:<gid> in numbers from 0 to 4294967294",
		`"devopsy.mnt.owner":"0:4294967296"`:           "devopsy.mnt.owner=0:4294967296: <uid>:<gid>",
		`"devopsy.mnt.owner":"4294967295:4294967295"`:  "devopsy.mnt.owner=4294967295:4294967295: <uid>:<gid>",
		`"devopsy.mnt.owner":"99999999999999999999:1"`: "devopsy.mnt.owner=99999999999999999999:1: <uid>:<gid>",
	} {
		if _, err := parse(`"x":{"labels":{` + label + `}}`); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", label, err)
		}
	}
	// Owners are numbers: 010001 is 10001, one owner, said alike.
	services, err = parse(`"app":{"labels":{"devopsy.mnt.owner":"010001:0010001"},"volumes":[` + bind("mnt/logs", false) + `]},
"worker":{"labels":{"devopsy.mnt.owner":"10001:10001"},"volumes":[` + bind("mnt/logs", false) + `]},
"root":{"labels":{"devopsy.mnt.owner":"0:00"},"volumes":[` + bind("mnt/top", false) + `]},
"max":{"labels":{"devopsy.mnt.owner":"4294967294:4294967294"},"volumes":[` + bind("mnt/max", false) + `]}`)
	if err != nil {
		t.Fatal(err)
	}
	if owners, err := MntOwners(services); err != nil || fmt.Sprint(owners) != "map[logs:10001:10001 max:4294967294:4294967294 top:0:0]" {
		t.Errorf("owners as numbers: %v %v", owners, err)
	}
	// user takes the service's own user:, normalized as any owner, in
	// every list and check; a user: devopsy cannot read as numbers is an
	// error where labels are read.
	services, err = parse(`"app":{"user":"010001:10002","labels":{"devopsy.mnt.owner":"user"},"volumes":[` + bind("mnt/storage", false) + `]},
"worker":{"user":"10001:10002","labels":{"devopsy.mnt.owner":"10001:10002"},"volumes":[` + bind("mnt/storage", false) + `]},
"db":{"user":"999:999","labels":{"devopsy.mnt.owner":"user"},"volumes":[` + bind("mnt/database", false) + `]}`)
	if err != nil {
		t.Fatal(err)
	}
	if app, _ := SyncFind(services, "app"); app.Owner != "10001:10002" {
		t.Errorf("user: %+v", app)
	}
	if owners, err := MntOwners(services); err != nil || fmt.Sprint(owners) != "map[database:999:999 storage:10001:10002]" {
		t.Errorf("owners from user: %v %v", owners, err)
	}
	for service, want := range map[string]string{
		`"labels":{"devopsy.mnt.owner":"user"}`:                       "service x: devopsy.mnt.owner=user, and it has no user (compose's user:): give it user: <uid>:<gid> in numbers",
		`"user":"","labels":{"devopsy.mnt.owner":"user"}`:             "service x: devopsy.mnt.owner=user, and it has no user",
		`"user":"10001","labels":{"devopsy.mnt.owner":"user"}`:        "service x: devopsy.mnt.owner=user, and its user: 10001 has no group: write user: 10001:<gid>",
		`"user":"www-data","labels":{"devopsy.mnt.owner":"user"}`:     "service x: devopsy.mnt.owner=user, and its user: www-data is not <uid>:<gid> in numbers from 0 to 4294967294",
		`"user":"app:app","labels":{"devopsy.mnt.owner":"user"}`:      "its user: app:app is not <uid>:<gid> in numbers",
		`"user":"4294967295:1","labels":{"devopsy.mnt.owner":"user"}`: "its user: 4294967295:1 is not <uid>:<gid> in numbers",
		`"user":"10001:10001","labels":{"devopsy.mnt.owner":"User"}`:  "service x: devopsy.mnt.owner=User: <uid>:<gid> in numbers",
		`"user":"10001:10001","labels":{"devopsy.mnt.owner":"10001"}`: "or user for the service's own user:",
	} {
		if _, err := parse(`"x":{` + service + `}`); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", service, err)
		}
	}
	// mnt whole: refused writable with an owner, ignored read-only.
	if _, err := parse(`"x":{"labels":{"devopsy.mnt.owner":"1:1"},"volumes":[` + bind("mnt", false) + `]}`); err == nil || !strings.Contains(err.Error(), "service x: devopsy.mnt.owner=1:1 mounts ./mnt whole writable") {
		t.Errorf("mnt whole owned: %v", err)
	}
	if _, err := parse(`"x":{"labels":{"devopsy.mnt.owner":"1:1"},"volumes":[` + bind("mnt", true) + `,` + bind("mnt/a", false) + `]}`); err != nil {
		t.Errorf("mnt whole read-only: %v", err)
	}
	if _, err := parse(`"x":{"labels":{"devopsy.mnt.owner":"1:1"},"volumes":[` + bind("mnt/my files", false) + `]}`); err == nil || !strings.Contains(err.Error(), "an entry of mnt devopsy.mnt.owner owns cannot have whitespace") {
		t.Errorf("an owned entry with a space: %v", err)
	}
}

// devopsy.mnt.owner owns the named volumes its service mounts writable,
// excluded ones too, read-only mounts claiming nothing. Every mount of an
// owned volume carries nocopy, a read-only one and an unlabeled service's
// included, else it is refused, and so is an owned volume that is
// external or has a fixed name, and two owners on one volume; the
// mounts check says each. A service owning a volume alone owns something.
func TestOwnedVolumes(t *testing.T) {
	t.Parallel()
	dot := filepath.Join(t.TempDir(), ProjectDirName)
	vol := func(key string, ro, nocopy bool) string {
		return fmt.Sprintf(`{"type":"volume","source":%q,"target":"/%s","read_only":%v,"volume":{"nocopy":%v}}`, key, key, ro, nocopy)
	}
	parse := func(volumes, services string) []SyncService {
		t.Helper()
		parsed, err := parseSyncServices([]byte(`{"name":"shop-prod","volumes":{`+volumes+`},"services":{`+services+`}}`), dot)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	plain := `"db":{"name":"shop-prod_db"},"cache":{"name":"shop-prod_cache"},"logs":{"name":"shop-prod_logs"}`
	services := parse(plain, `"db":{"labels":{"devopsy.data":"true","devopsy.data.version":"any","devopsy.data.exclude":"cache","devopsy.mnt.owner":"2000000123:2000000123"},"volumes":[`+vol("db", false, true)+`,`+vol("cache", false, true)+`,`+vol("logs", true, false)+`]},
"backup":{"volumes":[`+vol("db", true, true)+`]}`)
	owned, err := OwnedVolumes(services)
	if err != nil || len(owned) != 2 || owned["db"].Owner != "2000000123:2000000123" || owned["db"].Name != "shop-prod_db" || owned["cache"].Owner != "2000000123:2000000123" {
		t.Errorf("owned: %+v %v", owned, err)
	}
	if err := CheckMounts(services); err != nil {
		t.Errorf("a service owning volumes alone, a read-only reader with nocopy: %v %q", err, report.Details(err))
	}
	for what, c := range map[string]struct{ volumes, services, want string }{
		"a read-only mount without nocopy": {plain, `"db":{"labels":{"devopsy.mnt.owner":"1:1"},"volumes":[` + vol("db", false, true) + `]},"backup":{"volumes":[` + vol("db", true, false) + `]}`,
			"backup mounts the volume db at /db without nocopy, and db owns it (devopsy.mnt.owner=1:1): Docker would fill it from the image at its first mount, its root then the image's"},
		"the owner's own mount without nocopy": {plain, `"db":{"labels":{"devopsy.mnt.owner":"1:1"},"volumes":[` + vol("db", false, false) + `]}`,
			"db mounts the volume db at /db without nocopy"},
		"an unlabeled writer without nocopy": {plain, `"db":{"labels":{"devopsy.mnt.owner":"1:1"},"volumes":[` + vol("db", false, true) + `]},"tool":{"volumes":[` + vol("db", false, false) + `]}`,
			"tool mounts the volume db at /db without nocopy"},
		"external": {`"db":{"name":"db","external":true}`, `"db":{"labels":{"devopsy.mnt.owner":"1:1"},"volumes":[` + vol("db", false, true) + `]}`,
			"db has devopsy.mnt.owner=1:1 and mounts the volume db writable, which is external: its owner would be given another project's volume, or every environment's"},
		"a fixed name": {`"db":{"name":"shared-db"}`, `"db":{"labels":{"devopsy.mnt.owner":"1:1"},"volumes":[` + vol("db", false, true) + `]}`,
			"which is named shared-db"},
		"two owners": {plain, `"db":{"labels":{"devopsy.mnt.owner":"1:1"},"volumes":[` + vol("db", false, true) + `]},"tool":{"labels":{"devopsy.mnt.owner":"2:2"},"volumes":[` + vol("db", false, true) + `]}`,
			"the volume db is written by db (devopsy.mnt.owner=1:1) and tool (2:2): one owner per volume"},
	} {
		services := parse(c.volumes, c.services)
		if _, err := OwnedVolumes(services); err == nil || err.Error() != "a named volume devopsy.mnt.owner owns is refused" || !strings.Contains(strings.Join(report.Details(err), "\n"), c.want) {
			t.Errorf("%s: %v %q", what, err, report.Details(err))
		}
		if err := CheckMounts(services); err == nil || !strings.Contains(strings.Join(report.Details(err), "\n"), c.want) {
			t.Errorf("%s, the mounts check: %v %q", what, err, report.Details(err))
		}
	}
	// A volume nobody owns takes any mount, as before.
	if _, err := OwnedVolumes(parse(plain, `"db":{"volumes":[`+vol("db", false, false)+`]}`)); err != nil {
		t.Errorf("a volume nobody owns: %v", err)
	}
}

// The mounts check refuses each mount whose data is not what the labels
// say: a writable bind from the release's tree outside mnt (read-only
// ones, and shared/'s links out of it, stay), mnt data with no entry,
// an owner of nothing.
func TestCheckMounts(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "code")
	dot := filepath.Join(root, ProjectDirName)
	shared := filepath.Join(filepath.Dir(root), "shared")
	for _, d := range []string{filepath.Join(shared, "mnt"), filepath.Join(shared, "conf"), filepath.Join(root, "src"), dot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range []string{"mnt", "conf"} {
		if err := os.Symlink(filepath.Join(shared, l), filepath.Join(dot, l)); err != nil {
			t.Fatal(err)
		}
	}
	// Links judged by where they lead (review of 2026-10-23, round 3:
	// the check was lexical): files in the release to below the owned
	// entry storage (its target missing yet, as the owner may make it
	// later), cache in shared/mnt into the release.
	if err := os.Symlink(filepath.Join(ProjectDirName, "mnt", "storage", "files"), filepath.Join(root, "files")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "cache"), filepath.Join(shared, "mnt", "cache")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(ProjectDirName, "mnt"), filepath.Join(root, "data")); err != nil {
		t.Fatal(err)
	}
	bind := func(src string, ro bool) string {
		return fmt.Sprintf(`{"type":"bind","source":%q,"target":"/x","read_only":%v}`, src, ro)
	}
	check := func(services string) error {
		t.Helper()
		parsed, err := parseSyncServices([]byte(`{"services":{`+services+`}}`), dot)
		if err != nil {
			t.Fatal(err)
		}
		return CheckMounts(parsed)
	}
	if err := check(`"app":{"labels":{"devopsy.data":"true","devopsy.data.version":"any"},"volumes":[` + bind(root+"/src", true) + `,` + bind(dot+"/Caddyfile", true) + `,` + bind(dot+"/conf/x", false) + `,` + bind(dot+"/mnt/storage", false) + `,` + bind("/var/run/docker.sock", false) + `,` + bind(dot+"/mnt/logs/app", false) + `]},"tool":{"volumes":[` + bind(dot+"/mnt", true) + `]}`); err != nil {
		t.Errorf("read-only tree mounts, shared/'s links, mnt, absolute paths, mnt whole read-only, below an entry nobody owns: %v", err)
	}
	if err := check(`"db":{"labels":{"devopsy.data":"true","devopsy.data.version":"any"},"volumes":[{"type":"volume","source":"dbdata","target":"/var/lib/mysql"}]}`); err != nil {
		t.Errorf("data in a named volume alone: %v", err)
	}
	// A bind source below an entry nobody owns, a link in the entry
	// leading out of it (a restored snapshot's storage/public -> /): Docker
	// would mount that of the host, whatever release runs, so a rollback's
	// check refuses it too (CheckLeavingBinds). A link within the entry
	// (web/current -> v1), and an entry that is itself a link (on another
	// disk), are the data's own place.
	far := filepath.Join(t.TempDir(), "disk")
	for _, d := range []string{filepath.Join(shared, "mnt", "web", "v1"), far} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for l, target := range map[string]string{"web/public": "/", "web/current": "v1", "far": far} {
		if err := os.Symlink(target, filepath.Join(shared, "mnt", l)); err != nil {
			t.Fatal(err)
		}
	}
	if err := check(`"app":{"volumes":[` + bind(dot+"/mnt/web/current", false) + `,` + bind(dot+"/mnt/far/x", false) + `]}`); err != nil {
		t.Errorf("a link within its entry, an entry on another disk: %v", err)
	}
	leaving := `"app":{"volumes":[` + bind(dot+"/mnt/web/public", true) + `]}`
	if err := check(leaving); err == nil || !strings.Contains(strings.Join(report.Details(err), "\n"), "app mounts ./mnt/web/public -> / through a symbolic link out of its entry: Docker would mount that of the host") {
		t.Errorf("a bind source a link leads out of its entry: %v %q", err, report.Details(err))
	}
	parsed, err := parseSyncServices([]byte(`{"services":{`+leaving+`}}`), dot)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckLeavingBinds(parsed, nil, "the rollback: it does not go live"); err == nil || err.Error() != "the mounts check refuses the rollback: it does not go live" {
		t.Errorf("a rollback's check of a bind source a link leads out of its entry: %v", err)
	}
	for services, want := range map[string]string{
		`"app":{"volumes":[` + bind(root+"/src", false) + `]}`:                                                                                           "app mounts ./src writable: it is in the release, and the next one replaces it",
		`"app":{"volumes":[` + bind(dot+"/cache/x", false) + `]}`:                                                                                        "app mounts ./.devopsy/cache/x writable",
		`"app":{"labels":{"devopsy.data":"true","devopsy.data.version":"any"},"volumes":[` + bind(root+"/src", true) + `]}`:                              "app has data (devopsy.data=true, devopsy.data.copy=volumes) and copies no entry of mnt or named volume",
		`"app":{"labels":{"devopsy.mnt.owner":"1:1"},"volumes":[` + bind(dot+"/mnt/a", true) + `]}`:                                                      "app has devopsy.mnt.owner=1:1 and mounts no entry of mnt or named volume writable: it owns nothing",
		`"app":{"labels":{"devopsy.data":"true","devopsy.data.version":"any","devopsy.data.exclude":"a"},"volumes":[` + bind(dot+"/mnt/a", false) + `]}`: "app has data (devopsy.data=true, devopsy.data.copy=volumes) and copies no entry of mnt or named volume",
		// A writable tool over all of mnt, which the child guard missed
		// once its mount was no entry (review of 2026-10-23): a sync
		// rsynced under it running.
		`"files":{"volumes":[` + bind(dot+"/mnt", false) + `]}`: "files mounts ./mnt whole writable: it would write every entry, and no sync or import sees it there",
		// A bind source below an owned entry, by any service, read-only
		// too: the owner can swap the path for a symbolic link, and
		// Docker resolves it on the host (decided, review of 2026-10-23,
		// round 2: devopsy made such paths instead, its owner's).
		`"app":{"labels":{"devopsy.mnt.owner":"1:1"},"volumes":[` + bind(dot+"/mnt/storage/files", false) + `]}`:                                                                 "app mounts ./mnt/storage/files, below the owned entry ./mnt/storage (devopsy.mnt.owner=1:1): its owner can make that path a symbolic link, and Docker would mount what it points to on the host",
		`"app":{"labels":{"devopsy.mnt.owner":"1:1"},"volumes":[` + bind(dot+"/mnt/storage", false) + `]},"reader":{"volumes":[` + bind(dot+"/mnt/storage/files/x", true) + `]}`: "reader mounts ./mnt/storage/files/x, below the owned entry ./mnt/storage",
		`"app":{"labels":{"devopsy.mnt.owner":"1:1"},"volumes":[` + bind(dot+"/mnt/storage", false) + `]},"reader":{"volumes":[` + bind(root+"/files", true) + `]}`:              "reader mounts ./mnt/storage/files, below the owned entry ./mnt/storage",
		`"app":{"volumes":[` + bind(dot+"/mnt/cache", false) + `]}`:                                                                                                              "app mounts ./cache writable: it is in the release",
		`"app":{"volumes":[` + bind(root+"/data", false) + `]}`:                                                                                                                  "app mounts ./mnt whole writable",
	} {
		err := check(services)
		if err == nil || err.Error() != "the mounts check refuses the release: it does not go live" || !strings.Contains(strings.Join(report.Details(err), "\n"), want) {
			t.Errorf("%s: %v %q", services, err, report.Details(err))
		}
	}
	// The same bind sources once the link in the entry is there: the
	// owner of storage made storage/files a link to / (the case the
	// refusal of a bind below an owned entry exists for), and reader
	// binds ./files, the release's link to .devopsy/mnt/storage/files,
	// refused above while that path was a directory. Where it leads now
	// is outside mnt, but what Docker mounts is still a path below the
	// entry: the refusal must not go away with the link, owned or not.
	if err := os.MkdirAll(filepath.Join(shared, "mnt", "storage"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", filepath.Join(shared, "mnt", "storage", "files")); err != nil {
		t.Fatal(err)
	}
	for _, services := range []string{
		`"app":{"labels":{"devopsy.mnt.owner":"1:1"},"volumes":[` + bind(dot+"/mnt/storage", false) + `]},"reader":{"volumes":[` + bind(root+"/files", true) + `]}`,
		`"reader":{"volumes":[` + bind(root+"/files", true) + `]}`,
	} {
		if err := check(services); err == nil || !strings.Contains(strings.Join(report.Details(err), "\n"), "storage/files") {
			t.Errorf("%s, with mnt/storage/files a link to /: the mounts check lets Docker mount the host's root: %v %q", services, err, report.Details(err))
		}
		parsed, err := parseSyncServices([]byte(`{"services":{`+services+`}}`), dot)
		if err != nil {
			t.Fatal(err)
		}
		if err := CheckLeavingBinds(parsed, nil, "the rollback: it does not go live"); err == nil {
			t.Errorf("%s, with mnt/storage/files a link to /: a rollback's check lets Docker mount the host's root", services)
		}
	}
}

// The mounts check and the start gate resolve a bind source's links as
// the deploy user, and Docker resolves it as root. A directory below an
// entry the deploy user cannot search hides a link in it from
// resolvePath, which then takes the path as written, so a bind source
// that leads out of its entry passes both, and Docker mounts that of the
// host at the next start. Such a directory is an import's to make: a tar
// is extracted as root with the modes and owners it carries (storage/priv
// 0700, the app's UID, which then makes the link in it), and ownMnt
// changes nothing of an entry nobody owns, below which a bind source is
// allowed. The check must refuse, or fail, a bind source it cannot
// resolve, never pass it.
func TestLeavingBindsUnreadableDirectory(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root searches every directory: run as another user")
	}
	root := filepath.Join(t.TempDir(), "code")
	dot := filepath.Join(root, ProjectDirName)
	shared := filepath.Join(filepath.Dir(root), "shared")
	priv := filepath.Join(shared, "mnt", "storage", "priv")
	for _, d := range []string{priv, dot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(shared, "mnt"), filepath.Join(dot, "mnt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", filepath.Join(priv, "public")); err != nil {
		t.Fatal(err)
	}
	// No search permission, as a 0700 directory of another user has none
	// for the deploy user.
	if err := os.Chmod(priv, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(priv, 0o755) })
	parsed, err := parseSyncServices([]byte(`{"services":{"app":{"volumes":[{"type":"bind","source":"`+dot+`/mnt/storage/priv/public","target":"/x","read_only":false}]}}}`), dot)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckMounts(parsed); err == nil || !strings.Contains(strings.Join(report.Details(err), "\n"), "storage/priv/public") {
		t.Errorf("a bind source a link leads out of its entry, in a directory the deploy user cannot search: the mounts check lets Docker mount the host's root: %v %q", err, report.Details(err))
	}
	if err := CheckLeavingBinds(parsed, nil, "the start"); err == nil {
		t.Errorf("a bind source a link leads out of its entry, in a directory the deploy user cannot search: the start gate lets Docker mount the host's root")
	}
}

// The missing version label's error, as settled: fixed text but for the
// service's name and, by kind, the best practice and the tag clause; every
// unlabeled service gets its own, by name.
func TestDataVersionMissing(t *testing.T) {
	t.Parallel()
	// said is what devopsy says of err (report.Fail).
	said := func(err error) string {
		t.Helper()
		if err == nil {
			t.Fatal("no error")
		}
		var b strings.Builder
		report.New(&b, false, 0).Fail(err)
		return b.String()
	}
	var blocks []string
	for labels, want := range map[string]string{
		`"database":{"image":"mariadb:11.8-noble","labels":{"devopsy.data":"true"}}`: `devopsy: error: database: devopsy.data.version is missing
devopsy: | a new image can upgrade its data in place, and an older image can then break it
devopsy: | devopsy cannot tell what an image does to its data, so each data service declares its data's version
devopsy: | set one of these labels on database:
devopsy: | - devopsy.data.version=<compatible version>: the version its data needs, which you keep up to date; best practice is an image tag that accepts compatible upgrades, and the same version here
devopsy: | - devopsy.data.version=any: devopsy checks nothing, for data that does not depend on its image
devopsy: | with a version, devopsy refuses a lower one, or a new tag without a new one, unless you pass --accept-image database`,
		`"app":{"image":"shop-prod-app","build":{"context":"."},"labels":{"devopsy.data":"true"}}`: `devopsy: error: app: devopsy.data.version is missing
devopsy: | a new image can upgrade its data in place, and an older image can then break it
devopsy: | devopsy cannot tell what an image does to its data, so each data service declares its data's version
devopsy: | set one of these labels on app:
devopsy: | - devopsy.data.version=<compatible version>: the version its data needs, which you keep up to date; best practice is a base image tag that accepts compatible upgrades, and the same version here, from one build argument
devopsy: | - devopsy.data.version=any: devopsy checks nothing, for data that does not depend on its image
devopsy: | with a version, devopsy refuses a lower one unless you pass --accept-image app`,
	} {
		_, err := parseSyncServices([]byte(`{"services":{`+labels+`}}`), "/x/.devopsy")
		if got := said(err); got != want+"\n" {
			t.Errorf("%s:\n%s\nwant:\n%s", labels, got, want)
		}
		blocks = append(blocks, want)
	}
	// Both unlabeled, in one project: each its own message, by name
	// whatever the map's order (app, then database), as drupal11 had.
	sort.Strings(blocks)
	_, err := parseSyncServices([]byte(`{"services":{"database":{"image":"mariadb:11.8-noble","labels":{"devopsy.data":"true"}},"app":{"image":"shop-prod-app","build":{"context":"."},"labels":{"devopsy.data":"true"}}}}`), "/x/.devopsy")
	if got, want := said(err), strings.Join(blocks, "\n")+"\n"; got != want {
		t.Errorf("both unlabeled:\n%s\nwant:\n%s", got, want)
	}
}

// Compose lists the implicit dependencies under depends_on too (as
// docker compose v5.5.0 prints a.network_mode service:db, b.links,
// c.volumes_from, and d's required: false), so they count for the
// services that stop with a stopped one.
func TestSyncServicesImplicitDependencies(t *testing.T) {
	t.Parallel()
	out := []byte(`{"services":{
"a":{"network_mode":"service:db","depends_on":{"db":{"condition":"service_started","restart":true,"required":true}}},
"b":{"links":["db"],"depends_on":{"db":{"condition":"service_started","restart":true,"required":true}}},
"c":{"volumes_from":["db"],"depends_on":{"db":{"condition":"service_started","required":true}}},
"d":{"depends_on":{"db":{"condition":"service_healthy","required":false}}},
"db":{"labels":{"devopsy.data":"true","devopsy.data.version":"any","devopsy.data.stop":"own"}}}}`)
	services, err := parseSyncServices(out, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	set := DataStops(services, ExportOne, "db")
	if got := StoppingLine(set, StoppedNames(set)); got != "stopping db (own), a (depends on db), b (depends on db), c (depends on db), d (depends on db)" {
		t.Errorf("implicit dependencies: %s", got)
	}
}

// DataStops is the table of devopsy.data.stop per operation, the union
// for a sync, and the services depending on a stopped one, transitively.
func TestDataStops(t *testing.T) {
	t.Parallel()
	svc := func(name, data, stop string, deps ...string) SyncService {
		return SyncService{Name: name, Copy: data, Stop: stop, HasData: data != CopyNone, DependsOn: deps}
	}
	names := func(set []Stopped) string { return strings.Join(StoppedNames(set), ",") }

	// The table: one service of each stop word, all with data, nothing
	// depending on another.
	table := []SyncService{svc("always", CopyVolumes, StopAlways), svc("import", CopyVolumes, StopImport), svc("never", CopyVolumes, StopNever), svc("own", CopyVolumes, StopOwn)}
	for _, c := range []struct {
		op      DataOp
		service string
		want    string
	}{
		// its own data exported: own and always down.
		{ExportOne, "own", "always,own"},
		{ExportOne, "import", "always"},
		{ExportOne, "never", "always"},
		// another's exported: always only.
		{ExportOne, "always", "always"},
		// its own imported: own, import and always.
		{ImportOne, "own", "always,import,own"},
		{ImportOne, "import", "always,import"},
		// another's imported: import and always, never own.
		{ImportOne, "never", "always,import"},
		// a sync: every own data service, and always, on the parent; and
		// import too on the child.
		{SyncParent, "", "always,own"},
		{SyncChild, "", "always,import,own"},
	} {
		if got := names(DataStops(table, c.op, c.service)); got != c.want {
			t.Errorf("op %d of %s: %s, want %s", c.op, c.service, got, c.want)
		}
	}

	// The union: two own databases, each down while the other is
	// exported too.
	two := []SyncService{svc("a", CopyVolumes, StopOwn), svc("b", CopyCustom, StopOwn), svc("app", CopyNone, StopNever)}
	if got := names(DataStops(two, SyncParent, "")); got != "a,b" {
		t.Errorf("union: %s", got)
	}
	if got := names(DataStops(two, ExportOne, "a")); got != "a" {
		t.Errorf("one own: %s", got)
	}

	// Dependents follow: a database own, its app unlabeled; transitively
	// (worker on app on database); dependencies first, with why.
	shop := []SyncService{
		svc("app", CopyVolumes, StopNever, "database"),
		svc("cache", CopyNone, StopNever),
		svc("database", CopyVolumes, StopOwn),
		svc("worker", CopyNone, StopNever, "app"),
	}
	set := DataStops(shop, ExportOne, "database")
	if got := StoppingLine(set, StoppedNames(set)); got != "stopping database (own), app (depends on database), worker (depends on app)" {
		t.Errorf("dependents: %s", got)
	}
	// Only the running ones are said.
	if got := StoppingLine(set, []string{"app", "database"}); got != "stopping database (own), app (depends on database)" {
		t.Errorf("running only: %s", got)
	}
	if got := names(DataStops(shop, ExportOne, "app")); got != "" {
		t.Errorf("the app's storage exported, never: %s", got)
	}
	// A stream database (never) with the app import: the app and its
	// worker for an import, nothing for an export.
	shop[0].Stop, shop[2].Copy, shop[2].Stop = StopImport, CopyCustom, StopNever
	if got := StoppingLine(DataStops(shop, ImportOne, "database"), []string{"app", "worker"}); got != "stopping app (import), worker (depends on app)" {
		t.Errorf("stream import: %s", got)
	}
	if got := names(DataStops(shop, ExportOne, "database")); got != "" {
		t.Errorf("stream export: %s", got)
	}
	if got := names(DataStops(shop, SyncParent, "")); got != "" {
		t.Errorf("stream, parent side: %s", got)
	}
	if got := names(DataStops(shop, SyncChild, "")); got != "app,worker" {
		t.Errorf("stream, child side: %s", got)
	}
}

// The services left running that depend on an imported one, unlabeled:
// named; an explicit never, one in the set, and the imported one itself
// are not.
func TestUnlabeledDependents(t *testing.T) {
	t.Parallel()
	services := []SyncService{
		{Name: "app", DependsOn: []string{"database"}, Stop: StopImport, StopLabeled: true},
		{Name: "cron", DependsOn: []string{"worker"}},
		{Name: "database", Copy: CopyCustom, HasData: true},
		{Name: "quiet", DependsOn: []string{"database"}, Stop: StopNever, StopLabeled: true},
		{Name: "solo"},
		{Name: "worker", DependsOn: []string{"database"}},
	}
	set := DataStops(services, ImportOne, "database")
	got := UnlabeledDependents(services, []string{"database"}, set)
	if len(got) != 2 || got[0] != (Dependent{"cron", "database"}) || got[1] != (Dependent{"worker", "database"}) {
		t.Errorf("dependents: %+v", got)
	}
	if msg := DependentNotice(got[1]); msg != "worker depends on database and keeps running while it is imported: label it devopsy.data.stop=import, or never to keep it running" {
		t.Errorf("notice: %s", msg)
	}
}

// Stream services go in depends_on order, dependencies first, through
// services of any label, ties alphabetical; a cycle is an error.
func TestSyncStreamOrder(t *testing.T) {
	t.Parallel()
	services := []SyncService{
		{Name: "a", Copy: CopyCustom, DependsOn: []string{"m"}},
		{Name: "b", Copy: CopyCustom},
		{Name: "c", Copy: CopyCustom},
		{Name: "m", Copy: CopyVolumes, DependsOn: []string{"z"}},
		{Name: "z", Copy: CopyCustom, DependsOn: []string{"missing"}},
	}
	got, err := SyncCustomServices(services)
	if err != nil || strings.Join(got, ",") != "b,c,z,a" {
		t.Errorf("order: %v %v", got, err)
	}
	services[1].DependsOn = []string{"c"}
	services[2].DependsOn = []string{"b"}
	if _, err := SyncCustomServices(services); err == nil || !strings.Contains(err.Error(), "cycle among b, c") {
		t.Errorf("cycle: %v", err)
	}
	// The lists still name them, alphabetically.
	if _, stream, _ := DataLists(services, nil); stream != "a b c z" {
		t.Errorf("lists with a cycle: %q", stream)
	}
	// And the stops still end.
	services[1].Stop = StopAlways
	if got := DataStops(services, ExportOne, "b"); len(got) != 2 {
		t.Errorf("stops with a cycle: %+v", got)
	}
}

// A bind source below a directory the deploy user cannot search is
// refused (TestLeavingBindsUnreadableDirectory), link or no link: devopsy
// cannot see what is there. The refusal must say so, never that a
// symbolic link leads out of the entry, nor have the operator remove a
// link in shared/mnt: here there is none, and the deploy user cannot
// even list the directory to look for one. storage/priv is 0700, the
// app's (an import or a sync writes the owners and modes the parent
// had), and storage/priv/public a plain directory.
func TestLeavingBindsUnsearchableSaysSo(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root searches every directory: run as another user")
	}
	root := filepath.Join(t.TempDir(), "code")
	dot := filepath.Join(root, ProjectDirName)
	shared := filepath.Join(filepath.Dir(root), "shared")
	priv := filepath.Join(shared, "mnt", "storage", "priv")
	for _, d := range []string{filepath.Join(priv, "public"), dot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(shared, "mnt"), filepath.Join(dot, "mnt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(priv, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(priv, 0o755) })
	parsed, err := parseSyncServices([]byte(`{"services":{"app":{"volumes":[{"type":"bind","source":"`+dot+`/mnt/storage/priv/public","target":"/x","read_only":false}]}}}`), dot)
	if err != nil {
		t.Fatal(err)
	}
	for what, err := range map[string]error{"the mounts check": CheckMounts(parsed), "the start gate": CheckLeavingBinds(parsed, nil, "the start")} {
		var said []string
		for _, f := range report.Remedies(err) {
			said = append(said, f.Text)
		}
		said = append(said, report.Details(err)...)
		if err == nil || strings.Contains(strings.Join(said, "\n"), "symbolic link out of its entry") || strings.Contains(strings.Join(said, "\n"), "remove the link") {
			t.Errorf("%s, of a bind source below a directory the deploy user cannot search, with no link at all: %v\n%s", what, err, strings.Join(said, "\n"))
		}
	}
}

// Compose's configuration that does not read as JSON is no refusal of the labels: SyncServices
// could not tell what the labels say, which a check says as failed, never refused.
//
// Bug: SyncServices marks every error of parseSyncServices as a refusal (report.Refused), its
// first one included, "docker compose config: <JSON error>", which is compose's output and no
// label of the project's.
//
// Not parallel: it sets ComposeConfig.
func TestSyncServicesUnreadConfigIsNoRefusal(t *testing.T) {
	root := project(t, "app", map[string]string{"compose.yaml": minimalCompose})
	was := ComposeConfig
	ComposeConfig = func(string, []string) ([]byte, error) { return []byte("not json"), nil }
	defer func() { ComposeConfig = was }()
	if _, _, err := SyncServices(root, nil); err == nil || errors.As(err, new(*report.Refusal)) {
		t.Errorf("compose's output unread: %v, a refusal %v, want a failure", err, err != nil && errors.As(err, new(*report.Refusal)))
	}
}
