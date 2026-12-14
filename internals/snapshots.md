# Snapshots

`cmd/devopsy/snapshot.go` (a take's steps, run on the server as the hidden `--snapshot-step <word>`), `snapshot_restore.go` (a restore's), `snapshot_prune.go` (removals and pruning), `snapshot_operator.go` (the operator's `--snapshot`, `--snapshots` and `--restore`), `internal/remote/snapshot.go` (the scripts), the restore inside `activateScript` (`RestoreScript`), and the reflink helpers of `cmd/devopsy/clone.go`, shared with syncs.

## What a snapshot holds

- A snapshot is binary, always: every service with `devopsy.data=true`, whatever its copy label (`copy=none` included), its entries and named volumes as files minus `exclude`, and no `custom` script runs.
- A take is refused before anything stops when nothing has data, a data service writes a bind from outside the project (`cli.SyncService.OutsideBinds`), a service has data and mounts no entry or named volume at all (one whose `exclude` leaves nothing passes; a database in an anonymous volume would be held nowhere and restore as complete), the environment is marked, or the space is short (`du` in the util image, a tenth to spare, the tars and a mirror's missing part counted on the snapshot root's filesystem, where both live).
- A killed sync holder's files are settled into a mark before a take and before every restore (`settleSync`, as before an activation): a complete restore clears marks, so a snapshot of half-written data would come back as clean.
- The directory holds a release's copy, `code/` and its files without its own (`releaseOwnFiles`: the logs, the tokens proving the server's, which never leave the server in an export, and the tools, `images.ToolsFile`), its images listing bookmarked as `s<id>` (`images.Set.idOf`, `BookmarkFrom`), the manifest with `format` first (a restore refuses a format it does not know), and `data/` (the tars, `shared.env`, `inherit.env`, `data-images`, and `images`, every data service's window with something there as `ParentData` lines, `SnapshotData`, whatever its copy).
- Everything in it is written under `umask 077`: it holds the secrets.
- `images.Set.own` counts snapshots' bookmarks as the environment's own (`TestSnapshotBookmarks`): otherwise a rollback of a built image after a snapshot leaves its name on the newer image.
- An environment's scripts export `DEVOPSY_INTERNAL_SNAPSHOTS` and `DEVOPSY_INTERNAL_BASE` (`basePrelude`), which a `Set` reads when its own fields are empty; a server's scripts (`serverPrelude`: `--gc`, `--server-info`, `--project-users`, `--server-setup`) and a server named alone export neither: every devopsy a script runs takes them for the environment it acts on.
- Only a renamed directory is a snapshot: a take writes into `<id>.tmp/` and renames it when complete.
- The manifest's `copy` records how the take copied (`reflink`, `mirror` or `none`), and `--snapshots` says it of the last take here, never of an imported one.
- The manifest's names are single names (`readManifest`), and a restore extracts a volume by the name compose gives its key in the restored code, never the manifest's: an imported manifest is anyone's, and a crafted one could name another project's volume, emptied as root.

## A take

- The tars are made while the set is stopped unless the data clones by reflinks or a mirror is kept, the downtime their time, then the manifest; the tar step renames the snapshot into place, in every mode.
- The tars (`dataTars`, `tarInto`) hold only files, directories and links (`find ... | tar --null --no-recursion -T -`), hard links as files of their own (`--hard-dereference`), holes kept (`--sparse`, and `RsyncCopy`'s `--sparse` for the mirror and syncs, since holes written as zeros take more disk than the source), one `.tar.zst` per entry or volume with its members named plainly as the extraction matches them, `zstd -T0` under `nice` in the util image, written into the snapshot's directory mounted into the container and given to the deploy user, never through the container's stdout: Docker's stream is many times slower than a file.
- The tars' sources are mounted read-only where a mirror has them (`/m/mnt`, `/m/volumes/<key>`), so the tars are the same with or without one.
- One tar per entry, never one for all: an extracting container reads only its own.
- Each step runs in the release that is current when it starts (a take's steps and an import's `cd "$base/current"` in their subshell): the first pass holds no release lock, and a release switching current meanwhile would leave the stopped pass on the old release's labels with the new one's code.
- The set is stopped as a sync stops it (`stopSetFor`), every service with data, any service writing what is copied with or without a label (for a take a writable mount of a copied entry or any mount of a copied volume, for a restore any service of the current release mounting what it writes), and their dependents, in one stop and one start, recorded as `snapshot <id> <name>` lines (`readSyncRecord` keeps them as their own kind).
- A take whose stopped pass is killed outright starts them from its script at once, the locks still held; a take gone whole leaves them to the next settle (`settleStops`, internals/syncs.md), which starts only those the current release has and none on a marked environment.
- Every stopped pass holds the release lock exclusively, so a `snapshot` line a settle sees is a leftover by construction.
- A take's session is an activation's (`liveSession` with its words): before the end of the stopped pass a signal or a session gone cancels it and the services start again (each step runs in the background, the shell forwarding the signal, since the watcher signals the script alone where it leads no group); past it the take goes on, its output in the current release's server log (`followOutput`, tag `snapshot.<id>`), but where its watcher took the session for gone before its disarm (the disarm's `mv` failing, its `.fired` there): it exits 130 before its tar step, its end the watcher's `cancelled`, and the next holder of the snapshot lock finishes what it left. Every take leaves its snapshot `<id>.tmp` past its stopped pass, a plain take's complete with its tars (`devopsy-tarred`), and only the tar step renames it, so such a take is never in place.
- What stops services to start them again is gated before it stops anything (`gateBeforeStop`, internals/data.md).

## Reflinks and mirrors

- Reflinks come first, whatever the setting (`takeCopy`, over `clone.go`'s `reflinks`, `cloneData` and `removeClone`): before anything stops, `reflinks` clones one file of each entry and volume into `$base/snapshots/.clone` with `cp --reflink=always`, as root in the util image readied first, and removes it; where all clone, the stopped pass clones the data there (`cloneData`, `cp -a --reflink=always`, marked `.devopsy-complete` with the id), the tars are made from the clone afterwards (`snapshotTar`), and the clone goes once the snapshot is renamed (`removeClone`, as root).
- The clone lives on the release root's filesystem, never the snapshot root's: reflinks never cross filesystems.
- A clone that fails though the check passed falls back to the tars from the stopped data: a filesystem that refuses one file must not fail every take there.
- `--destroy` removes `.clone` as root.
- A take that clones removes a leftover mirror.
- No reflinked copy is kept past the take: a database writing over one fragments its files.
- With `snapshots: {mirror: true}` a take runs two rsync passes into a kept mirror, `.mirror` among the environment's snapshots under the snapshot root (`mnt/`, `volumes/`, root's), pass 1 while everything runs, pass 2 stopped, the services started, then the tars from it (`snapshotTar`, `tarInto`) into `<id>.tmp/`: a backup volume keeps the mirror, never the data disk.
- The server's `snapshots: {mirror: false}` wins over the environment's (`takeMirror`): a take asking for one goes on without it, warned.
- A take without a mirror removes one left from before (`removeMirror`, as root), said.
- The mirror's rsync is the sync's (`rsyncEntry`, `rsyncVolume`: `--modify-window=-1`, `--no-D`, exit 24 a notice).
- The stopped pass of a mirror take ends by writing `.mirror/.devopsy-complete` with the id, and a take that writes its tars while stopped (the plain take, and a reflink take that fell back) writes `devopsy-tarred` into its `.tmp` once all its tars are there: a mirror take's tars come after its manifest, so the files alone never tell a complete `.tmp` from a cut one.
- A holder of the snapshot lock settles the leftovers (`snapshotLeftovers`), after it swept the cut takes' and release snapshots' records (internals/activity.md): a `.tmp` with its manifest and listing whose id the mirror's or its clone's `.devopsy-complete` names is finished from there; one with its manifest, listing and `devopsy-tarred` is renamed; any other `.tmp` is removed with its bookmarks, and so are a killed import's `.import.*`, a dead check's FIFO directory, a check's `.reflink.*` and a clone without its `.tmp`.

## Locks

- One order everywhere, release (fd 9), sync (fd 5), snapshot (`.devopsy-snapshot.lock`, fd 6), image (fd 8): none is waited for while a later one is held.
- A take holds the snapshot lock alone for pass 1, the release, sync and snapshot locks for the stopped pass, then the snapshot lock alone for the tars: a release never waits minutes for a tar.
- A restore holds the snapshot lock from before it reads the snapshot to its end, and pruning keeps the snapshot a restore's mark names: a take's prune would otherwise remove the snapshot a restore is reading.
- `--destroy` takes all four.
- `--status` says "snapshot" while a take holds its holding file and the lock (`SnapshotRunning`), never on the file alone, and every other holder of the lock removes a holding file a killed take left (`snapshotLock`).
- A release snapshot writes the holding file once it has its id, its detached tar keeping the lock to its end: `--snapshots` otherwise lists it INCOMPLETE meanwhile.
- The unit tests' fake `flock` locks nothing unless `FAKE_REAL_FLOCK` names the real one.

## A full restore

- A full restore is an activation of its own kind (`RestoreScript`, `activateScript` with its `RestoreOptions`): a new release with the server's id, made from the snapshot's copy (`make-release`), its images restored from its bookmarks as a rollback's (`img restore`, built again when gone), its steps the restored release's `rollback:` else `release:` (`--release-steps restart`), and `--check-mounts restored`.
- `make-release` copies the snapshot's `code/` and, of the release's files, only `devopsy-target.env` (its own lines but the target's, `remote.TargetWhereLines`, which are the current release's, each config line's origin comment with it, and neither's imports, `mergeTargetEnv`, the restore reading its own, internals/roles.md) and the record (naming the snapshot), never a mark the snapshot carries, then makes the release pending.
- A full restore of a snapshot of another target writes its config lines again, from the snapshot's `config.yaml` for the target restoring it, by what a release writes them with (`remote.ConfigTarget`, `targetEnv`, in `restoredTargetEnv`), never by a reading of its own, and one of the same target, or naming none, keeps the snapshot's lines as they are: the source's lines are another target's values (an instance's entry, an environment's own), and a target's own may come from a local config, which the snapshot's code does not hold.
- A snapshot's config with no place for the target restoring it (no such environment, none for its instance) refuses the restore in `make-release`, with the config's own error, before anything is made or stops.
- A restore across targets is told by `snapshotSource` alone (the snapshot's project, instance or environment differing from the current release's, whatever its server, each read from its `devopsy-target.env`), for the lines it writes and for what it says.
- The tars are checked whole before anything stops (`check-tars`): `zstd -dc` in the util image into a FIFO beside the snapshots, never its stdout (`unzstd`), into `tarEntriesIn`, the reader holding a writer of its own so it never waits on a container that never opened it, a container of the check's name removed first (a check killed outright leaves one blocked on the FIFO, and its FIFO's directory goes with the leftovers; every check holds the snapshot lock), and Docker's failure the one said.
- The sizes are summed for a warning when the data may not fit (`restoreSpace`: per filesystem, more than its free space plus what the restore replaces there, from `df` and `du` in the util image, existing volumes only), a warning, never a refusal.
- The checks are an import's (internals/export-import.md), except that a symbolic link's target is the data's own wherever it leads.
- A link that makes a bind source of the code that will run lead out of its entry is refused (`linkAtBind`, `tarLinks.walkMnt`, walked through the tar's own links as the host resolves them in `mnt`), checked in that code (`$code` for a full restore, current for `--no-code`); every release and rollback refuses such a bind too (`LeavingBinds`, internals/data.md), since the data outlives the code.
- Each tar is one entry or volume of the manifest's kind, restored only where the restored code's services with data have it, an entry of another kind than its tar or a symlink refused as an import refuses them.
- A volume a restore writes that Docker lacks is made before anything stops, by the restored code's compose (`ensureVolumes` in the restored release's `code/`), never the current release's, which may lack its service or give it other options.
- On a marked environment a restore refuses when any entry or volume there now of a service with data, current or restored, is absent from the snapshot: the restore clears the mark, so it must write all of each, as a sync does.
- A full restore checks nothing (`img restore --restore`, `NoCheck`), its data and history coming back together, and derives its holds against the snapshot's window; a `--no-code` restore is checked against it (`--check-images --restore`, `RestoreLanding`), the image a service is held on now counting as well as its release's own.
- A `--no-code` restore asks the server's door's judge too, before anything stops (`--check-start`, with `--check-images` in `startChecks`, internals/reload.md), and a full restore before its images, after `--check-mounts restored` and `check-tars` (internals/releases.md); a take is never judged, nor a release snapshot: a take starts what it stopped with `compose start`, which no vet sees, and what a release snapshot stops the new release starts, judged in its own checks.
- The data is written between the images and the switch (`restore-data`), past the point of no return, right after `followOutput` and its marker: a failure of the step settles the fetch (`img undo`) and goes `not_live`, the current release running its own images by its bookmarks.
- `restore-data` stops the set, writes a restore mark right before the first write, extracts each entry and volume with the import's own code (`extractEntry`, containers of the `import` task, internals/data.md), moves `--with-env`'s files into place and lands (`snapshotLanding`, internals/images.md), a service the manifest holds nothing of keeping its data and history; a failure before its first write starts the set again, and from the first write the set stays down under the mark (internals/export-import.md, Marks, for how a failure is said).
- The mark and the record of what it stopped go, the record whole, only once the run step went through (`restored`): cleared by the data step, a shell killed before the run step would leave the set down unmarked.
- A run step that fails takes down what it started (`firstDown`) before current goes back, and the restart skips the marked environment (`RestoreFixes`, naming `--no-code`): the failed step's services must not run on the restored data.
- A full restore never marks the release it leaves as rolled back: a rollback after it goes back there.
- A restore that fails past its first write ends on one error: the server's, when one reached the operator (`remote.Call`'s `ErrorSeen`), else the operator's saying what its mark left (`restoreOutcome`, reading the mark after the session), since its output after the point of no return goes through a file on the disk it may have filled; the activation's `not_live` says nothing (`NotLiveTold`).
- `--with-env` brings `shared/.env` and `inherit.env` back, the loader taking of `inherit.env` only what the release takes (internals/inherit.md), whatever server the snapshot came from; without it the keys that differ are said (`envDiffers`, of `inherit.env` those the release the restore runs takes: a full restore's, the snapshot's code; a `--no-code` one's, the current release), before anything stops.
- At a terminal (no `--yes`), a look before the question (`RestoreLookScript`, `--snapshot-step restore-look`), announced, says the difference and the space against the current release's labels, changing and refusing nothing, and the restore then says neither again (`RestoreLookedEnv`) only when the look exits 0, having looked at everything: the restored code is not made before the question, and the tars are read twice, accepted.
- The look runs under the snapshot lock, never waiting for it (held, it skips), since its containers are named for the snapshot and each check of a snapshot's tars removes a leftover of its name; without a terminal only the `.env` difference is said (`restore-look ... env`, no tar read, no lock), so `--with-env` can still be added, the question refusing anyway.
- A restore, full or `--no-code`, says where its snapshot comes from when that is another target (`saySnapshotSource`), as info, both by their resolved addresses, wherever it says the keys that differ, `--with-env` or not (the look, the look without a terminal, and before anything stops when no look said it).

## `--no-code`

- `--no-code` (`RestoreDataScript`) restores the data under the current release, never as an activation: the watcher, the locks, `check-fit`, the tars checked, `waitBeat`, then the data step and the deployed run step again, then `restored`, the output followed from the disarm on.
- `check-fit` refuses, naming each mismatch, when the current labels do not fit the manifest (a service gone or without data, an entry or volume no longer its own or another's now) and, on a marked environment, when a current data service or any of its entries and volumes is absent from the snapshot.
- A `--no-code` run step that fails takes down what it started (`firstDown`), as a full restore's does.

## The restore mark

- A restore's mark (`remote.IncompleteRestore`, its `From` the snapshot) is branched on by every reader of marks (`markRefusal`, the restart skip, `syncBlock`, `ImportScript`, the operator's release check, the parent check, `--status`, `--export`'s warning, `--import`, and `--resolved`, which refuses it as for imports only), with `RestoreFixes`.
- The snapshot a restore's mark names stays until the mark goes, and a mark that does not read keeps every snapshot (`restoreMarked`): pruning removes none, and `--snapshots remove` refuses.
- A release snapshot goes only once its release is not there; a release that does not stat for another reason keeps it and stops the pruning (`pruneGone`).
- A sync clears it only by copying every service of the snapshot, all of each: the child's list prints a `!restore` line per service from the manifest, and the push checks each with `copiesService`, refusing before it stops anything otherwise.
- A cut copy over a restore's mark stays partial and the mark stays the restore's: a sync's copy mark over it would let the next plain sync clear it.
- Every sync needs `restoreMarkNeed` of the parent's devopsy (`syncPreflight`), so a parent that cannot read the mark refuses before anything changes.

## Export and import

- An export is one outer tar of the snapshot's directory on stdout, and an import reads one from stdin.
- An export holds its snapshot's directory locked (fd 7, shared, taken under the snapshot lock, which goes before the tar), and a removal or pruning skips a snapshot it finds locked (`removeSnapshotDir`): nothing waits for an export, which lasts as long as its pipe.
- A release that waits for the sync or snapshot lock in vain fails through `not_live` (`lockWaitOr`), never a bare `exit 75` leaving it pending.
- An import is gated (`lockedGate`, `--stdin-guard`), never `--import`'s marker and byte (storing a snapshot stops nothing), and extracted beside the snapshots (`receive`: GNU tar, the same stream read by `archive/tar` to its end-of-archive blocks, since GNU tar takes a stream cut at a member's boundary for complete; modes as the tar has them, `-p`, never the import's umask 077, which would strip the code's, which a restore runs).
- Outside its `code/` an imported snapshot holds nothing but files and directories: a link among its own files would have the import read and write another snapshot's manifest.
- An imported snapshot is checked whole as a restore checks (`imported`), its tars only (no pull, no space warning), each data tar replaced by the copy of what was checked (`copyTar`, internals/export-import.md), and its `code/` is trusted by design (a full restore runs it).
- Its image listing is cut to the current release's services, each kept under that service's repository here, and its image ids cleared (`images.FilterImported`): the other server's images are bookmarked by them, and a crafted listing could have the server pull and tag another repository's image, and a removal strip names of images nothing else held.
- A tools file an imported tar carries is removed (`images.FilterImported`): its removal would strip the names a crafted line gives.
- An imported snapshot is renamed under a new id, its images bookmarked where the server has them, a release snapshot made a manual one (its release is not here, and pruning would take it for one whose release went), and its manifest marked `imported`.
- Images stay out of exports: a member of the outer tar needs its size first, so `docker save` would spool gigabytes on the server; a restore pulls the pulled ones by name, as any release's, and builds the built ones from the snapshot's code.

## Keep and pruning

- The environment's `snapshots: manual: {keep}` (3) is sent by the operator (`DEVOPSY_INTERNAL_SNAPSHOT_KEEP`, and its `mirror:` as `DEVOPSY_INTERNAL_SNAPSHOT_MIRROR`), at most the server's `snapshots: max_keep` (5).
- Pruning runs after each tar, under the snapshot lock, the image lock taken only when free (else the next take prunes).
- `--snapshots remove` waits for the image lock, and refuses the snapshot a restore's mark names.
- A changed `snapshots: root` leaves the old snapshots unseen, accepted: finding them would need a sweep of Docker's bookmarks, which no removal does, `--gc` included, which goes by each environment's snapshots where the settings put them.
- `--destroy` removes every snapshot, bookmarks first, the mirror as root, the snapshot root's directory too, and says how many.

## Release snapshots

- `snapshots: {release: true|{enabled, keep}}` (off; keep 1 or `all`, `KeepAll`; sent as `DEVOPSY_INTERNAL_SNAPSHOT_RELEASE_KEEP`) makes an activation replacing a current release, and a restore, full or `--no-code`, take a snapshot of the data it replaces, from the release replaced in `$base/current`; rollbacks take none.
- The checkout's config decides, as for a release's `keep`.
- `releaseSnapshotSetup` runs before the fetch, in this order:
  1. A killed holder's files settled (`settleSync`, since a release that syncs runs no `partialGuard`).
  2. The snapshots' settings exported (`snapshotEnv`); the bookmarks and the detached pruning take the server's image lock themselves (`serverImages`, internals/images.md).
  3. The effective releases `keep` checked (1 would prune the snapshot with its own release; `releases: keep: 1` with them on is a config error too).
  4. The sync and snapshot locks (release, sync, snapshot, then the fetch's image lock).
  5. `release-check`, the leftovers first, as a take's: `remote.SnapshotSkippedExit` is no release snapshot, said (a marked environment, nothing with data), and the release goes on; any other failure, the space check's included, cancels the release (`not_live`).
  6. The id, the server log made, and `not_live`'s hook, which starts the record's `snapshot` lines again on every failure before the switch, the write after the fetch included.
- Inside `fetch_release`, before its disarm, so that a session gone or a signal still cancels: the mirror's first pass beside the fetch (a background job, waited for), then `release-stopped`, which leaves the set stopped for the run step's `up` to start under the new code and names it in the new release's `devopsy-snapshot-stopped`, then `release-tar` detached (`setsid`, `nice`, its output to the release's server log, fd 6 alone kept).
- `release-tar` makes the mirror's tars and, once the activation's pid is gone, prunes both kinds and every release snapshot whose release is gone (`pruneGone`, which `--snapshots remove` runs too once one of the snapshots it was asked went, an interrupt cutting it only between its ids or in one's removal, never once the last went: `removeAsked`, its prune under the same interrupt, one taken during the last id or in the prune skipping the rest of the prune, left to the next take, removal or `--gc`), waiting up to 10 minutes for the image lock the activation held; it keeps the snapshot lock to its end, so a take or a removal meanwhile waits.
- Every release snapshot counts towards `keep`, and a release tried again keeps its own: the one before a failed run step holds the only copy of the data from before it.
- Only a holder of the snapshot lock prunes: a release removed by anything else (pruning, `--releases remove`, release snapshots since turned off) leaves its snapshot to the next take, removal or `--gc` (which takes each environment's lock only when free, `trySnapshotLock`, and prunes as `--snapshots remove` does, `pruneGone`), since an activation calling a snapshot step would make every release need a server with snapshots.
- At the switch `release-record live` turns the `snapshot` lines into the release's `stop` lines, kept down by a mark and by a settle inside its own activation (`HeldStopsEnv`; any other settle starts them as leftovers, internals/syncs.md).
- Once something started them, the run step or the restart of the release before, `release-record done` removes those lines, first starting what of them the run step left exited (`startLeftDown`, said, since a run step need not `up` every service), one whose container another image than the release's holds made again (`images.Recreate`, as `restoreServices` does).
- What `startLeftDown` could not start stays in the record, past a release snapshot and past a restore, for whatever takes the lock next: the warning alone leaves it down for good.
- What `startLeftDown` could not start fails the operation once the rest of it went through: its step names them in `remote.LeftDownFile` and exits `remote.LeftDownExit`, its script notes them at once (`act_left_down`) and ends `live-services-down` after its after steps, exit 1, a new release's `remote.LiveServicesDownExit`, on which its operator runs the local after steps before it exits 1; in the restart of the release before it ends `rolled-back-down` (internals/activity.md).
- `startLeftDown` brings up what it finds with no container, since devopsy stopping it says it ran (for example after a restore's failure past its switch took them down), where an unrecorded service with no container was removed on purpose.
- A cut sync's copy or a failed restore keeps the lines down, the record saying so.
- A restore's data step turns them into its own once its mark is written, kept down under it; a mark that cannot be written leaves them the snapshot's, which the hook starts.
- A `--no-code` restore traps INT, TERM and HUP around its release snapshot, so a cancel starts the set again (`rd_unsnap`) rather than killing the shell.
- Without a mirror or reflinks the stopped pass writes the tars, so a release is down for them: `mirror: true` or a reflinking filesystem is what large data needs.

## Gates

- The hidden `--snapshot-step` is a feature flag, so an older server refuses every snapshot script before anything changes.
- Release snapshots are a named feature, `release-snapshots`, found by `--snapshot-step release-` (`ReleaseSnapshotsFeature`): a server with manual snapshots only refuses a release with them on once its activation starts, after the upload, accepted, since an activation's needs are checked by its own session and the upload's by the upload's (internals/releases.md).
- What came with release snapshots is under the same name: the mounts check's words after `restored` (`restart`, a restore's snapshot); the `UtilImage` tag in a script's text is a named feature of its own (`util-image-5` for `devopsy.internal/util:5`, internals/data.md), so every activation needs it, since a devopsy without the tag never readies it.

## Tests

- The scripts run against the fake docker in `cmd/devopsy/snapshot_test.go` (take, interrupt, keep, list, remove, restore, a cut restore, `--no-code`, leftover lines, the mark's readers, a sync over a restore mark, export and import, `--destroy`, without a mirror, release snapshots and their cases, a restore's, a restore's imports and names checks), the images' bookmarks in `internal/images/snapshot_test.go`, and end to end a take and a full restore with real Docker, a snapshot moved to another server with a mirror, release snapshots both ways and reflinks on an XFS loop device (`e2e/snapshot_test.go`, `TestSnapshotReflinkE2E`).
- The fake docker clones by reflinks only under `FAKE_REFLINK=1` (and fails the clone under `FAIL_CLONE=1`); the e2e image has `xfsprogs` for the loop device.
