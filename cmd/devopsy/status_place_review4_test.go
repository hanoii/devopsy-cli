package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// An environment's state lines give its release's address and its parent's from devopsy's own
// lines of devopsy-target.env, above the imports, as every other reader of a release's place
// does (remote.PlaceIn): a line an import brought under one of those names is none of them,
// so --server-info lists as a child only an environment whose release devopsy made for a
// parent.
//
// Bug (review round 4): remote.EnvStatus reads DEVOPSY_TARGET and DEVOPSY_PARENT_TARGET with
// a sed of its own over the whole file, imports included, the one reader left beside
// remote.PlaceIn. A release of no child writes no DEVOPSY_PARENT_TARGET, so an import of that
// name lands (PrepareRelease skips only what the target sets), and its value is taken for
// the parent's address: stage, which has no parent, is nested under prod.
func TestStatusReadsAReleasesPlaceAboveItsImports(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	released := func(env, imports string) {
		base := filepath.Join(root, "shop", env)
		rel := filepath.Join(base, "releases", "20261214101500")
		if err := os.MkdirAll(filepath.Join(rel, remote.CodeDir, cli.ProjectDirName), 0o755); err != nil {
			t.Fatal(err)
		}
		own := "COMPOSE_PROJECT_NAME='shop-" + env + "'\nDEVOPSY_PROJECT='shop'\nDEVOPSY_INSTANCE=''\nDEVOPSY_ENVIRONMENT='" + env + "'\nDEVOPSY_TARGET='vm1:" + env + "'\n"
		if imports != "" {
			own += cli.ImportedMarker + "\n" + imports
		}
		write(t, filepath.Join(rel, remote.TargetEnvFile), own, 0o644)
		if err := os.Symlink(filepath.Join("releases", "20261214101500", remote.CodeDir), filepath.Join(base, "current")); err != nil {
			t.Fatal(err)
		}
	}
	released("prod", "")
	// What a label devopsy.import.DEVOPSY_PARENT_TARGET brings.
	released("stage", "DEVOPSY_PARENT_TARGET='vm1:prod'\n")

	envs, err := projectEnvironments(root, filepath.Join(root, "shop"))
	if err != nil || len(envs) != 2 {
		t.Fatalf("the environments of shop: %v, %+v", err, envs)
	}
	for _, e := range envs {
		h := parseStatus(e.Status)
		// The control: each release's own address is read.
		if want := "vm1:" + filepath.Base(e.Path); h.target != want {
			t.Errorf("%s: its release's address read as %q, want its own line's, %q:\n%s", e.Path, h.target, want, e.Status)
		}
		if h.parent != "" {
			t.Errorf("%s: a parent read, %q, where its release has no line of devopsy's for one (an import's alone):\n%s", e.Path, h.parent, e.Status)
		}
	}
	if up := envParents(envs); len(up) != 0 {
		t.Errorf("--server-info nests %v: an environment with no parent is listed as a child, by a line its import brought", up)
	}
}
