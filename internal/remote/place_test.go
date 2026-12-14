package remote

import (
	"path/filepath"
	"testing"
)

// A release's place is read from devopsy's own lines in its devopsy-target.env, above the
// imports: a line an import brought names nothing of it, whatever it is called. Its address
// is taken only as an address, since an imported snapshot's file is anyone's and an address
// goes into commands offered; a file that does not read as lines of variables names nothing.
func TestPlaceIn(t *testing.T) {
	t.Parallel()
	own := "COMPOSE_PROJECT_NAME='shop-site1-prod'\nDEVOPSY_PROJECT='shop'\nDEVOPSY_INSTANCE='site1'\nDEVOPSY_ENVIRONMENT='prod'\nDEVOPSY_TARGET='deploy@vm1:site1/prod'\nDEVOPSY_RELEASE_COMMIT='aaaaaaa'\nSIZE='big'\n"
	want := ReleasePlace{ComposeName: "shop-site1-prod", Project: "shop", Instance: "site1", Environment: "prod", Address: "deploy@vm1:site1/prod", Commit: "aaaaaaa"}
	imports := ImportedMarker + "\nDEVOPSY_ENVIRONMENT='dev'\nDEVOPSY_TARGET='vm9:dev'\nCOMPOSE_PROJECT_NAME='store-dev'\n"
	for name, text := range map[string]string{"its own lines": own, "with imports of the same names": own + imports} {
		if got, err := PlaceIn(text); err != nil || got != want {
			t.Errorf("%s: %+v (%v), want %+v", name, got, err, want)
		}
	}
	for name, target := range map[string]string{
		"two lines":        "\"vm9:prod\\nto fix it, run this first\"",
		"a command":        "'vm9:prod --destroy'",
		"no address":       "'Prod!'",
		"a placeholder":    "'{environment}'",
		"none":             "''",
		"an option's dash": "'-oProxyCommand=x:prod'",
	} {
		got, err := PlaceIn("DEVOPSY_PROJECT='shop'\nDEVOPSY_ENVIRONMENT='prod'\nDEVOPSY_TARGET=" + target + "\n")
		if err != nil || got.Address != "" || got.Environment != "prod" {
			t.Errorf("DEVOPSY_TARGET=%s (%s): %+v (%v), want no address and the environment kept", target, name, got, err)
		}
	}
	if got, err := PlaceIn("DEVOPSY_ENVIRONMENT='prod\n"); err == nil || got != (ReleasePlace{}) {
		t.Errorf("a file that does not read: %+v (%v), want an error and no place", got, err)
	}

	// Of a project's directory: its release's file, and none outside a release.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(dir, "shop", "prod", "releases", "1", CodeDir, ".devopsy")
	write(t, filepath.Join(project, ConfigFile), "project: shop\nenvironments:\n  prod: {}\n")
	write(t, filepath.Join(dir, "shop", "prod", "releases", "1", TargetEnvFile), own+imports)
	if got, file, err := ReleasePlaceOf(project); err != nil || got != want || file != filepath.Join(dir, "shop", "prod", "releases", "1", TargetEnvFile) {
		t.Errorf("a release's place: %+v in %s (%v)", got, file, err)
	}
	if name, address := ReleaseNames(project); name != want.ComposeName || address != want.Address {
		t.Errorf("a release's names: %q %q", name, address)
	}
	if _, name, err := releaseConfig(project); err != nil || name != "prod" {
		t.Errorf("a release's environment, its imports naming another: %q (%v)", name, err)
	}
	outside := filepath.Join(dir, "checkout", ".devopsy")
	write(t, filepath.Join(outside, ConfigFile), "project: shop\n")
	if _, _, err := ReleasePlaceOf(outside); err == nil {
		t.Errorf("a checkout's place: read, where it is in no release")
	}
}
