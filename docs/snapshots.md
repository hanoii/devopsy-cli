# Snapshots

A snapshot is a copy of an environment at one moment: its data, its code
and the images that ran on them. It is kept on the server, and it can be
brought back whole or as data alone.

```sh
devopsy @vm1:prod --snapshot     # a snapshot: every service with data stopped for the moment of its copy, code and images kept
devopsy @vm1:prod --snapshots    # list them (--borders: in a box, --no-borders: without); restore, remove, export or import one
devopsy @vm1:prod --snapshots restore <id>   # its data, code and images back, as a new release (--no-code: the data alone)
devopsy @vm1:prod --snapshots export <id> | aws s3 cp - s3://backups/prod.tar   # a snapshot off the server
```

## What a snapshot holds

`devopsy @<target> --snapshot` takes one of the environment. It holds:

- the data of every service with data (`devopsy.data=true`): its entries
  of `mnt` and its named volumes, as files, for any copy label, except
  the excluded ones;
- a copy of the current release: its code, and its images bookmarked so
  they stay on the server;
- the history of the images that ran on the data;
- `shared/.env`, so an export carries the environment's secrets.

The data is kept as plain `tar.zst` files, one per entry or volume, so it
can be restored by hand (`zstd -dc mnt.files.tar.zst | tar -x`). The tars
hold files, directories, symbolic links and sparse files with their
holes. Links are kept wherever they lead, including an app's absolute
ones. A restore makes the links as they were and follows none. It refuses
a link that would make a path a service bind-mounts lead out of its
entry, because Docker would follow it. FIFOs, sockets and device nodes
are left out, as no restore takes them, and hard links come back as
separate files.

## Taking one

A take stops, for one moment, every service with data, any service
writing what the snapshot copies (a worker writing the app's files,
labeled or not), and what depends on them. devopsy writes the compressed
tars (`zstd`) from the stopped data, then starts the services again and
waits until they are healthy. The downtime is the time the tars take.
Other services keep running: a service that holds visitors, like
drupal11's `alwaysup`, answers meanwhile.

There are two ways to make that moment shorter:

- Where the data clones by reflinks (its entries and volumes on an XFS
  or btrfs filesystem together with the environment's directory, with
  Docker's volumes bound onto it), the stopped pass only clones the
  data. That takes seconds for any size, a database too. The services
  start again, and the tars are made from the clone afterwards, with the
  services running. Then the clone is removed, and so is any mirror left
  from before. devopsy tries this before anything stops, with any
  settings.
- An environment with `snapshots: {mirror: true}` keeps a mirror of its
  data (`.mirror` among its snapshots, kept between takes). The data is
  first copied into it while everything runs, then copied again with the
  services stopped, this time only what changed. That second copy is the
  downtime, and the tars are made from the mirror afterwards, with the
  services running. A mirror suits data that stays put between the two
  passes, like uploaded files. For a busy database, whose written tables
  change within minutes and are copied again whole, use reflinks.

`--snapshots` says how the last take copied.

Until the services start again, a Ctrl-C or a lost session cancels the
take and starts them. A session lost as they start, before the take
went on, cancels it too: it is no snapshot until the next take or
release snapshot of the environment, which finishes it or removes it.
After that, the take finishes on its own, and `--log` shows how. If the take's devopsy on the server is killed
outright, the take starts what it stopped at once and says so. If the
whole session goes (a reboot), the next release, rollback, take, restore,
import, export or sync of the environment starts those services first,
and `--status` names them meanwhile. An import or a restore killed that
way after its first write also says so, with the mark it left and the
ways out.

A take is refused, with nothing stopped, when:

- a sync, an import or a restore left the environment incomplete, since a
  snapshot of it would restore as complete;
- the environment has no service with data;
- a service with data writes a bind mount from outside the project;
- a service with data has no entry or named volume (a database in an
  anonymous volume), so the snapshot would hold nothing of it;
- a symbolic link in an entry makes a bind source lead out of it, so the
  services could not start again;
- there is too little space for the tars, and for the mirror when the
  environment keeps one (measured first, with a tenth to spare).

## Where they go, and how many stay

Snapshots go in each environment's `snapshots/`, beside `shared/` and
outside it, because everything in `shared/` is linked into each release.
The server's `snapshots: root` can put them elsewhere, under
`<root>/<project>/[<instance>/]<environment>` ([Release
settings](config.md#release-settings)): on a network volume, for example,
so the data runs at full speed on the local disk and the backups live off
it.

The environment's `snapshots: manual: {keep}` says how many stay (3 by
default), up to the server's `snapshots: max_keep` (5 by default). An
environment with `snapshots: manual: false` refuses `--snapshot`, which
suits pull request environments, for example.

## Release snapshots

With the environment's `snapshots: {release: true}` (or `{release:
{enabled: true, keep: 2}}` with a count; `{keep: 2}` alone leaves them
off), every release that replaces a current one first takes a snapshot,
right before its switch, of the data as the replaced release left it:

- what a take stops is stopped (with a mirror, its second pass copies only
  what changed while the release fetched its images);
- the tars are written, or, with a mirror, made from it afterwards in the
  background;
- the services stay stopped until the new release's run step starts them
  under its code. devopsy starts what the run step leaves stopped, and
  says so. A restore's run step works the same way. One that still does
  not start fails the release, or the restore, once the rest of it went
  through (its after steps included): it stays live, and the error names
  what is down with the `up -d` that starts it.

The downtime is that stop, the switch and the `up`; without a mirror it
also includes writing the tars. A lost session or a Ctrl-C before the
switch cancels the release and starts the services again. A failure
taking the snapshot (too little space, a Docker error) fails the release
before its switch.

The snapshot belongs to the release before: `--snapshots` lists it as
`release`, beside that release's id. Once that release is gone, the
snapshot is removed at the next snapshot taken or removed. It is also
removed past `snapshots: {release: {keep}}`, which is 1, or `all` to keep
one for every release still kept. A release tried again after a failure
takes another snapshot, so with `keep` 2 or more, or `all`, the earlier
one still holds the data from before the failed attempt. An imported
release snapshot is kept as a manual one. What a release snapshot does in
the background (the tars from a mirror, these removals) goes to the
release's [snapshot log](releases.md#logs), which `--log` shows.

Restoring a release snapshot is a full return to that release, code and
data, after a migration gone wrong for example. With release snapshots
on, a restore also takes one first, of the data it replaces, so a restore
can be undone the same way.

No release snapshot is taken by a first release, by a rollback, which
leaves the data as it is ([Rollbacks bring back
code](images.md#rollbacks-bring-back-code)), on an environment that a
sync, an import or a restore left incomplete, or on one with no service
with data. devopsy says so in the last two cases. `releases: {keep: 1}`
with release snapshots on is an error, because the snapshot would go with
its release.

## Restoring

`--snapshots restore <id>` brings a snapshot back whole, as a new release
made from the snapshot's copy. A `--rollback` after it goes back to the
release before. The restore runs the restored release's `rollback:`
steps, else its `release:` steps. In order:

1. the tars are checked whole before anything stops. A warning says when
   their data may not fit where it goes (sparse files counted at full
   size). A disk filled midway leaves the services down and the
   environment marked;
2. the images are fetched: the pulled ones by their names, as the names
   point to now, and the snapshot's builds from its bookmarks;
3. every service with data and its dependents stop;
4. each entry and volume is emptied and extracted, with its history of the
   images that ran on it, its files on devopsy's uids given this
   environment's ([Owners in copies](data.md#owners-in-copies)), so a
   snapshot from another environment or server comes back on its own.
   Nothing is checked and `--accept-image` plays no part, as the data and
   its version come back together;
5. the switch, and the run step.

The restored release's `devopsy-target.env` takes the target's lines
from this server, because a snapshot from another server would name that
server. A snapshot of this same target keeps the config's variables as
its release had them. For a snapshot of another target (another project,
instance or environment), devopsy computes them again from the
snapshot's `config.yaml`, as a release does, for the target restoring
it: the restored release gets this target's values (its instance's
entry, the environment's own) and none of the other target's. Computed
again, they hold no value from a `config.local.yaml`, since a release
leaves that file on the machine it runs from: the next release from that
machine brings that file's values again. The restore is refused before
anything stops when devopsy cannot compute this target's variables from
the snapshot's `config.yaml`: the file is missing or invalid, it does
not have this target's environment, this target is an instance and the
snapshot's project has no instances, or this target is not an instance
and the snapshot's project needs one. The restore runs a release's
variables, names and networks checks on the snapshot's code ([Checks
before the switch](releases.md#checks-before-the-switch)) and reads the
imports again, as a release does ([Roles, exports and
imports](roles.md)), from what this server exports now. When a required
import's source is not running, the restore is refused before anything
stops.

To restore while the source is down, first set the import's variable
with `--vars set`: a variable the environment sets is not imported, and
the snapshot's code cannot be edited to drop the import. The variable
stays set, so no later release imports it until `--vars unset` removes
it. With `--with-env`, `--vars set` does not count, because the
snapshot's `shared/.env` replaces the environment's: set the variable
with `--vars-project set`, for every environment of the project on this
server, or restore without `--with-env`.

`--no-code` restores the data alone under the current release, then runs
its run step again. It is refused when the current labels no longer fit
the snapshot's (a service gone, or an entry another service mounts now),
or when the data's versions do not allow the snapshot's data ([Data and
its images](images.md#data-and-its-images); `--accept-image <service>`
runs it anyway). Restore the snapshot whole in that case.

`shared/.env` and a child's `shared/inherit.env` come back only with
`--with-env`; without it, devopsy names the keys that differ (of
`inherit.env`, those the restored release takes from its parent), since data
made under the snapshot's values (a database's password, from another
server) may not work with these. An `inherit.env` brought back sets
only what the environment's release takes from its parent ([Inherited
variables](syncs.md#inherited-variables)).
Before the prompt, which asks for the environment's full name (`--yes`
in CI), devopsy says that difference and whether the data may not fit,
read against the current release, while `--with-env` can still be
added. It also names the target a snapshot was taken of when that is
another project, instance or environment. With `--yes` all three come
before anything stops.

A restore completes once its run step has gone through. A restore cut
after its first write keeps down what it stopped. When its run step
fails, devopsy takes down what that step started and switches `current`
back, without restarting the previous release on the snapshot's data.
Either way the environment is marked, as after a failed import, until one
of these:

- the same restore again, which writes everything again;
- its data alone under the current release (`--no-code`);
- another snapshot restored;
- `--destroy`;
- on a child, `--reset`, or a `--sync` when the parent copies every
  service of the snapshot.

## Export and import

`--snapshots export <id>` writes a snapshot as one tar to stdout (`| aws
s3 cp - s3://...`); devopsy keeps no storage of its own. Takes,
releases and restores go on meanwhile, and a removal or a pruning leaves
the snapshot being exported in place, with a message.

`--snapshots import` stores a snapshot from stdin into the environment
named, under a new id, wherever it was taken: this environment or
another of the project, this server or another. It is checked
whole first: its tars as a restore checks them, nothing but files and
directories outside its code, and its list of images cut down to the
current release's services, each under that service's repository. Each
data tar is stored as devopsy read and checked it, written again, holes
included, so a restore extracts only what was checked. To
move an environment to a new server, release the project there first,
then import the snapshot and restore it (`--with-env` brings its
secrets).

Import only snapshots you trust. A full restore runs the snapshot's code
as the deploy user (its steps, its compose file, its Dockerfiles), and
`--with-env` applies its variables to any code that runs. A `--no-code`
restore runs none of its code, and its data is checked as in any restore.

Images stay out of an export. A restore of an imported snapshot fetches
the pulled ones as in step 2 of [Restoring](#restoring), and builds the
built ones from the snapshot's code.

## Removing them

`--snapshots remove <id>` removes one, with the images only it holds.
An id may be given by its start when only one snapshot starts so, and
only where devopsy asks first, showing the whole id: with `--yes` (a
restore's too) the id is whole, so a slip (`2026`, the start of every
id) removes nothing.
`--destroy` removes them all, and its prompt says how many.
