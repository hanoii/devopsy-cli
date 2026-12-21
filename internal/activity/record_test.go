package activity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestOperationWords keeps each operation's words for its phase and result: its subject by
// kind (an id it has not yet left out), and step, exit, the release current again and where a
// cut one was, each where it has one.
func TestOperationWords(t *testing.T) {
	t.Parallel()
	one, interrupted := 1, 130
	for _, c := range []struct {
		l    Line
		want string
	}{
		{Line{Kind: KindRelease, Phase: PhaseStart, Release: "r2"}, "release r2 started"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultOK, Release: "r2"}, "release r2 went live"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultFailed, Release: "r2", Step: "prepare", Exit: &one}, "release r2 failed (its prepare step, exit 1)"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultRefused, Release: "r2"}, "release r2 refused before anything changed"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultCancelled, Release: "r2"}, "release r2 cancelled before anything live changed"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultBusy, Release: "r2"}, "release r2 gave up waiting for a lock, nothing changed"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultCut, Release: "r2", At: AtSwitch}, "release r2 was cut off past its switch: its run step may not have run"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultCut, Release: "r2", At: AtRestart, Prev: "r1"}, "the restart of r1 after r2 failed was cut off: its run step may not have run"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultCut, Release: "r2", At: AtBefore}, "release r2 was cut off before its switch: nothing live changed"},
		{Line{Kind: KindRestore, Phase: PhaseEnd, Result: ResultCut, Snapshot: "s1", Release: "r2", At: AtData}, "the restore of snapshot s1 as r2 was cut off in its data: nothing runs on it until a restore completes"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultCut, Release: "r2", At: AtData}, "release r2 was cut off in its sync: nothing runs on it until a sync completes"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultCut, Release: "r2", At: AtStopped}, "release r2 was cut off before its switch, with what it stopped down: the next release, sync, import or snapshot here starts it"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultLiveStepFailed, Release: "r2", Step: "after", Exit: &one}, "release r2 went live, then its after step failed (exit 1)"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultLiveServicesDown, Release: "r2", Exit: &one, Down: []string{"app", "db"}}, "release r2 went live, but app and db did not start again (exit 1)"},
		{Line{Kind: KindRestoreData, Phase: PhaseEnd, Result: ResultLiveServicesDown, Release: "r2", Snapshot: "s1", Exit: &one, Down: []string{"db"}}, "the restore of snapshot s1's data done, but db did not start again (exit 1)"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultRolledBack, Release: "r2", Step: "run", Exit: &one, Prev: "r1"}, "release r2 did not stay live (its run step, exit 1): r1 is live again"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultRolledBackDown, Release: "r2", Step: "run", Prev: "r1"}, "release r2 did not stay live (its run step): r1 is current again, but its services may be down"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultNoneLive, Release: "r1", Step: "run"}, "release r1 did not stay live (its run step): nothing is current"},
		{Line{Kind: KindRollback, Phase: PhaseEnd, Result: ResultRefused}, "the rollback refused before anything changed"},
		{Line{Kind: KindRollback, Phase: PhaseEnd, Result: ResultOK, Release: "r1"}, "the rollback to r1 went through"},
		{Line{Kind: KindRestore, Phase: PhaseStart, Snapshot: "s1"}, "the restore of snapshot s1 started"},
		{Line{Kind: KindRestore, Phase: PhaseEnd, Result: ResultOK, Snapshot: "s1", Release: "r3"}, "the restore of snapshot s1 as r3 went live"},
		{Line{Kind: KindRestoreData, Phase: PhaseEnd, Result: ResultOK, Snapshot: "s1"}, "the restore of snapshot s1's data done"},
		{Line{Kind: KindReload, Phase: PhaseEnd, Result: ResultCut, Release: "r2"}, "the reload of r2 was cut off"},
		{Line{Kind: KindReload, Phase: PhaseEnd, Result: ResultFailed, Release: "r2", Step: "run", Exit: &one}, "the reload of r2 failed (its run step, exit 1): the release stays live"},
		{Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultCut, At: AtDown, Release: "r2"}, "release r2 failed past its switch and was cut off taking it down: nothing is current"},
		{Line{Kind: KindUpload, Phase: PhaseNote, Release: "r2", Mode: "build", Commit: "0123456789abcdef", Branch: "main", Dirty: true}, "release r2 uploaded (build mode), from main at 0123456789, with changes not committed"},
		{Line{Kind: KindUpload, Phase: PhaseNote, Release: "r2"}, "release r2 uploaded, with no git commit"},
		{Line{Kind: KindSwitch, Phase: PhaseNote, Release: "r2"}, "current is now r2"},
		{Line{Kind: KindRole, Phase: PhaseNote, Role: "web", Env: "shop/prod"}, "role web taken by shop/prod"},
		{Line{Kind: KindPrune, Phase: PhaseNote, Release: "r2", Exit: &one}, "pruning after release r2 failed (exit 1): the release is live"},
		{Line{Kind: KindLeftDown, Phase: PhaseNote, Down: []string{"app", "db"}}, "app and db did not start again"},
		{Line{Kind: KindShutdown, Phase: PhaseEnd, Result: ResultFailed, Changed: []string{"proxy"}, Down: []string{"app"}, DownMore: 2}, "stopped for the server's shutdown: proxy; app and 2 more still ran, left for the system to kill"},
		{Line{Kind: KindBoot, Phase: PhaseEnd, Result: ResultOK, Changed: []string{"app", "proxy"}}, "started again after the server's shutdown: app, proxy"},
		{Line{Kind: KindBoot, Phase: PhaseEnd, Result: ResultOK}, "nothing was down to start again after the server's shutdown"},
		{Line{Kind: KindBoot, Phase: PhaseEnd, Result: ResultFailed, Changed: []string{"proxy"}, Down: []string{"app"}}, "started again after the server's shutdown: proxy; app did not start"},
		{Line{Kind: KindBoot, Phase: PhaseEnd, Result: ResultFailed}, "nothing started again after the server's shutdown: the containers in the shutdown's record could not be read from Docker"},
		{Line{Kind: KindBoot, Phase: PhaseEnd, Result: ResultRefused}, "nothing started again after the server's shutdown: Docker did not answer; devopsy-boot.service tries again at Docker's next start"},
		{Line{Kind: KindBoot, Phase: PhaseEnd, Result: ResultCut}, "nothing started again after the server's shutdown: the start was cut"},
		{Line{Kind: KindBoot, Phase: PhaseEnd, Result: ResultCut, Changed: []string{"app"}}, "started again after the server's shutdown: app; then the start was cut"},
		{Line{Kind: KindBoot, Phase: PhaseEnd, Result: ResultCut, Down: []string{"shop"}}, "nothing started again after the server's shutdown: the start was cut while shop was starting"},
		{Line{Kind: KindBoot, Phase: PhaseEnd, Result: ResultCut, Changed: []string{"app"}, Down: []string{"shop"}}, "started again after the server's shutdown: app; then the start was cut while shop was starting"},
		{Line{Kind: KindRelease, Phase: PhaseStart, Release: "r2", Parent: "vm1:prod"}, "release r2 started, with a sync from vm1:prod"},
		{Line{Kind: KindSync, Phase: PhaseStart, Parent: "vm1:prod"}, "the sync from vm1:prod started"},
		{Line{Kind: KindSync, Phase: PhaseEnd, Result: ResultOK, Parent: "vm1:prod"}, "data synced from vm1:prod"},
		{Line{Kind: KindSync, Phase: PhaseEnd, Result: ResultFailed, Parent: "vm1:prod", Step: "copy", Exit: &one}, "the sync from vm1:prod failed (its copy step, exit 1)"},
		{Line{Kind: KindPush, Phase: PhaseEnd, Result: ResultFailed, Child: "vm2:dev", Step: "start", Exit: &one, Down: []string{"app", "db"}}, "the copy to vm2:dev failed (its start step, exit 1), app and db did not start again"},
		{Line{Kind: KindSync, Phase: PhaseEnd, Result: ResultCancelled, Parent: "vm1:prod", Exit: &one}, "the sync from vm1:prod cancelled before anything was copied (exit 1)"},
		{Line{Kind: KindSync, Phase: PhaseEnd, Result: ResultLiveServicesDown, Parent: "vm1:prod", Exit: &one, Down: []string{"db"}}, "data synced from vm1:prod, but db did not start again (exit 1)"},
		{Line{Kind: KindSync, Phase: PhaseEnd, Result: ResultLiveStepFailed, Parent: "vm1:prod", Step: "run", Exit: &one}, "data synced from vm1:prod, then its run step failed (exit 1)"},
		{Line{Kind: KindSync, Phase: PhaseEnd, Result: ResultCut, Parent: "vm1:prod", At: AtData}, "the sync from vm1:prod was cut off in its copy: nothing runs on it until a sync completes"},
		{Line{Kind: KindSync, Phase: PhaseEnd, Result: ResultCut, Parent: "vm1:prod", At: AtBefore}, "the sync from vm1:prod was cut off before anything was copied: nothing changed"},
		{Line{Kind: KindReset, Phase: PhaseEnd, Result: ResultRefused, Parent: "vm1:prod"}, "the reset from vm1:prod refused before anything changed"},
		{Line{Kind: KindReset, Phase: PhaseEnd, Result: ResultOK, Parent: "vm1:prod"}, "started over from vm1:prod's data"},
		{Line{Kind: KindReset, Phase: PhaseEnd, Result: ResultCut, Parent: "vm1:prod", At: AtWipe}, "the reset from vm1:prod was cut off in its wipe: only a reset completes it"},
		{Line{Kind: KindSync, Phase: PhaseEnd, Result: ResultCut, Parent: "vm1:prod", At: AtCopied}, "the sync from vm1:prod was cut off past its copy, before its run step finished"},
		{Line{Kind: KindPush, Phase: PhaseStart, Child: "vm2:dev"}, "the copy to vm2:dev started"},
		{Line{Kind: KindPush, Phase: PhaseEnd, Result: ResultOK, Child: "vm2:dev"}, "data copied to vm2:dev"},
		{Line{Kind: KindPush, Phase: PhaseEnd, Result: ResultCut, Child: "vm2:dev", At: AtStopped}, "the copy to vm2:dev was cut off with what it stopped down: the next release, sync, import or snapshot here starts it"},
		{Line{Kind: KindSync, Phase: PhaseEnd, Result: ResultCut, Parent: "vm1:prod", At: AtStopped, Mark: MarkImport}, "the sync from vm1:prod was cut off with what it stopped down: the data's mark keeps it down"},
		{Line{Kind: KindPush, Phase: PhaseEnd, Result: ResultCut, Child: "vm2:dev", At: AtBefore}, "the copy to vm2:dev was cut off with nothing left stopped: what reached the child, its own end says"},
		{Line{Kind: KindInherit, Phase: PhaseEnd, Result: ResultOK, Parent: "vm1:prod", Changed: []string{"A", "B"}}, "inherited from vm1:prod: A, B"},
		{Line{Kind: KindInherit, Phase: PhaseEnd, Result: ResultOK, Parent: "vm1:prod"}, "nothing inherited from vm1:prod"},
		{Line{Kind: KindInherit, Phase: PhaseEnd, Result: ResultBusy, Parent: "vm1:prod"}, "the inherit from vm1:prod gave up waiting for a lock, nothing changed"},
		{Line{Kind: KindVarsSet, Phase: PhaseEnd, Result: ResultOK, Changed: []string{"A", "B"}}, "variables set: A, B"},
		{Line{Kind: KindVarsSet, Phase: PhaseEnd, Result: ResultOK, Changed: []string{"A"}, Same: []string{"C"}}, "variables set: A; C left as it was"},
		{Line{Kind: KindVarsSet, Phase: PhaseEnd, Result: ResultOK, Same: []string{"C", "D"}}, "nothing changed: C, D left as it was"},
		{Line{Kind: KindVarsUnset, Phase: PhaseEnd, Result: ResultOK, Changed: []string{"A"}, Same: []string{"Z"}}, "variables removed: A; Z not there"},
		{Line{Kind: KindVarsUnset, Phase: PhaseEnd, Result: ResultOK, Same: []string{"Z"}}, "nothing changed: Z not there"},
		{Line{Kind: KindVarsSet, Phase: PhaseEnd, Result: ResultCancelled}, "setting variables cancelled before anything changed"},
		{Line{Kind: KindVarsUnset, Phase: PhaseEnd, Result: ResultFailed, Exit: &one}, "removing variables failed (exit 1), nothing changed"},
		{Line{Kind: KindSSHKeyAdded, Phase: PhaseEnd, Result: ResultOK, Key: "SHA256:abc", Comment: "ci@runner", Restricted: true}, "key SHA256:abc (ci@runner) authorized, restricted"},
		{Line{Kind: KindSSHKeyRemoved, Phase: PhaseEnd, Result: ResultOK, Key: "SHA256:abc", For: "shop"}, "key SHA256:abc removed for project shop's user"},
		{Line{Kind: KindProjectUserEnded, Phase: PhaseNote, For: "shop"}, "the processes of project shop's user ended"},
		{Line{Kind: KindMarked, Phase: PhaseNote, Mark: MarkCopy, Parent: "vm1:prod"}, "marked: the copy from vm1:prod did not complete"},
		{Line{Kind: KindMarked, Phase: PhaseNote, Mark: MarkSettled, Parent: "vm1:prod"}, "marked: the sync from vm1:prod was cut off before it decided"},
		{Line{Kind: KindMarked, Phase: PhaseNote, Mark: MarkImport, Service: "db"}, "marked: the import of db did not complete"},
		{Line{Kind: KindCleared, Phase: PhaseNote, Mark: MarkRestore, Snapshot: "s1"}, "mark cleared: the restore of snapshot s1 did not complete"},
		{Line{Kind: KindStartedAgain, Phase: PhaseNote, Changed: []string{"db", "app"}, Snapshot: "s1"}, "db and app started again, left stopped by snapshot s1, cut off"},
		{Line{Kind: KindStartedAgain, Phase: PhaseNote, Changed: []string{"db"}}, "db started again, left down by an earlier operation"},
		{Line{Kind: KindWriterEnded, Phase: PhaseNote, Service: "db"}, "the writer an import of db left running ended"},
		{Line{Kind: KindExport, Phase: PhaseStart, Service: "db"}, "the export of db's data started"},
		{Line{Kind: KindExport, Phase: PhaseEnd, Result: ResultOK, Service: "db"}, "db's data exported"},
		{Line{Kind: KindExport, Phase: PhaseEnd, Result: ResultRefused, Service: "db"}, "the export of db's data refused before anything changed"},
		{Line{Kind: KindExport, Phase: PhaseEnd, Result: ResultLiveServicesDown, Service: "db", Exit: &one, Down: []string{"app"}}, "db's data exported, but app did not start again (exit 1)"},
		{Line{Kind: KindExport, Phase: PhaseEnd, Result: ResultCut, Service: "db", At: AtStopped}, "the export of db's data was cut off with what it stopped down: the next release, sync, import or snapshot here starts it"},
		{Line{Kind: KindExport, Phase: PhaseEnd, Result: ResultCut, Service: "db", At: AtBefore}, "the export of db's data was cut off with nothing left stopped: nothing changed"},
		{Line{Kind: KindImport, Phase: PhaseEnd, Result: ResultOK, Service: "db"}, "db's data imported"},
		{Line{Kind: KindImport, Phase: PhaseEnd, Result: ResultFailed, Service: "db", Step: "write", Exit: &one}, "the import of db's data failed (its write step, exit 1)"},
		{Line{Kind: KindImport, Phase: PhaseEnd, Result: ResultCancelled, Service: "db", Exit: &one}, "the import of db's data cancelled before anything changed (exit 1)"},
		{Line{Kind: KindImport, Phase: PhaseEnd, Result: ResultCut, Service: "db", At: AtData}, "the import of db's data was cut off in its write: nothing runs on it until an import of db completes"},
		{Line{Kind: KindImport, Phase: PhaseEnd, Result: ResultCut, Service: "db", At: AtBefore}, "the import of db's data was cut off before its first write: nothing changed"},
		{Line{Kind: KindImportResolved, Phase: PhaseEnd, Result: ResultOK, Service: "db"}, "the import of db resolved: its data accepted as it is"},
		{Line{Kind: KindImportResolved, Phase: PhaseEnd, Result: ResultCut, Service: "db"}, "resolving the import of db was cut off"},
		{Line{Kind: KindSnapshot, Phase: PhaseStart}, "a snapshot started"},
		{Line{Kind: KindSnapshot, Phase: PhaseEnd, Result: ResultOK, Snapshot: "s2", Release: "r1"}, "snapshot s2 of r1 taken"},
		{Line{Kind: KindSnapshot, Phase: PhaseEnd, Result: ResultBusy}, "the snapshot gave up waiting for a lock, nothing changed"},
		{Line{Kind: KindSnapshot, Phase: PhaseEnd, Result: ResultCancelled, Snapshot: "s2", Release: "r1", Exit: &one}, "snapshot s2 of r1 cancelled (exit 1)"},
		{Line{Kind: KindSnapshot, Phase: PhaseEnd, Result: ResultCut, Snapshot: "s2", Release: "r1", At: AtTars}, "snapshot s2 of r1 was cut off in its tars: the next snapshot here finishes or removes it"},
		{Line{Kind: KindSnapshot, Phase: PhaseEnd, Result: ResultCut, Snapshot: "s2", Release: "r1", At: AtTaken}, "snapshot s2 of r1 was cut off once taken: its pruning may not have run"},
		{Line{Kind: KindSnapshot, Phase: PhaseEnd, Result: ResultCut, At: AtBefore}, "the snapshot was cut off before it stopped anything: nothing changed"},
		{Line{Kind: KindReleaseSnapshot, Phase: PhaseStart, Snapshot: "s2", Release: "r1"}, "release snapshot s2 of r1: its tars started"},
		{Line{Kind: KindReleaseSnapshot, Phase: PhaseEnd, Result: ResultOK, Snapshot: "s2", Release: "r1"}, "release snapshot s2 of r1: its tars done"},
		{Line{Kind: KindReleaseSnapshot, Phase: PhaseEnd, Result: ResultFailed, Snapshot: "s2", Release: "r1", Step: "tar", Exit: &one}, "release snapshot s2 of r1: its tars failed (its tar step, exit 1)"},
		{Line{Kind: KindReleaseSnapshot, Phase: PhaseEnd, Result: ResultCut, Snapshot: "s2", Release: "r1", At: AtTars}, "release snapshot s2 of r1 was cut off in its tars: the next snapshot here finishes or removes it"},
		{Line{Kind: KindSnapshotRemove, Phase: PhaseStart, Changed: []string{"s1", "s2"}}, "removing snapshots s1, s2"},
		{Line{Kind: KindSnapshotRemove, Phase: PhaseEnd, Result: ResultOK, Changed: []string{"s1", "s2"}}, "snapshots s1, s2 removed"},
		{Line{Kind: KindSnapshotRemove, Phase: PhaseEnd, Result: ResultFailed, Exit: &one, Changed: []string{"s1"}}, "removing snapshots failed (exit 1), after it removed s1"},
		{Line{Kind: KindSnapshotRemove, Phase: PhaseEnd, Result: ResultRefused}, "removing snapshots refused, nothing removed"},
		{Line{Kind: KindSnapshotExport, Phase: PhaseEnd, Result: ResultOK, Snapshot: "s1"}, "snapshot s1 exported"},
		{Line{Kind: KindSnapshotImport, Phase: PhaseStart}, "the import of a snapshot started"},
		{Line{Kind: KindSnapshotImport, Phase: PhaseEnd, Result: ResultOK, Snapshot: "s3"}, "a snapshot imported as s3"},
		{Line{Kind: KindSnapshotFinished, Phase: PhaseNote, Snapshot: "s2"}, "snapshot s2, cut off past its stopped pass, finished"},
		{Line{Kind: KindSnapshotDropped, Phase: PhaseNote, Snapshot: "s2"}, "snapshot s2, cut off before it was complete, removed"},
		{Line{Kind: KindSnapshotPruned, Phase: PhaseNote, Snapshot: "s1"}, "snapshot s1 pruned past keep"},
		{Line{Kind: KindSnapshotPruned, Phase: PhaseNote, Snapshot: "s1", Release: "r0"}, "release snapshot s1 pruned: its release r0 is gone"},
		{Line{Kind: KindDestroy, Phase: PhaseStart}, "the destroy started"},
		{Line{Kind: KindDestroy, Phase: PhaseEnd, Result: ResultOK}, "the environment destroyed"},
		{Line{Kind: KindDestroy, Phase: PhaseEnd, Result: ResultRefused}, "the destroy refused before anything changed"},
		{Line{Kind: KindDestroy, Phase: PhaseEnd, Result: ResultBusy}, "the destroy gave up waiting for a lock, nothing changed"},
		{Line{Kind: KindDestroy, Phase: PhaseEnd, Result: ResultCancelled, Exit: &one}, "the destroy cancelled before anything changed (exit 1)"},
		{Line{Kind: KindDestroy, Phase: PhaseEnd, Result: ResultFailed, Step: "data", Exit: &one}, "the destroy failed (its data step, exit 1): what it took down may be gone, and --destroy again removes the rest"},
		{Line{Kind: KindDestroy, Phase: PhaseEnd, Result: ResultFailed, Exit: &one}, "the destroy failed (exit 1) before it took anything down: nothing changed"},
		{Line{Kind: KindDestroy, Phase: PhaseEnd, Result: ResultOK, At: AtMadeAgain}, "the environment destroyed, then made again while the destroy ran, which keeps its uid"},
		{Line{Kind: KindDestroy, Phase: PhaseEnd, Result: ResultFailed, Step: "uid", Exit: &one}, "the destroy failed (its uid step, exit 1): the environment is gone, its uid perhaps not freed, and --destroy again frees it"},
		{Line{Kind: KindDestroy, Phase: PhaseEnd, Result: ResultCut, At: AtBefore}, "the destroy was cut off before it took anything down: nothing changed"},
		{Line{Kind: KindDestroy, Phase: PhaseEnd, Result: ResultCut, At: AtDestroying}, "the destroy was cut off before the environment's directory went: what it took down, its containers, volumes and images, may be gone"},
		{Line{Kind: KindDestroy, Phase: PhaseEnd, Result: ResultCut, At: AtRemoving}, "the destroy was cut off while it removed the environment's directory: what it took down may be gone, its directory perhaps with it"},
		{Line{Kind: KindDestroy, Phase: PhaseEnd, Result: ResultCut, At: AtMovedAside}, "the destroy was cut off while it removed the environment's directory: what is left of it stays moved aside, beside where the directory was"},
		{Line{Kind: KindDestroy, Phase: PhaseEnd, Result: ResultCut, At: AtRemoved}, "the destroy was cut off once the environment was removed: its uid's claim may be left"},
		{Line{Kind: KindReleasesRemove, Phase: PhaseStart, Changed: []string{"r1", "r2"}}, "removing releases r1, r2"},
		{Line{Kind: KindReleasesRemove, Phase: PhaseEnd, Result: ResultOK, Changed: []string{"r1", "r2"}}, "releases r1, r2 removed"},
		{Line{Kind: KindReleasesRemove, Phase: PhaseEnd, Result: ResultRefused}, "removing releases refused, nothing removed"},
		{Line{Kind: KindReleasesRemove, Phase: PhaseEnd, Result: ResultOK}, "no releases removed: those asked were gone already"},
		// Its ids all dropped (a claim's off their form): counted, never said gone already.
		{Line{Kind: KindReleasesRemove, Phase: PhaseEnd, Result: ResultOK, More: 3}, "3 releases removed"},
		{Line{Kind: KindReleasesRemove, Phase: PhaseEnd, Result: ResultFailed, Step: "images", Exit: &one, Changed: []string{"r1"}}, "removing releases failed (its images step, exit 1), after it removed r1"},
		{Line{Kind: KindReleasesRemove, Phase: PhaseEnd, Result: ResultCut}, "removing releases was cut off, nothing removed"},
		{Line{Kind: KindReleasesRemove, Phase: PhaseEnd, Result: ResultCut, Changed: []string{"r1"}}, "removing releases was cut off, after it removed r1"},
		{Line{Kind: KindPruned, Phase: PhaseNote, Changed: []string{"r1", "r2"}}, "releases r1, r2 pruned past keep"},
		{Line{Kind: KindPruned, Phase: PhaseNote, Changed: []string{"r1"}}, "release r1 pruned past keep"},
		{Line{Kind: KindFetchRecovered, Phase: PhaseNote, Release: "r3"}, "the fetch of release r3 was cut off: the release marked failed, what it fetched bookmarked"},
		{Line{Kind: KindMovedRemoved, Phase: PhaseNote}, "what a destroy cut off left moved aside removed"},
		{Line{Kind: KindLeftoverRemoved, Phase: PhaseNote, Env: "shop/", Changed: []string{LeftoverEnv}}, "shop/ removed with its .env: no environment is left in it"},
		{Line{Kind: KindLeftoverRemoved, Phase: PhaseNote, Env: "shop/eu/", Changed: []string{LeftoverImages}}, "shop/eu/ removed with its list of images left for a later pruning: no environment is left in it"},
		{Line{Kind: KindLeftoverRemoved, Phase: PhaseNote, Env: "shop/"}, "shop/ removed: no environment is left in it"},
		{Line{Kind: KindLeftoverEmptied, Phase: PhaseNote, Env: "shop/", Changed: []string{LeftoverEnv, LeftoverImages}}, "shop/ emptied of its .env and its list of images left for a later pruning: no environment is left in it, and it stays, in a directory not this user's"},
		{Line{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultBusy}, "the server's setup not applied: another setup held the setup lock"},
		{Line{Kind: KindUpgrade, Phase: PhaseEnd, Result: ResultBusy, Was: "0.1.0", V: "0.2.0"}, "devopsy upgraded from 0.1.0 to 0.2.0, its setup not applied: another setup held the setup lock"},
		{Line{Kind: KindProjectUsersSetup, Phase: PhaseEnd, Result: ResultOK, Changed: []string{"space", "config"}}, "the project users' setup applied: space, config"},
		{Line{Kind: KindProjectUsersSetup, Phase: PhaseEnd, Result: ResultOK}, "the project users' setup applied, nothing to change"},
		{Line{Kind: KindProjectUsersSetup, Phase: PhaseEnd, Result: ResultRefused}, "the project users' setup refused before anything changed"},
		{Line{Kind: KindProjectUsersSetup, Phase: PhaseEnd, Result: ResultBusy}, "the project users' setup not applied: another setup held the setup lock"},
		{Line{Kind: KindProjectUsersSetup, Phase: PhaseEnd, Result: ResultFailed, Changed: []string{"space"}}, "the project users' setup failed, after it changed space"},
		{Line{Kind: KindGC, Phase: PhaseStart}, "the server's clean-up started"},
		{Line{Kind: KindGC, Phase: PhaseEnd, Result: ResultOK, Changed: []string{"3 one-offs", "7 dangling images"}, Freed: 1_500_000}, "the server's clean-up removed 3 one-offs, 7 dangling images (1.5 MB)"},
		{Line{Kind: KindGC, Phase: PhaseEnd, Result: ResultOK, Changed: []string{"1 old util image"}, Left: 2}, "the server's clean-up removed 1 old util image; 2 things stay, for the next --gc"},
		{Line{Kind: KindGC, Phase: PhaseEnd, Result: ResultOK, Left: 1}, "the server's clean-up removed nothing; 1 thing stays, for the next --gc"},
		{Line{Kind: KindGC, Phase: PhaseEnd, Result: ResultCancelled, Exit: &one}, "the server's clean-up cancelled before anything was removed"},
		{Line{Kind: KindGC, Phase: PhaseEnd, Result: ResultFailed, Exit: &one, Changed: []string{"3 one-offs"}, Freed: 2000}, "the server's clean-up failed (exit 1), after it removed 3 one-offs (2.0 kB)"},
		{Line{Kind: KindGC, Phase: PhaseEnd, Result: ResultCut}, "the server's clean-up was cut off, nothing removed"},
		{Line{Kind: KindProjectUserAdd, Phase: PhaseStart, For: "shop"}, "adding project shop's user started"},
		{Line{Kind: KindProjectUserAdd, Phase: PhaseEnd, Result: ResultOK, For: "shop"}, "project shop's user added"},
		{Line{Kind: KindProjectUserAdd, Phase: PhaseEnd, Result: ResultRefused, For: "shop", Code: "W0002"}, "adding project shop's user refused before anything changed"},
		{Line{Kind: KindProjectUserAdd, Phase: PhaseEnd, Result: ResultFailed, For: "shop", Exit: &one}, "adding project shop's user failed (exit 1), nothing changed"},
		{Line{Kind: KindProjectUserAdd, Phase: PhaseEnd, Result: ResultFailed, For: "shop", Step: "uid", Exit: &one}, "adding project shop's user failed (its uid step, exit 1)"},
		{Line{Kind: KindProjectUserAdd, Phase: PhaseEnd, Result: ResultCut, For: "shop"}, "adding project shop's user was cut off: the add run again redoes every step"},
		{Line{Kind: KindProjectUserRemove, Phase: PhaseEnd, Result: ResultOK, For: "shop", Changed: []string{PartKeys, PartProcesses, PartKept}}, "project shop's user removed: its keys dropped, its processes ended"},
		{Line{Kind: KindProjectUserRemove, Phase: PhaseEnd, Result: ResultBusy, For: "shop"}, "removing project shop's user gave up waiting for a lock, nothing changed"},
		{Line{Kind: KindProjectUserRemove, Phase: PhaseEnd, Result: ResultFailed, For: "shop", Step: "end", Exit: &one, Changed: []string{PartKeys}}, "removing project shop's user failed (its end step, exit 1), with its keys dropped"},
		{Line{Kind: KindProjectUserRemove, Phase: PhaseEnd, Result: ResultCut, For: "shop", Changed: []string{PartKeys, PartProcesses}}, "removing project shop's user was cut off, with its keys dropped, its processes ended: the removal run again finishes it, as does the next edit or listing of the user's keys; the removal's marks hold the user until then"},
		{Line{Kind: KindProjectUserDestroy, Phase: PhaseEnd, Result: ResultOK, For: "shop"}, "project shop's user destroyed, with all it held"},
		{Line{Kind: KindProjectUserDestroy, Phase: PhaseEnd, Result: ResultFailed, For: "shop", Step: "images", Exit: &one, Changed: []string{"the removal", "the names"}}, "destroying project shop's user failed (its images step, exit 1), after the removal, the names"},
		{Line{Kind: KindProjectUserDestroy, Phase: PhaseEnd, Result: ResultCut, For: "shop"}, "destroying project shop's user was cut off: the destroy run again goes on from what is left"},
		{Line{Kind: KindProjectUserDestroy, Phase: PhaseEnd, Result: ResultFailed, For: "shop", Step: "removal", Exit: &interrupted, Changed: []string{PartMarks, PartKeys, PartProcesses}}, "destroying project shop's user failed (its removal step, exit 130), with its marks written, its keys dropped, its processes ended"},
		{Line{Kind: KindProjectUserDestroy, Phase: PhaseEnd, Result: ResultCut, For: "shop", Changed: []string{PartMarks, PartKeys}}, "destroying project shop's user was cut off, with its marks written, its keys dropped: the destroy run again goes on from what is left; the destroy's mark holds the user until then"},
		{Line{Kind: KindProjectUserDestroy, Phase: PhaseEnd, Result: ResultCut, For: "shop", Changed: []string{PartMarks, PartKeys, PartProcesses, PartKept, PartMarksCleared}}, "destroying project shop's user was cut off, with its marks written, its keys dropped, its processes ended, what the door kept for it removed, its marks cleared: the destroy run again goes on from what is left; the destroy's mark holds the user until then"},
		{Line{Kind: KindProjectUserDestroy, Phase: PhaseEnd, Result: ResultCut, For: "shop", Changed: []string{"the removal", "the host step", StepMarkGone}}, "destroying project shop's user was cut off, after the removal, the host step, the entry and the mark"},
		{Line{Kind: KindProjectUserRemove, Phase: PhaseEnd, Result: ResultCut, For: "shop", Changed: []string{PartMarks, PartKeys, PartMarksCleared}}, "removing project shop's user was cut off, with its marks written, its keys dropped, its marks cleared"},
		{Line{Kind: KindProjectUserDestroy, Phase: PhaseEnd, Result: ResultCut, For: "shop", Changed: []string{"the removal"}}, "destroying project shop's user was cut off, after the removal: the destroy run again goes on from what is left; the destroy's mark holds the user until then"},
		{Line{Kind: KindProjectUserRemove, Phase: PhaseEnd, Result: ResultCut, For: "shop"}, "removing project shop's user was cut off: the removal run again finishes it, as does the next edit or listing of the user's keys"},
		{Line{Kind: KindReboot, Phase: PhaseEnd, Result: ResultOK}, "the reboot asked, systemd took it"},
		{Line{Kind: KindReboot, Phase: PhaseEnd, Result: ResultRefused}, "the reboot refused before anything changed"},
		{Line{Kind: KindReboot, Phase: PhaseEnd, Result: ResultFailed, Step: "ask", Exit: &one}, "the reboot failed (its ask step, exit 1): the server did not reboot"},
		{Line{Kind: KindRebooted, Phase: PhaseNote}, "the server came back, on a new boot"},
		{Line{Kind: KindStillUp, Phase: PhaseNote}, "the server was still up when --reboot stopped waiting for it to go down"},
		{Line{Kind: KindAdminCode, Phase: PhaseNote, Code: "W0014"}, "said for the admin: W0014: the server's settings for project users cannot be read, so every project user is refused"},
	} {
		k, _ := KindOf(c.l.Kind)
		if got := k.Words(c.l); got != c.want {
			t.Errorf("%s %s %s: %q, want %q", c.l.Kind, c.l.Phase, c.l.Result, got, c.want)
		}
	}
}

// TestVarsWordsCountKeysNotNamed is a bug: a --vars set whose keys are all counted, none
// named (more, with no changed, as for names not of the form devopsy writes), says "nothing
// changed" though it changed them.
func TestVarsWordsCountKeysNotNamed(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		l    Line
		want string
	}{
		{Line{Kind: KindVarsSet, Phase: PhaseEnd, Result: ResultOK, More: 20}, "variables set: 20"},
		{Line{Kind: KindVarsUnset, Phase: PhaseEnd, Result: ResultOK, More: 3}, "variables removed: 3"},
	} {
		k, _ := KindOf(c.l.Kind)
		if got := k.Words(c.l); got != c.want {
			t.Errorf("%s: %q, want %q", c.l.Kind, got, c.want)
		}
	}
}

// TestRecordNames keeps a record's name and the two around it read back to their parts, and
// any other name in an environment's directory read as none.
func TestRecordNames(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]RecordFile{
		RecordName(KindRestoreData, 41):                {Kind: KindRestoreData, Pid: 41},
		RecordName(KindRelease, 41) + NewSuffix:        {Kind: KindRelease, Pid: 41, New: true},
		RecordName(KindReload, 41) + TakenInfix + "77": {Kind: KindReload, Pid: 77, Taken: true},
	} {
		if got, ok := ParseRecordName(name); !ok || got != want {
			t.Errorf("%s: %+v %v, want %+v", name, got, ok, want)
		}
	}
	for _, name := range []string{".devopsy-activating", RecordPrefix + "nothing.41", RecordPrefix + "release", RecordPrefix + "release.x", RecordPrefix + "release.41" + TakenInfix, ".devopsy-watch.41"} {
		if got, ok := ParseRecordName(name); ok {
			t.Errorf("%s read as a record: %+v", name, got)
		}
	}
}

// A removal's record holds what went, none of what its start asked, so an end that reads it, a
// cut's included, never names what was asked as removed; any other kind's holds its start whole.
func TestRecordOf(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{KindSnapshotRemove, KindReleasesRemove} {
		start := Line{Kind: kind, Phase: PhaseStart, Changed: []string{"r1", "r2"}, More: 3, Env: "shop/prod"}
		if r := RecordOf(start); len(r.Changed) != 0 || r.More != 0 || r.Env != "shop/prod" {
			t.Errorf("%s's record: %+v", kind, r)
		}
	}
	if r := RecordOf(Line{Kind: KindServerSetup, Changed: []string{"a"}}); len(r.Changed) != 1 {
		t.Errorf("a setup's record: %+v", r)
	}
}

// startRecord is a record at dir as a start leaves it: its fields, then a set's line.
func startRecord(t *testing.T, dir string, start time.Time) string {
	t.Helper()
	path := filepath.Join(dir, RecordName(KindRollback, 41))
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	l := Line{T: Time(start), Op: "1.a", Kind: KindRollback, Phase: PhaseStart, Env: "shop/prod", V: "v1", User: "deploy", Pid: 41}
	if err := WriteRecord(path, l); err != nil {
		t.Fatal(err)
	}
	l.Release = "r1"
	if err := WriteRecord(path, l); err != nil {
		t.Fatal(err)
	}
	return path
}

// An end is written once, by whoever takes the record first, from the record's last line (a
// set's), its took from the start; a record taken is not made again by a set that comes after,
// and a record with no fields (an operation killed before its start filled it) ends with no line.
func TestEndTakesTheRecordOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	if err := os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	g := Log{Path: log}
	start := time.Now().Add(-1500 * time.Millisecond).Truncate(time.Millisecond)
	path := startRecord(t, dir, start)
	now := time.Now()
	if !g.End(path, now, func(l *Line) { l.Result = ResultOK }) {
		t.Fatal("the record was not taken")
	}
	if g.End(path, now, func(l *Line) { l.Result = ResultCut }) {
		t.Error("a record was taken twice")
	}
	if WriteRecord(path, Line{Kind: KindRollback}) == nil {
		t.Error("a set made a taken record again")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("left %v beside the log", entries)
	}
	lines := strings.Split(strings.TrimSpace(readFile(t, log)), "\n")
	var l Line
	if len(lines) != 1 || json.Unmarshal([]byte(lines[0]), &l) != nil {
		t.Fatalf("the log: %q", lines)
	}
	if l.Phase != PhaseEnd || l.Result != ResultOK || l.Release != "r1" || l.Op != "1.a" || l.Pid != 41 || l.V != "" ||
		l.Took == nil || *l.Took != now.Sub(start).Milliseconds() || l.Msg != "the rollback to r1 went through" {
		t.Errorf("the end: %s", lines[0])
	}
	empty := filepath.Join(dir, RecordName(KindRelease, 42))
	if err := os.WriteFile(empty, []byte(`{"cut`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !g.End(empty, now, nil) || fileThere(empty) || strings.Count(readFile(t, log), "\n") != 1 {
		t.Errorf("a record with no fields: %q", readFile(t, log))
	}
}

// A record's name around it is a leftover once its lock is free, whatever pid its name has (one
// reused after a reboot keeps nothing); held, it is its script's, alive; a record itself never;
// a new name younger than NewAge never, whatever its lock (its maker may be about to take it).
func TestLeftover(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	live := os.Getpid()
	check := func(name string, held, want bool, age ...time.Duration) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if len(age) > 0 {
			then := time.Now().Add(-age[0])
			if err := os.Chtimes(p, then, then); err != nil {
				t.Fatal(err)
			}
		}
		if held {
			f, err := os.Open(p)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
				t.Fatal(err)
			}
		}
		r, ok := ParseRecordName(name)
		if !ok {
			t.Fatalf("%s: no record's name", name)
		}
		if got := Leftover(p, r); got != want {
			t.Errorf("%s (held %v): leftover %v, want %v", name, held, got, want)
		}
	}
	check(RecordName(KindRelease, 61001), false, false)
	check(RecordName(KindRelease, 61002)+TakenInfix+strconv.Itoa(live), false, true)
	check(RecordName(KindRelease, 61003)+TakenInfix+strconv.Itoa(live), true, false)
	check(RecordName(KindReload, live)+NewSuffix, false, true, 2*NewAge)
	check(RecordName(KindSync, live)+NewSuffix, false, false)
	check(RecordName(KindRestore, 61004)+NewSuffix, true, false, 2*NewAge)
	if Leftover(filepath.Join(dir, RecordName(KindReload, 61005)+NewSuffix), RecordFile{New: true}) {
		t.Error("a file gone is a leftover")
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func fileThere(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// A reader's test of a record's lock (OpenRecord's, shared, a moment) never reads as an
// operation's to the sweep: Locked waits it out and gets the lock; an operation's, held for its
// life, is still held when Locked gives up.
func TestLockedWaitsOutAReader(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	hold := func(name string, how int) (string, *os.File) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(f.Fd()), how); err != nil {
			t.Fatal(err)
		}
		return p, f
	}
	read, reader := hold(RecordName(KindRelease, 61001), syscall.LOCK_SH)
	time.AfterFunc(20*time.Millisecond, func() { reader.Close() })
	locked, f := Locked(read)
	if locked || f == nil {
		t.Errorf("a record a reader tested: locked %v, got the lock %v; want the lock", locked, f != nil)
	}
	if f != nil {
		f.Close()
	}
	live, script := hold(RecordName(KindRelease, 61002), syscall.LOCK_EX)
	defer script.Close()
	if locked, f := Locked(live); !locked || f != nil {
		t.Errorf("a record its script holds: locked %v, got the lock %v; want it held", locked, f != nil)
	}
}
