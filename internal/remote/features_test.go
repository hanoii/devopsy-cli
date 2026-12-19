package remote

import (
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// A feature a release's project needs (projectFeatures) is one the server's devopsy reports,
// and is added to what the session checks beside its scripts' own needs, where an older
// server refuses it before the upload.
func TestProjectFeatures(t *testing.T) {
	t.Parallel()
	for _, feature := range []string{UIDsFeature, InstanceEnvFeature} {
		if !slices.Contains(strings.Fields(FeaturesList()), feature) {
			t.Errorf("%s is not reported: %s", feature, FeaturesList())
		}
		also := append(NeedsOf("devopsy --say info x"), feature)
		if !slices.Contains(also, "say") || !slices.Contains(also, feature) {
			t.Errorf("needs %v", also)
		}
		if got := needsLine("true\n", also...); !slices.Contains(strings.Fields(strings.Trim(strings.TrimPrefix(strings.TrimSpace(got), needsEnv+"="), "'")), feature) {
			t.Errorf("the prelude's line %q lacks %s", got, feature)
		}
	}
}

// A first release's write of what it inherits runs --server-ready's refusals alone (its refuse
// word), a named feature an older server lacks; the upload's --server-ready, which says the
// firewall's one word, takes no word and needs none.
func TestServerReadyRefuseIsANamedFeature(t *testing.T) {
	t.Parallel()
	tg := &Target{Name: "dev", Host: "vm1", Path: "shop/dev"}
	if needs := Needs(InheritWriteScript(tg, []string{"KEY"}, "", "vm1:prod", activity.KindSync)); !slices.Contains(needs, ServerReadyRefuseFeature) {
		t.Errorf("a first release's write needs %v, not %s", needs, ServerReadyRefuseFeature)
	}
	if needs := Needs(UploadScript(tg, activity.KindRelease, true)); slices.Contains(needs, ServerReadyRefuseFeature) {
		t.Errorf("the upload needs %s: %v", ServerReadyRefuseFeature, needs)
	}
}

// Every script that takes the release lock exclusively sweeps with --self, which an older
// writer refuses as usage the script silences: it needs activity-syncs, refused before
// anything changes. A shared hold sweeps nothing and needs none.
func TestExclusiveLockNeedsActivitySyncs(t *testing.T) {
	t.Parallel()
	if needs := Needs(releaseLock(false, false)); !slices.Contains(needs, ActivitySyncsFeature) {
		t.Errorf("an exclusive release lock needs %v, not %s", needs, ActivitySyncsFeature)
	}
	if needs := Needs(releaseLock(true, false)); slices.Contains(needs, ActivitySyncsFeature) {
		t.Errorf("a shared release lock needs %s: %v", ActivitySyncsFeature, needs)
	}
}

// A destroy and a purge write their operation and notes: they need activity-removals, refused
// before anything changes; a release's lock and a listing of what a destroy left do not.
func TestRemovalsNeedActivityRemovals(t *testing.T) {
	t.Parallel()
	tg := &Target{Name: "prod", Host: "vm1", Path: "shop/prod", Levels: []Level{{Dir: "shop"}}}
	for name, script := range map[string]string{
		"a destroy": DestroyScript(tg, "shop-prod"),
		"a purge":   LeftoverScript(tg, true),
	} {
		if needs := Needs(script); !slices.Contains(needs, ActivityRemovalsFeature) {
			t.Errorf("%s needs %v, not %s", name, needs, ActivityRemovalsFeature)
		}
	}
	// An exclusive release lock sweeps the destroys' records too, only where the server's devopsy
	// names their directory, so it never needs the feature.
	for name, script := range map[string]string{"an exclusive release lock": basePrelude(tg, "") + releaseLock(false, false), "a leftover's listing": LeftoverScript(tg, false)} {
		if needs := Needs(script); slices.Contains(needs, ActivityRemovalsFeature) {
			t.Errorf("%s needs %s: %v", name, ActivityRemovalsFeature, needs)
		}
	}
}

// A take, a snapshot's export and its import write their operation, a take's and an import's
// snapshot set in its record once given: they need activity-data, refused before anything
// changes; a release does not.
func TestTakeNeedsActivityData(t *testing.T) {
	t.Parallel()
	tg := &Target{Name: "prod", Host: "vm1", Path: "shop/prod"}
	for name, script := range map[string]string{
		"a take":              SnapshotScript(tg, "shop-prod", 3),
		"a snapshot's export": SnapshotExportScript(tg, "20261130090000"),
		"a snapshot's import": SnapshotImportScript(tg, "shop-prod"),
	} {
		if needs := Needs(script); !slices.Contains(needs, ActivityDataFeature) {
			t.Errorf("%s needs %v, not %s", name, needs, ActivityDataFeature)
		}
	}
	if needs := Needs(releaseLock(false, false)); slices.Contains(needs, ActivityDataFeature) {
		t.Errorf("an exclusive release lock needs %s: %v", ActivityDataFeature, needs)
	}
}

// sync-start-left is needed by what calls --sync-services start-left, a sync's holder and a
// release that syncs, whatever kind or key, and by no other script: an older child refuses those
// in their prelude, before anything stops, and runs everything else.
func TestSyncStartLeftNeededByWhatCallsIt(t *testing.T) {
	t.Parallel()
	needing := []string{"activate+sync", "sync only", "holder", "holder plain", "holder keyed"}
	for name, s := range allScripts() {
		if got := slices.Contains(Needs(s), SyncStartLeftFeature); got != slices.Contains(needing, name) {
			t.Errorf("%s: needs %s %v, want %v", name, SyncStartLeftFeature, got, !got)
		}
	}
}
