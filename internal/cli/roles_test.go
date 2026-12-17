package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// fakeHost replaces docker with running containers.
func fakeHost(t *testing.T, running ...Container) {
	t.Helper()
	savedRunning, savedWait := Running, WaitForExporters
	t.Cleanup(func() { Running, WaitForExporters = savedRunning, savedWait })
	WaitForExporters = 0
	Running = func() (Host, error) { return running, nil }
}

func container(project string, labels ...string) Container {
	c := Container{ID: "0123456789abcdef", Project: project, Labels: map[string]string{}}
	if project != "" {
		c.Labels["com.docker.compose.project"] = project
	}
	for _, l := range labels {
		k, v, _ := strings.Cut(l, "=")
		c.Labels[k] = v
	}
	return c
}

func TestProjectRoles(t *testing.T) {
	t.Parallel()
	root := project(t, "app", map[string]string{"compose.yaml": `services:
  web:
    image: x
    labels:
      - devopsy.role=web-thing
      - devopsy.import.DEVOPSY_WILDCARD_DOMAIN=proxy/WILDCARD_DOMAIN
  worker:
    image: x
    labels:
      devopsy.import.DEVOPSY_WILDCARD_DOMAIN: proxy/WILDCARD_DOMAIN
      devopsy.import.SMTP_HOST: mail/HOST?
`})
	role, imports, err := ProjectRoles(filepath.Join(root, ProjectDirName))
	if err != nil {
		t.Fatal(err)
	}
	want := []Import{{"DEVOPSY_WILDCARD_DOMAIN", "proxy", "WILDCARD_DOMAIN", false}, {"SMTP_HOST", "mail", "HOST", true}}
	if role != "web-thing" || len(imports) != 2 || imports[0] != want[0] || imports[1] != want[1] {
		t.Fatalf("%q %+v", role, imports)
	}

	// A label an alias (*name) or a merge (<<) brings is the service's, as compose reads it.
	root = project(t, "anchored", map[string]string{"compose.yaml": "x-labels: &labels {devopsy.role: web-thing}\nx-imports: &imports [\"devopsy.import.SMTP_HOST=mail/HOST?\"]\nservices:\n  web:\n    labels: {<<: *labels, other: x}\n  worker:\n    labels: *imports\n"})
	if role, imports, err = ProjectRoles(filepath.Join(root, ProjectDirName)); err != nil || role != "web-thing" || len(imports) != 1 || imports[0] != want[1] {
		t.Errorf("labels by merge and by alias: %q %+v (%v)", role, imports, err)
	}

	// A shutdown priority on two services, the two differing, is no error: a server's
	// shutdown takes the highest of those running.
	root = project(t, "priorities", map[string]string{"compose.yaml": "services:\n  web:\n    labels:\n      devopsy.shutdown.priority: \"100\"\n  worker:\n    labels: [devopsy.shutdown.priority=-5]\n"})
	if _, _, err := ProjectRoles(filepath.Join(root, ProjectDirName)); err != nil {
		t.Errorf("two priorities: %v, want them taken", err)
	}

	for name, labels := range map[string]string{
		"bad role":         "devopsy.role: ${ROLE}",
		"bad import":       "devopsy.import.X: proxy",
		"bad variable":     "devopsy.import.A-B: proxy/X",
		"two roles":        "devopsy.role: a\n      devopsy.import.Y: b/c\n  other:\n    labels:\n      devopsy.role: b",
		"imported twice":   "devopsy.import.X: a/K\n  other:\n    labels:\n      devopsy.import.X: b/K",
		"source with path": "devopsy.import.X: a/b/K",
	} {
		root := project(t, "bad", map[string]string{"compose.yaml": "services:\n  web:\n    labels:\n      " + labels + "\n"})
		if _, _, err := ProjectRoles(filepath.Join(root, ProjectDirName)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// A compose file is the project's, for compose, which takes a scalar tagged !!binary
// anywhere and reads it as what its text encodes. Devopsy reads the services' names and
// their labels, by their text, so the tag is refused there, where the two would read two
// values, and nowhere else: a value only compose reads (under environment:, an extension,
// another service key) keeps no label from being read, and no release from going.
func TestComposeBinaryRefusedOnlyInWhatDevopsyReads(t *testing.T) {
	t.Parallel()
	for name, compose := range map[string]string{
		"a value under environment:":  "services:\n  web:\n    image: x\n    environment:\n      GREETING: !!binary aGVsbG8=\n    labels:\n      devopsy.role: web-thing\n",
		"a key under environment:":    "services:\n  web:\n    environment: {!!binary R1JFRVRJTkc=: hello}\n    labels: [devopsy.role=web-thing]\n",
		"a value of an extension":     "x-note: !!binary aGVsbG8=\nservices:\n  web:\n    labels:\n      devopsy.role: web-thing\n",
		"a value merged in a service": "x-base: &base {command: !!binary aGVsbG8=}\nservices:\n  web:\n    <<: *base\n    labels:\n      devopsy.role: web-thing\n",
	} {
		root := project(t, "app", map[string]string{"compose.yaml": compose})
		if role, _, err := ProjectRoles(filepath.Join(root, ProjectDirName)); err != nil || role != "web-thing" {
			t.Errorf("%s: the role read as %q, %v, want web-thing", name, role, err)
		}
		if labels, err := DevopsyLabels(filepath.Join(root, ProjectDirName)); err != nil || labels["web"]["devopsy.role"] != "web-thing" {
			t.Errorf("%s: the labels listed as %v, %v", name, labels, err)
		}
	}
	for name, compose := range map[string]string{
		"a label's value":        "services:\n  web:\n    labels:\n      devopsy.role: !!binary d2ViLXRoaW5n\n",
		"a label's key":          "services:\n  web:\n    labels:\n      !!binary ZGV2b3BzeS5yb2xl: web-thing\n",
		"a label in a list":      "services:\n  web:\n    labels:\n      - !!binary ZGV2b3BzeS5yb2xlPXdlYi10aGluZw==\n",
		"a label by alias":       "x-role: &role !!binary d2ViLXRoaW5n\nservices:\n  web:\n    labels:\n      devopsy.role: *role\n",
		"a label a merge brings": "x-labels: &labels {devopsy.role: !!binary d2ViLXRoaW5n}\nservices:\n  web:\n    labels: {<<: *labels}\n",
		"the labels themselves":  "services:\n  web:\n    labels: !!binary d2ViLXRoaW5n\n",
		"a service's name":       "services:\n  !!binary d2Vi:\n    labels:\n      devopsy.role: web-thing\n",
		"a service's key":        "services:\n  web:\n    !!binary bGFiZWxz: {devopsy.role: other}\n    labels:\n      devopsy.role: web-thing\n",
		"a key beside services:": "!!binary c2VydmljZXM=: {}\nservices:\n  web:\n    labels:\n      devopsy.role: web-thing\n",
		"the override's label":   "",
	} {
		files := map[string]string{"compose.yaml": compose}
		if compose == "" {
			files = map[string]string{"compose.yaml": "services:\n  web:\n    image: x\n", "compose.override.yaml": "services:\n  web:\n    labels:\n      devopsy.role: !!binary d2ViLXRoaW5n\n"}
		}
		root := project(t, "tagged", files)
		if role, _, err := ProjectRoles(filepath.Join(root, ProjectDirName)); err == nil || !strings.Contains(err.Error(), "!!binary") {
			t.Errorf("%s: read as role %q, %v, want a refusal naming !!binary: compose reads what its text encodes", name, role, err)
		}
	}
}

// Every label of a role or an import the project wrote wrong (a bad role or import, two roles,
// one variable imported from two sources), and a shutdown priority that is no number, is the check's refusal (report.Refusal), which
// --prepare-release exits remote.CheckRefusedExit for, so a release's activity ends refused,
// never failed as for a check that could not tell.
func TestProjectRolesLabelErrorsAreRefusals(t *testing.T) {
	t.Parallel()
	for name, labels := range map[string]string{
		"bad role":       "devopsy.role: ${ROLE}",
		"bad import":     "devopsy.import.X: proxy",
		"two roles":      "devopsy.role: a\n      devopsy.import.Y: b/c\n  other:\n    labels:\n      devopsy.role: b",
		"imported twice": "devopsy.import.X: a/K\n  other:\n    labels:\n      devopsy.import.X: b/K",
		"bad priority":   "devopsy.shutdown.priority: high",
	} {
		root := project(t, "bad", map[string]string{"compose.yaml": "services:\n  web:\n    labels:\n      " + labels + "\n"})
		if _, _, err := ProjectRoles(filepath.Join(root, ProjectDirName)); err == nil || !errors.As(err, new(*report.Refusal)) {
			t.Errorf("%s: %v, want a refusal", name, err)
		}
	}
}

// A release: the role must be free, imports go into target.env unless the
// release's environment sets them, even empty.
//
// Not parallel: it sets Running, WaitForExporters and Progress.
func TestPrepareRelease(t *testing.T) {
	compose := `services:
  app:
    image: x
    labels:
      - devopsy.import.DEVOPSY_WILDCARD_DOMAIN=proxy/WILDCARD_DOMAIN
      - devopsy.import.MAIL=mail/HOST?
`
	release := func(files map[string]string) string {
		files["target.env"] = "COMPOSE_PROJECT_NAME='shop-prod'\n" + files["target.env"]
		return project(t, "1", files)
	}
	targetEnv := func(root string) string {
		data, _ := os.ReadFile(releaseTargetEnv(root))
		return string(data)
	}
	proxy := container("traefik", "devopsy.role=proxy", "devopsy.export.WILDCARD_DOMAIN=vm1.example.com")

	fakeHost(t, proxy, container("shop-prod", "devopsy.role=other"))
	root := release(map[string]string{"compose.yaml": compose})
	said, _, err := PrepareRelease(root, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := targetEnv(root); !strings.HasSuffix(got, "DEVOPSY_WILDCARD_DOMAIN='vm1.example.com'\n") || strings.Contains(got, "MAIL") {
		t.Fatalf("target.env:\n%s", got)
	}
	if s := strings.Join(said, "\n"); !strings.Contains(s, "DEVOPSY_WILDCARD_DOMAIN=vm1.example.com, from proxy (traefik)") || !strings.Contains(s, "MAIL: no running container has devopsy.role=mail, and no compose project mail is running, not imported (optional)") {
		t.Fatalf("said %q", said)
	}

	// Set by the target (targets.yaml or shared/.env), even empty: kept.
	for _, files := range []map[string]string{
		{"compose.yaml": compose, "target.env": "DEVOPSY_WILDCARD_DOMAIN=''\n"},
		{"compose.yaml": compose, ".env": "DEVOPSY_WILDCARD_DOMAIN=mine.example.com\n"},
	} {
		root := release(files)
		before := targetEnv(root)
		if _, _, err := PrepareRelease(root, nil, false); err != nil {
			t.Fatal(err)
		}
		if targetEnv(root) != before {
			t.Errorf("imported over the target's value:\n%s", targetEnv(root))
		}
	}

	// An empty export is a value: no wildcard.
	fakeHost(t, container("traefik", "devopsy.role=proxy", "devopsy.export.WILDCARD_DOMAIN="))
	root = release(map[string]string{"compose.yaml": compose})
	if _, _, err := PrepareRelease(root, nil, false); err != nil || !strings.HasSuffix(targetEnv(root), "DEVOPSY_WILDCARD_DOMAIN=''\n") {
		t.Fatalf("empty export: %v\n%s", err, targetEnv(root))
	}

	// No proxy, or one without the export: the release fails, untouched,
	// with the fix for its reason first.
	for name, c := range map[string]struct {
		running []Container
		fix     string
	}{
		"no proxy":    {nil, "release or start the compose project holding devopsy.role=proxy, or named proxy"},
		"no export":   {[]Container{container("traefik", "devopsy.role=proxy")}, "export WILDCARD_DOMAIN from traefik (devopsy.export.WILDCARD_DOMAIN)"},
		"two proxies": {[]Container{proxy, container("traefik-test", "devopsy.role=proxy")}, ""},
	} {
		fakeHost(t, c.running...)
		root := release(map[string]string{"compose.yaml": compose})
		before := targetEnv(root)
		_, _, err := PrepareRelease(root, nil, false)
		if err == nil {
			t.Errorf("%s: want an error", name)
		} else if fixes := report.Remedies(err); c.fix != "" && (len(fixes) != 3 || fixes[0].Text != c.fix || fixes[1].Text != "to release without importing it, set DEVOPSY_WILDCARD_DOMAIN for this environment, in the config's env: or with --vars set (an empty value counts)" || fixes[2].Text != "make the import optional for every target, a ? at the end of its label in compose.yaml:\n- devopsy.import.DEVOPSY_WILDCARD_DOMAIN=proxy/WILDCARD_DOMAIN?") {
			t.Errorf("%s: fixes %+v", name, fixes)
		}
		if targetEnv(root) != before {
			t.Errorf("%s: target.env changed", name)
		}
	}

	// A role held by another compose project fails; the same one is a
	// re-release.
	proxyCompose := "services:\n  traefik:\n    image: x\n    labels: [devopsy.role=proxy]\n"
	fakeHost(t, proxy)
	root = project(t, "1", map[string]string{"compose.yaml": proxyCompose, "target.env": "COMPOSE_PROJECT_NAME='traefik'\n"})
	if _, _, err := PrepareRelease(root, nil, false); err != nil {
		t.Fatalf("re-release: %v", err)
	}
	root = project(t, "1", map[string]string{"compose.yaml": proxyCompose, "target.env": "COMPOSE_PROJECT_NAME='traefik-test'\n"})
	if _, _, err := PrepareRelease(root, nil, false); err == nil || !strings.Contains(err.Error(), "role proxy is held by traefik") {
		t.Fatalf("taken role: %v", err)
	}

	// Not compose's: named as such.
	fakeHost(t, container("", "devopsy.role=proxy"))
	root = project(t, "1", map[string]string{"compose.yaml": proxyCompose, "target.env": "COMPOSE_PROJECT_NAME='traefik'\n"})
	if _, _, err := PrepareRelease(root, nil, false); err == nil || !strings.Contains(err.Error(), "held by a container not started by compose (0123456789ab)") {
		t.Fatalf("unmanaged holder: %v", err)
	}

	// A value that cannot be one line.
	fakeHost(t, container("traefik", "devopsy.role=proxy", "devopsy.export.WILDCARD_DOMAIN=a\nb"))
	root = release(map[string]string{"compose.yaml": compose})
	if _, _, err := PrepareRelease(root, nil, false); err == nil || !strings.Contains(err.Error(), "control characters") {
		t.Fatalf("control characters: %v", err)
	}

	// A source that starts while waiting.
	calls := 0
	Running = func() (Host, error) {
		calls++
		if calls < 2 {
			return nil, nil
		}
		return Host{proxy}, nil
	}
	WaitForExporters = 10 * time.Second
	root = release(map[string]string{"compose.yaml": compose})
	var progress []string
	Progress = func(s string) { progress = append(progress, s) }
	defer func() { Progress = func(string) {} }()
	if _, _, err := PrepareRelease(root, nil, false); err != nil || !strings.Contains(strings.Join(progress, "\n"), "waiting up to") {
		t.Fatalf("waited: %v %q", err, progress)
	}

	// Only in a release.
	if _, _, err := PrepareRelease(project(t, "local", map[string]string{"compose.yaml": compose}), nil, false); err == nil {
		t.Fatal("outside a release: want an error")
	}

	// A compose project as the source.
	fakeHost(t, container("mailer", "devopsy.export.HOST=smtp.internal"))
	root = release(map[string]string{"compose.yaml": "services:\n  app:\n    labels: [devopsy.import.MAIL=mailer/HOST]\n"})
	if _, _, err := PrepareRelease(root, nil, false); err != nil || !strings.Contains(targetEnv(root), "MAIL='smtp.internal'") {
		t.Fatalf("project source: %v\n%s", err, targetEnv(root))
	}
}

func TestParseInspect(t *testing.T) {
	t.Parallel()
	host, err := parseInspect([]byte("abc {\"com.docker.compose.project\":\"shop\",\"devopsy.role\":\"proxy\"}\ndef null\n"))
	if err != nil || len(host) != 2 || host[0].Project != "shop" || host[0].Labels[RoleLabel] != "proxy" || host[1].ID != "def" || host[1].Labels == nil {
		t.Fatalf("%v %+v", err, host)
	}
	if _, err := parseInspect([]byte("abc {broken")); err == nil {
		t.Fatal("want an error")
	}
}

// A reload reads its imports again: a value the release imported counts
// as unset, the new one goes with the release's own lines into the
// pending file, which every command reads in place of the release's
// while TargetPendingEnv names it, and the release's file is left as it
// was; a value the environment sets itself is kept, whatever was
// imported before.
//
// Not parallel: it sets Running.
func TestPrepareReleaseReload(t *testing.T) {
	compose := "services:\n  app:\n    image: x\n    labels: [devopsy.import.WILDCARD=proxy/WILDCARD_DOMAIN]\n"
	fakeHost(t, container("traefik", "devopsy.role=proxy", "devopsy.export.WILDCARD_DOMAIN=vm1.example.com"))
	root := project(t, "1", map[string]string{"compose.yaml": compose, "target.env": "COMPOSE_PROJECT_NAME='shop-prod'\n"})
	if _, _, err := PrepareRelease(root, nil, false); err != nil {
		t.Fatal(err)
	}
	released, _ := os.ReadFile(releaseTargetEnv(root))
	pending := filepath.Join(filepath.Dir(root), remote.TargetReloadFile)
	// The release's own lines, the target's among them, before what it imported.
	own, _, _ := strings.Cut(string(released), ImportedMarker)

	fakeHost(t, container("traefik", "devopsy.role=proxy", "devopsy.export.WILDCARD_DOMAIN=vm2.example.com"))
	said, _, err := PrepareRelease(root, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(pending)
	if want := own + ImportedMarker + "\nWILDCARD='vm2.example.com'\n"; string(got) != want {
		t.Errorf("pending:\n%s\nwant:\n%s\n(said %q)", got, want, said)
	}
	if now, _ := os.ReadFile(releaseTargetEnv(root)); string(now) != string(released) {
		t.Errorf("the release's target.env changed:\n%s", now)
	}
	p, err := loadProject(root, []string{remote.TargetPendingEnv + "=" + pending})
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := p.env.Lookup("WILDCARD"); v != "vm2.example.com" {
		t.Errorf("with the pending file named, WILDCARD is %q, want vm2.example.com", v)
	}
	if defs := p.env.trace("WILDCARD"); len(defs) == 0 || defs[0].Kind != EnvImported {
		t.Errorf("WILDCARD from the pending file is not an import: %+v", defs)
	}

	// Set by the environment since: kept, nothing imported.
	write(t, filepath.Join(root, ProjectDirName, ".env"), "WILDCARD=mine.example.com\n")
	if _, _, err := PrepareRelease(root, nil, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(pending); string(got) != own {
		t.Errorf("pending with the value set:\n%s", got)
	}
}

// --debug imports: each running project's imports against its release.
func TestImportStates(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(project(t, "shop", map[string]string{
		"target.env": "COMPOSE_PROJECT_NAME='shop'\nOWN='x'\n" + ImportedMarker + "\nDEVOPSY_WILDCARD_DOMAIN='old.example.com'\n",
		".env":       "MAIL=\n",
	}), ProjectDirName)
	fakeHost(t,
		container("traefik", "devopsy.role=proxy", "devopsy.export.WILDCARD_DOMAIN=new.example.com", "devopsy.export.HOST=smtp"),
		container("shop", "com.docker.compose.project.working_dir="+dir,
			"devopsy.import.DEVOPSY_WILDCARD_DOMAIN=proxy/WILDCARD_DOMAIN", "devopsy.import.MAIL=proxy/HOST"),
		container("local", "devopsy.import.X=proxy/HOST"),
	)
	host, _ := Running()
	states := host.ImportStates()
	if len(states) != 3 {
		t.Fatalf("%+v", states)
	}
	if s := states[1]; s.Project != "shop" || s.Import.Var != "DEVOPSY_WILDCARD_DOMAIN" || !s.Imported || s.Release != "old.example.com" || !s.Stale() {
		t.Errorf("stale: %+v", s)
	}
	if s := states[2]; s.Import.Var != "MAIL" || !s.Set || s.Stale() {
		t.Errorf("set by the target: %+v", s)
	}
	if s := states[0]; s.Project != "local" || s.Released || s.Stale() {
		t.Errorf("not a release: %+v", s)
	}
}

// ImportStates (--debug imports, over every compose project running on the host) reads no
// project user's release: on a container the door made (devopsy.door), the working_dir label
// is the project user's word and the files are in its tree, through whatever links it put
// there, which the deploy user's read would follow to any file it can read itself, showing its
// lines as that project's values. It says the release is a project user's instead.
//
// Not parallel: it sets Running (fakeHost).
func TestImportStatesReadNoProjectUsersTree(t *testing.T) {
	// The project user's tree, and a file of the deploy user's it links to.
	tree := filepath.Join(t.TempDir(), "shop", "prod", "releases", "1")
	dir := filepath.Join(tree, remote.CodeDir, ProjectDirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	own := filepath.Join(t.TempDir(), "devopsy-target.env")
	write(t, own, "TOKEN='deploys'\n")
	if err := os.Symlink(own, releaseTargetEnv(filepath.Join(tree, remote.CodeDir))); err != nil {
		t.Fatal(err)
	}
	fakeHost(t,
		container("traefik", "devopsy.role=proxy", "devopsy.export.HOST=smtp"),
		container("shop-prod", "devopsy.door=devopsy-shop", "com.docker.compose.project.working_dir="+dir, "devopsy.import.TOKEN=proxy/HOST"),
	)
	host, _ := Running()
	states := host.ImportStates()
	if len(states) != 1 {
		t.Fatalf("%+v", states)
	}
	if s := states[0]; s.Released || s.Set || s.Release != "" || !s.Door {
		t.Errorf("a project user's tree is read by whoever lists imports, through its links: %+v", s)
	}
}
