package cli

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/howto"
	"github.com/hanoii/devopsy-cli/internal/layout"
	"github.com/hanoii/devopsy-cli/internal/skill"
	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// devopsy's help: the bare usage, each flag's own (RemoteCommandHelp) and --debug's.

// RemoteCommandHelp is the detailed help of each flag that has one, shown by
// `devopsy [@<target>] <flag> [<words>] --help` (HelpAsked); its Usage lines
// are the flag's usage in a usage error (FlagUsage).
var RemoteCommandHelp = map[string]string{
	"--sync": `Usage: devopsy @<target> --sync [--accept-image <service>,...] [--yes]

Replaces a child environment's data (shared/mnt, and what its services
hold) with its parent's, then runs its release's run step. A child is an
environment with parent: in config.yaml; its first release syncs on its
own, between switching current and the run step (--release-no-sync skips
that), so --sync is for resyncing later. Nothing goes through this
machine: the parent's server copies into the child's.

  environments:
    prod:
      inherit: [DATA_DATABASE]   # variables every child gets
    dev:
      parent: prod

  --accept-image <service>,...
                    a data service whose devopsy.data.version is lower
                    than the parent's data's (or another tag at it) runs
                    on the copy anyway, its history starting over:
                    refused otherwise, every sync (a custom copy is
                    never checked)
  --yes             do not ask for the environment's name (CI)

Services opt in, with labels on compose services, read by each side from
its own release. A sync is an export of every service with data on the
parent and an import of each on the child:

  devopsy.data=true    it has data (false, or no label: none, neither
                       copied nor touched), copied as:
  devopsy.data.copy=volumes
                       the default: its entries of .devopsy/mnt rsynced
                       (rsync -a --no-D --delete --numeric-ids
                       --modify-window=-1: no device nodes or FIFOs,
                       times to the nanosecond, as root in devopsy's own
                       image, devopsy.internal/util, built on each server), an
                       entry the child owns as its owner's
                       (devopsy.mnt.owner, --chown)
  devopsy.data.copy=custom
                       the parent's data capability's export writes it to
                       stdout, into a file on the child's side; once the
                       export succeeded, the child's import reads it (a
                       database dumped and loaded). No version is checked
                       and the child's history of its images stays: the
                       dump loads through the image that runs there, so
                       the data is that image's
  devopsy.data.copy=none
                       never copied: the child keeps its own
  devopsy.data.exclude=<entry>[,<entry>...]
                       entries of mnt a service with data mounts that are
                       not copied through it anyway (an access log)
  devopsy.data.stop=never|own|import|always
                       when it is stopped, for the whole sync: never (the
                       default); own, while its own data moves (a
                       database copied as files: on both sides); import,
                       while any data is imported (an app: on the child);
                       always, on both sides. own and import are not
                       nested: always is both. What depends_on a stopped
                       service stops with it.

What runs where:
  - the child's server, under its release lock: the prepare child hook,
    its own, import and always services stopped with what depends on
    them, then it waits for the copy; after it, they start (and become
    healthy), the finish child hook runs, then the run step. A failed
    copy restores them and skips the run step; one cut halfway keeps
    them down until a sync completes.
  - the parent's server, under a shared hold of its lock (its releases
    wait): prepare parent, its own and always services stopped with what
    depends on them, the rsync, each stream (export, then the child's
    import: its service brought up first unless stopped), its services
    started, finish parent.

The child stops its set before it knows what the parent copies: with
nothing to copy, its import services were down for a few seconds.

Without any labeled service there is nothing to sync; the run step still
runs.

On one server, one container copies between the two directories. Across
servers, the parent's runs an rsync daemon for the copy and reaches the
child's over SSH with a key made for that sync, which only does its requests
there while it runs: no agent is forwarded, and the child's host must be
reachable from the parent's as ssh -G resolves it ` + vocab.Operator.On + `
(no ProxyCommand or ProxyJump). Both sides are project users, or neither.

The parent comes from the child's instance and the usual server variables
(DEVOPSY_SERVER_<INSTANCE>__<PARENT>, DEVOPSY_SERVER_<INSTANCE>__,
DEVOPSY_SERVER_<PARENT>, DEVOPSY_SERVER), never the child's server:
without one the sync fails naming the variable, which a command line can
set for one command (DEVOPSY_SERVER_PROD=vm1 devopsy @vm2:dev --sync). A
sync copies from the parent alone.

Before copying, the variables the parent's inherit: names are read from
its server's .env files (shared/.env, its inherit.env, the instance's,
then the project's, nearest first) and written as the child's
shared/inherit.env, those the child's own release names in that
inherit: alone; names are printed, never values. Nothing else of the
parent's server's .env reaches the child. On a sync they go to a
pending file the sync reads (labels from them follow the parent's at
once) and replace shared/inherit.env once the copy is in.

The data capability (capabilities/data): prepare and finish on both
sides, export on the parent's and import on the child's for the custom
services (devopsy --debug capabilities). Asks for the environment's name,
unless --yes. The log goes with the current release: devopsy @<target>
--log. One service alone, from anywhere to anywhere: --export, --import.
To start a child over instead: --reset.
`,
	"--reset": `Usage: devopsy @<target> --reset [--accept-image <service>,...] [--yes]

Starts a child environment over from its parent: a --sync that first
throws away everything of the child's a sync leaves (every container,
of every profile, its named volumes, every entry of shared/mnt, not
only the ones the labels copy), then copies the parent's data in as
on a first release and runs its release's run step. Its release, its
images and its shared/.env (its secrets) stay. The way out of data
nothing else fixes: a sync or an import that did not complete, a copy
of what the parent no longer has.

  --accept-image <service>,...  as for --sync
  --yes             do not ask for the environment's name (CI)

Everything a sync checks comes first, and the child is wiped only at
its first write: a parent that refuses or cannot be reached leaves it
as it was. Cut after that, it is down and marked, like a sync cut
mid-copy, until a sync or a reset completes. A parent with no data
to copy refuses. Children only: on an environment without a parent,
--destroy and a release start it over. Asks for the environment's
name, unless --yes.
`,
	"--export": `Usage: devopsy [@<target>] --export <service>

Writes a service's data to stdout, the way its devopsy.data.copy label says;
everything devopsy says goes to stderr. With a target, in its current
release on the server, under a shared hold of its release lock (a
release waits) and its sync lock (a sync from it waits), the data coming
through SSH.

  custom   the data capability's export <service> (a dump)
  volumes  a tar of the entries of .devopsy/mnt it mounts and its named
           volumes (devopsy.data.exclude honored), made as root in
           devopsy.internal/util with numeric owners and modes: files,
           directories and links only

Stopped meanwhile, then started again: the service when it is labeled
devopsy.data.stop=own or always, every always service, and what depends
on those (devopsy says what and why). An export of a database labeled
own, copied as files, stops its app too.

A service without data (no devopsy.data=true), or with
devopsy.data.copy=none, is refused. --import reads what --export writes,
so data goes from one environment to another without a project command:

  devopsy @prod --export database | devopsy --import database
  devopsy @prod --export storage > storage.tar
  devopsy --export database > database.sql
`,
	"--import": `Usage: devopsy [@<target>] --import <service> [--yes]
       devopsy @<target> --import <service> [--accept-image <service>] [--yes]
       devopsy @<target> --import <service> --resolved [--yes]

Replaces a service's data with stdin, what --export wrote, the way its
devopsy.data.copy label says. stdin goes to a file first (under .devopsy/
` + vocab.NoTarget + `, next to the environment on a server); only once it
is all there does anything change, and the file is removed afterwards.

  custom   the data capability's import <service> reads it, with the
           service brought up first (--no-deps) unless stopped, and
           down again after if it was
  volumes  a tar: each entry of mnt and named volume it carries is
           emptied, then extracted as root in devopsy.internal/util, owners and
           modes as they were, and an entry its labels own given to its
           owner (devopsy.mnt.owner). A truncated tar, one carrying
           entries the service does not mount, or one whose links make
           a bind source lead out of its entry, changes nothing

A volumes tar from --export carries its data's history of versions. On a
target, the service's devopsy.data.version (and a pulled image's tag) is
checked against it before anything stops, as a sync checks its
parent's: a version lower than the data's, or another tag at it, is
refused. --accept-image <service> runs it on the data then, its history
starting over. Each side runs its own image. A tar without it (made by
hand) and every import ` + vocab.NoTarget + ` start the history over, data
of no known version: what next runs on it says its version. A custom import
checks nothing and leaves the history and the image that runs as they
were: its script loads the dump through that image.

Stopped meanwhile: the service when it is labeled devopsy.data.stop=own,
import or always, every import and always service (an app, a worker),
and what depends on those (devopsy says what and why, and names a
running service depending on it without a stop label).

Nothing is replaced until the data has fully arrived. A failure before
the import starts brings back what was stopped. From then on, on a
target, the environment is marked: a failure keeps what was stopped
down, the service and what depends on it too, and nothing runs on it (no
release, rollback or restart) until an import of that service completes;
no other service can be imported meanwhile. When the data itself cannot
complete (an error near the end of a dump), --resolved accepts it as it
is: it asks for the environment's full name and starts what the import
kept down. ` + vocab.Cap(vocab.NoTarget) + ` devopsy keeps no mark: the error says
what it left down.

With a target, asks for the environment's full name (<project>/
[<instance>/]<environment>) on the terminal first (--yes skips it, and
is required without a terminal), then imports under its release lock; a
session cut before the import starts imports nothing, and once it
started the import goes on by itself on the server. A pipe cannot tell an export
that failed halfway from one that ended, so a stream imports what it got
(a tar is checked): when the export can fail, export to a file, check
its exit code, then import that.

  devopsy @prod --export database | devopsy --import database
  devopsy @staging --import database --yes < database.sql
  devopsy @staging --import database --resolved
`,
	"--inherit": `Usage: devopsy @<target> --inherit

Writes the variables the parent's inherit: names, in the parent's current
release and the child's, read from the parent's server, as the child's
shared/inherit.env again: a resync of variables without a copy of data
and without the run step. A sync does the same along with the data. The
child's own shared/.env wins over the inherited file; its server's
instance and project .env come below it.

  environments:
    prod:
      inherit: [DATA_DATABASE, DB_PASSWORD]
    dev:
      parent: prod
`,
	"--init": `Usage: devopsy --init [<project>]

Writes .devopsy/config.yaml in the project devopsy finds from here, else
in a new .devopsy/ here: the project's name on servers (its directory and
compose names), as given or asked at a terminal, and one environment,
prod, released and rolled back with up -d --wait --remove-orphans. An
existing config.yaml is left as it is; devopsy --debug schema documents
every key.
`,
	"--release": `Usage: devopsy @<target> --release [--accept-image <service>,...] [--yes]
       devopsy @<target> --release-sync [--accept-image <service>,...] [--yes]
       devopsy @<target> --release-no-sync [--accept-image <service>,...] [--yes]
       devopsy --release

Uploads the project to the target as a new release, makes it current and
runs the target's release steps from .devopsy/config.yaml (required), in
phases:

  environments:
    prod:
      release:
        before:                # before anything changes; a failure stops
          - local: image       #   ` + vocab.Operator.On + `, first
          - remote: maint on   #   on the server, in the current release
        prepare: [secrets]     # on the server, in the new release before it
                               # goes live (then: the variables check)
        run: deploy            # once it is current: the release itself
        after:                 # once live; a failure is only reported
          - remote: maint off  #   on the server first
          - local: notify      #   then ` + vocab.Operator.On + `
      # or only the run step:
      # release: deploy

After prepare, devopsy checks that every variable compose requires
(${VAR:?message}) is set, with the env capability included; a missing one
fails the release before it goes live, listing what to set (--vars set).
Then devopsy gets the images, before the release goes live: in build mode
it pulls the services without a build and builds the others (--pull), in
image mode it pulls them all, so a tag missing from the registry fails
there. The run step only starts them. Each release
keeps its images under a tag of its own (devopsy-<compose name>-<id>), so
a rollback runs exactly what that release ran, without building or
pulling. Pruning a release removes its tags, and the images no other
release on the server still tags (docker image prune -f after); when
another release is using the server's images it skips, and the next
release prunes. When run fails, current goes back to the previous release, which
gets its own images back and is restarted with its own run step, from
its own config on the server (its rollback:, else its release:).

Each step is a devopsy command line, split on spaces. The remote steps
share one SSH session, under the release lock: hence local before steps
first and local after steps last. Local steps get the target's env and
DEVOPSY_RELEASE_COMMIT, never the server's shared/.env, and never
DEVOPSY_TARGET: a command that needs the address says ## Needs: target.
devopsy reads git again after the local before steps, so build mode
uploads what they made, unless git ignores it. When a step commits,
devopsy warns and records the release under the commit the steps were
given.
Remote before steps run in the current release, so they use its commands;
none run on a first release.

  - build mode (default): uploads the project as git sees it (tracked and
    untracked files, minus gitignored ones, uncommitted changes included).
  - image mode: uploads .devopsy/; images come from a registry.

In a git repository, a release in either mode reads git before anything
else and is refused when git fails. Its commit is HEAD when the
project's directory is committed there. A project its repository
ignores has no commit, and build mode refuses it.

The release links the server's shared/ (.env, mnt/...) and writes
devopsy-target.env from the target's env in the project's config, plus
DEVOPSY_RELEASE_COMMIT, the commit released, for image tags. When the
compose files read it and the release has no commit (no repository, or
the project not committed yet), the release is refused unless the
target's env sets it. The release lands in
<project>[/<instance>]/<environment> under the server's release root
(its user-level config's releases: root, else the deploy user's home).
It keeps the target's or project's releases: keep, else the server's, at
most the server's max_keep (all default 5), counting only releases that
went live: failed ones newer than the oldest kept stay, with their logs.

Before anything runs, every variable the compose files use or the target's
env sets that is named like a secret (PASSWORD, TOKEN, KEY...) must be in
config.yaml's secrets: (masked) or public: (not a secret): otherwise
devopsy asks, and fails without a terminal or with --yes.

The first release of an instance the server does not have yet asks before
creating it (a typo would otherwise make a new site); --yes skips that, for
CI.

Every service with data (devopsy.data=true) says its data's version,
devopsy.data.version (a version like 11.8, or any). A release whose
version for it is lower than its data's, or, at the same version, a
pulled image under another tag than the data's (a pin bumped under a
coarser label), is refused before anything is built or pulled.
--accept-image <service> (comma separated, or repeated) runs it anyway,
its data's history starting over from it; a service the check lets
through runs as it would. --yes never does. A series bump is a higher
devopsy.data.version, from the variable its image reads too.

The first release of a child (an environment with parent:) syncs its
parent's data once current, before its run step, so the run step works on
that data and no empty site is served; a failed copy does not go live.
--release-sync does that on any release, asking for the environment's
name when it already has a current release (--yes skips it): new code
and fresh data with one run step. --release-no-sync never syncs, a
child's first release included (devopsy @<target> --sync --help).

Without a target, --release runs in place, in the local project: the
release steps under defaults: in config.yaml, prepare, the variables
check, the images (always as build mode: what has a build is built, the
rest pulled), then run. No upload, no switch and nothing to go back to;
no before or after steps, which are ` + vocab.Operator.Poss + ` side of a deploy.
`,
	"--rollback": `Usage: devopsy @<target> --rollback [--accept-image <service>,...] [--yes]

Makes the release before the current one current again (skipping failed
ones) and runs its rollback steps, from the restored release's own
config.yaml on the server, not the checkout's (required there; the
checkout's local before and after steps run ` + vocab.Operator.On + `),
in release's phases: before, prepare and the variables check in the
restored release (a failure changes nothing), run once it is current (a
failure goes back again), after. No upload, and no new imports: the
restored release keeps what it had. Usually the same run step as release:

  environments:
    prod:
      rollback: deploy

The steps and their commands are the restored release's, so they must
exist there.
Rolling back restores that release's files and target env, not data. A
rollback whose devopsy.data.version for a service is lower than its
data's (a release of mariadb 12.1 since), or another tag at it, is
refused before its steps on the server, naming the ways out: a release that
fixes forward, the release snapshot of the older release's data
(--snapshots restore), or --accept-image <service>, which runs it on the
newer data anyway, its history starting over. A rollback within a
version and a tag runs what the names give now. It never asks: --yes is
accepted, and changes nothing. A rollback cut off
past its switch (--status says so) is finished by --rollback again, never
followed by one further back.
`,
	"--reload": `Usage: devopsy @<target> --reload
       devopsy --reload

Applies what changed since the release without another one: variables
(--vars set, --inherit, an edit of shared/.env) and the facts it imports
(a proxy's base domain), in the current release, under the release lock.
It reads the imports again, then checks what a release checks before its
switch: compose's required variables, names, mounts, and that the
variables give every service the image the release fetched (a changed
image: name, build argument or profile needs a release: a reload never
builds or pulls). A failure changes nothing, and so does a session gone
before the checks pass. Then, whatever happens to the session, the new
imports go in, the entries of mnt to their owners, and it runs the
release's reload step (reload: in its config.yaml on the server):

  environments:
    prod:
      reload: deploy

Without one, devopsy's own up -d --wait --no-build --pull never, which
recreates what changed. Never the run step on its own: it may do more
than apply variables (a schema update). A reload that fails leaves the
release live and restarts nothing: --log shows it. Refused on data a
sync, an import or a restore did not complete, as a release is.

Without a target, --reload runs the reload step under defaults: in place,
once compose's required variables are set.
`,
	"--releases": `Usage: devopsy @<target> --releases [--borders | --no-borders]
       devopsy @<target> --releases remove <id>|failed... [--yes]

Lists the releases on the target, newest first: id, who made it, mode,
branch and commit (+dirty when made with uncommitted changes), FAILED
for releases that never went live or whose run step failed, ROLLED
BACK for one a rollback left (never kept nor rolled back to again), IN
PROGRESS for one being released now, INCOMPLETE for one cut off before
it went live, SYNCING for the current one while a sync into it runs,
and CUT for the current one when its run step may not have run, cut
off past its switch or in a sync's run step (--status says what
finishes it). * marks the current one. Under each, the images it runs:
what a rollback to it restores, and what removing it may free. Then
the images the project's removals left, because a container (even a
stopped one) uses them: each pruning on the server retries them. With
--borders the list is drawn in a box, with --no-borders without one,
whatever borders: in the user config says.

remove takes releases away, each with its images, as pruning does: its
tags, and the images no other release on the server still tags (any
environment or project), then docker image prune -f. An id can be its
start, when only one release starts so; failed is every failed, rolled
back or incomplete release (one newer than the current release only by
its id: it may be about to go live), and can go with ids. The current
release is refused, and so is an id that names none or several: nothing
is removed then. Rollbacks cannot go back to a removed release; data in
shared/ is never touched. Asks first at a terminal; --yes for scripts
and CI. It waits for the release lock, and up to 10 minutes for releases
using the server's images.
`,
	"--snapshot": `Usage: devopsy @<target> --snapshot

Takes a snapshot of the environment: the data of every service with data
(devopsy.data=true: its entries of mnt and named volumes, as files,
whatever its copy label), the current release's code and the images
that ran on them, and its shared/.env. Every service with data, any
service writing what it copies, and what depends on them, is stopped
for the moment of the copy, all together.
Where the data clones by reflinks (XFS, btrfs), the copy is a clone,
seconds, and the tars are made from it afterwards. Otherwise the
compressed tars are written while stopped (the downtime), unless the
environment's snapshots: {mirror: true} keeps a mirror of the data
beside the snapshots: the data is first copied into it while everything
runs, then again stopped, only what changed since (the downtime), and
the tars are made from it afterwards, nobody waiting.

Before the services start again a Ctrl-C or a session gone cancels it,
the services started again; past that it finishes on its own, its output
in the snapshot log, devopsy-log-snapshot (devopsy @<target> --log).
Refused on an environment whose data a sync, an import or a restore left
incomplete, with nothing with data, with a service with data writing a
bind from outside the project or mounting no entry or named volume, with
a bind source a link in its entry leads out of it, with
snapshots: {manual: false}, or without the space for it.
The server's snapshots: {mirror: false} keeps any environment from
keeping a mirror. The environment's snapshots: manual keep
(3) says how many stay, at most the server's snapshots: max_keep; where
they go is the server's snapshots: root, else beside shared/.
`,
	"--snapshots": `Usage: devopsy @<target> --snapshots [--borders | --no-borders]
       devopsy @<target> --snapshots restore <id> [--no-code [--accept-image <service>,...]] [--with-env] [--yes]
       devopsy @<target> --snapshots remove <id>... [--yes]
       devopsy @<target> --snapshots export <id> > <file>
       devopsy @<target> --snapshots import < <file>

Lists the environment's snapshots, newest first: id, kind, the release
it was taken in, when, and its size; IN PROGRESS for one being taken
now, INCOMPLETE for one cut off (the next snapshot finishes it when its
data was complete, else removes it). An id can be its start, when only
one snapshot starts so and devopsy asks first: with --yes it is whole.
--borders draws the list in a box, --no-borders without one, whatever
borders: in the user config says.

restore brings a snapshot back whole, as a new release: its data, its
code and the images that ran on them, with its data's history; a
--rollback after it goes back to the release before. Every service with
data, and what depends on it, is down while the data is written. Its
pulled images run as their names give them now, but on a data service
its data's version refuses them on, the snapshot's image. Its steps are
the restored release's rollback:, else release:.

--no-code restores the data alone under the current release and runs
its run step again. It is refused when the labels no longer fit the
snapshot, or when a service's devopsy.data.version is lower than its
data's (or another tag at it): --accept-image <service> runs it anyway,
its history starting over.

--with-env brings the snapshot's shared/.env back too; without it, the
keys that differ are named, before the question.

It asks for the environment's full name (--yes for scripts and CI). A
restore that cannot finish keeps the services down and the environment
marked until a restore completes.

remove takes snapshots away, each with the images only it holds, as a
release's removal does; a word that names none or several refuses them
all. Asks first at a terminal; --yes for scripts and CI. It waits for
the snapshot lock, and up to 10 minutes for the server's images.

export writes a snapshot to stdout as one tar (its data's tars, code,
manifest, and shared/.env: it carries the environment's secrets);
import stores one from stdin as a snapshot of the environment, under a
new id, on this server or another, checked whole. It needs a current
release: on a new server, release first, then import and restore
(--with-env). Images are not in an export: a restore pulls the pulled
ones as their names give them now and builds the built ones from the
snapshot's code.
`,
	"--env": `Usage: devopsy @<target> --env [--show]
       devopsy --env [--show]

The variables devopsy loads and computes in the current release, as
devopsy --env prints them there: shared/.env, a child's inherit.env, the
instance's and project's .env, devopsy-target.env and the project's env
capability (capabilities/env/compute, from the release on the server, not
your checkout). The values of the
variables the release's config.yaml names in secrets: print as ***, unless
--show.
`,
	"--debug": `Usage: devopsy @<target> --debug [env [--show] [<VAR>...] | capabilities | labels | imports]
       devopsy --debug [<topic>]

devopsy --debug, run in the current release on the server: without a topic,
the server's devopsy and docker versions and the project; env, where each
variable of --env comes from there (shared/.env, a child's inherit.env, the
instance's and project's .env, devopsy-target.env and what it imported, the
env capability) and
what each of those overrides, secrets masked unless --show; capabilities, the
release's capabilities and their contracts; labels, the devopsy labels in
its compose files; imports, the imports of every project running on that
host, marking those whose release holds an outdated value as STALE.
environments and schema are about this machine's config: run them without a
target.
`,
	"--log": `Usage: devopsy @<target> --log [<release id>]

Every release, rollback and sync is recorded on the server, in the
release's directory, even a failed one once the server was reached. A
rollback is recorded in the release it restores. --log shows the three
logs joined, without terminal colors or progress redraws.

devopsy-log-session is what your session said and saw up to the switch,
or to the run step after a sync. It holds devopsy's messages, the local
steps run and how they ended, the server's lines and the copy's.

devopsy-log-server is what the server printed from there on, written
whatever happens to your connection.

devopsy-log-snapshot is what a snapshot printed while it made its tars
and removed older snapshots. --log shows a --snapshot's lines where that
command's session log stops. A release snapshot makes its tars in the
background, so --log shows its lines last.

Pruning a release removes its logs.

  devopsy @prod --log                   the most recent one
  devopsy @prod --log 20261009113901    that release's (an id, or its start;
                                        devopsy @prod --releases lists them)

Local steps' own output is not in it: it stays on your screen, which
keeps their terminal (docker's progress, colors).
`,
	"--shell": `Usage: devopsy @<target> --shell [<service>] [<exec options>...] [-- <command>...]
       devopsy --shell [<service>] [<exec options>...] [-- <command>...]

A shell in a container of the current release, as devopsy --shell runs it
` + vocab.NoTarget + `: the project's shell capability
(capabilities/shell/open) if it has one; otherwise bash (or sh) in the
service named, else the one labeled devopsy.shell=true in compose.yaml, else
the only one running, as the service's user or its devopsy.shell.user
label. Options go to docker compose exec, like --user root. After --, a
command runs instead of the shell, directly as docker compose exec runs it:
devopsy @<target> --shell -- drush status.
`,
	"--forward": `Usage: devopsy @<target> --forward [<local port>:]<service>:<port>

Forwards 127.0.0.1:<local port> on this machine to 127.0.0.1:<port> inside
the service's first container (the one --shell opens), over the target's
SSH session, until Ctrl-C: devopsy @<target> --forward 8080:traefik:8080.
It reaches what the container itself reaches on 127.0.0.1, a port bound
only there included (not one on ::1 alone), with no tool needed in the
image and no ssh -L, so it works with restricted keys and for project
users. The local port defaults to the service's; 0 takes any free one. Each
connection is new on the server's side. It ends when the session is lost
and when the service's container stops or restarts: run it again then.
`,
	"--destroy": `Usage: devopsy @<target> --destroy [--yes] [--purge]
       devopsy --destroy [--yes]

Removes the environment from the server, under the release lock, in its
current release: the environment's destroy step if it has one (destroy:
in config.yaml, optional: one devopsy command, while everything runs),
then docker compose down with volumes and the images built without an
image: name, then shared/mnt emptied as root in devopsy.internal/util;
then each release's images, as pruning removes them, then its directory
(releases, shared/ with its data and .env). A failure before the removal
removes nothing. Asks for the target's name, unless --yes (CI, like when
a pull request closes: devopsy @pr-123 --destroy --yes). The project's
and the instance's .env stay: other environments share them. When none
is left in their directory, --purge removes them with it; at a terminal
devopsy asks, and otherwise warns how. --purge works after the
environment is gone too.

Without a target, --destroy does the same in place, with the destroy
step under defaults:, asking for the project's name unless --yes:
containers, volumes, built images and .devopsy/mnt's data. The checkout
stays.
`,
	"--shell-host": `Usage: devopsy @<server> --shell-host [--root]
       devopsy @<target> --shell-host [--root]

Opens your login shell on the server, over SSH: in its release root for a
server named alone, else in the environment's current release, or its
directory for a plain devopsy directory. devopsy and docker compose work
there as on any project. It never depends on the project: the way in when
something is broken. For a shell in a container: devopsy @<target> --shell.

--root logs in as root instead, in root's home, whatever user the address
or ~/.ssh/config names: root's ~/.ssh/authorized_keys must have your key.
`,
	"--environments": `Usage: devopsy @<server> --environments
       devopsy --environments

The project's environments on the server, as addresses: <environment>, or
<instance>/<environment> for a project with instances. The project is
the checkout's, or an alias's. Without a target, on every server
DEVOPSY_SERVER, the instances' DEVOPSY_SERVER_<INSTANCE>__ and the
environments' DEVOPSY_SERVER_<ENVIRONMENT> and
DEVOPSY_SERVER_<INSTANCE>__<ENVIRONMENT> name (the caller's environment, then
.devopsy/.env).
`,
	"--upgrade": `Usage: devopsy @<server> --upgrade [<vX.Y.Z>]
       devopsy --upgrade [<vX.Y.Z>]

Replaces the server's devopsy with the latest release, or vX.Y.Z, as the
deploy user, who owns it. devopsy --upgrade does the same where it runs. On a
server --server-setup set up, the devopsy now there applies the setup
once per version, asking nothing: it leaves each value someone else set,
and never restarts Docker.
`,
	"--match-server-version": `Usage: devopsy @<server> --match-server-version

Replaces this devopsy with the release the server's devopsy is, older or
newer, as devopsy --upgrade vX.Y.Z does: run in CI after installing, it
reads the project as the server does. Nothing is downloaded when the
versions already match; a server's development build has no release to
match.
`,
	"--activity": `Usage: devopsy [@<server>|@<target>] --activity [--since <age>] [--json | --borders | --no-borders]

What devopsy did on the server, an operation a row, the oldest first,
with its result, how long it took, the environment, the login and what
the session claims of who ran it, and its notes (the upload, the switch,
a role) under it. An operation still open is running, or cut once it was
killed, until the next command that locks its environment ends it.

A day back by default; --since takes days (7d) or a duration (36h, 90m).
With an environment's address, that environment's lines and its
project's and instance's; without a server, the log of the Linux server
it runs on (in --shell-host).

--json prints the lines as the log holds them, one JSON object a line,
then an operation still open as {"open":<its start>,"state":"running"}
(or "cut").

The rows come from the activity log (/var/lib/devopsy/activity.log, and
the rotated files <age> reaches) and each project user's file (under
/var/lib/devopsy/projects/), merged by time. The deploy user owns the
log and the project users' files, and reads them. The log's rotated
files are root's, in the adm group, which --server-setup adds the deploy
user to. A project user's --activity is refused.
`,
	"--server-info": `Usage: devopsy [@<server>] --server-info [--json | --borders | --no-borders]

What the server is, read in one session that changes nothing and waits
for no lock, or without a server the Linux server it runs on (in
--shell-host): its devopsy and release settings, the system (memory,
load, uptime, the memory the kernel keeps for Kexec HandOver and kdump,
whether its clock is synchronized and how far it is from ` + vocab.Operator.Poss + `),
Docker (image store, security options, logs), its setup as
--server-setup judges it, the filesystems of the
release root, Docker's and containerd's data, the snapshot root and /
(free space, reflinks on the release root), the roles projects hold and
what they export, and every environment under the release root with its
current release, its containers and its state. It is laid out in three
parts: server, projects (each environment with its uid and the role it
holds) and leftovers, what may be dead or gone.

What needs attention is a warning under what it is about, marked !, with
its fix:
an older devopsy, a reboot the system asks for, memory Kexec HandOver
keeps as CMA (the kernel's own allocations can run out with memory
free), a clock out of sync, a kernel with AppArmor and no
apparmor_parser (no container starts), logs without a size limit, a
server never set up by devopsy or an item of its setup not devopsy's, a disk
90% full or with less than 5 GB free, no reflinks, a snapshot root on
the release root's filesystem, a tool the server needs missing, a role
held twice, and an environment whose first release failed, cut off past
its switch, with a sync, an import or a restore that did not complete or
an import or a restore under way, services an operation left stopped,
containers restarting, paused, dead, unhealthy or exited on an error of
their own, or a release none of whose containers runs, each as --status
says it. It then exits 3, for
CI: 0 says nothing needs attention. What kdump keeps is said with how to
free it, never warned: crash dumps are a choice. What only the server's
admin can fix carries a code, which a project user passes on: its report
has no fix for it.

Options:
  --json        the facts and the same lines as JSON on stdout, for scripts
                and agents
  --borders     each part in a box, its keys between rules, the default at
                a terminal with borders: true in the user config
  --no-borders  without boxes, whatever borders: says

Examples:
  devopsy @vm1 --server-info
  devopsy @vm1 --server-info --json
`,
	"--gc": `Usage: devopsy @<server> --gc [--dry-run] [--yes]

Removes, as the server's deploy user, what the server keeps that no
release, --destroy or pruning removes, by a record of devopsy's or
Docker's own rule, never because an owner looks gone. In this order:
  one-offs        exited containers of compose run and the like, of an
                  environment of the deploy user's or of a project user's
                  names, finished more than gc: containers ago (a day),
                  never their volumes
  build cache     what Docker's own builder and each project user's
                  builder last used more than gc: build_cache ago (30
                  days); a builder not running keeps its cache
  snapshots       release snapshots whose release is gone, as
                  --snapshots remove prunes them; an environment whose
                  snapshots are in use is skipped
  images          the names in the deploy user's projects' records of
                  names left that can go now, as a release's pruning
                  retries them, then the old tags of devopsy's util image
                  and the dangling images, none a container uses

It lists what it would remove with sizes, asks, then removes, deciding
each removal again: a run cut off leaves only less to remove. It never
removes a tagged image no release holds, a volume, a release, an
environment, or a project user's snapshots; --server-info shows what is
left to look at. It exits 3 when something is left to remove (with
--dry-run, what it lists), for scripts: 0 says nothing is.

The ages are the deploy user's gc: in its config.yaml.

Options:
  --dry-run   list only, ask nothing
  --yes       remove without listing or asking first

Examples:
  devopsy @vm1 --gc --dry-run
  devopsy @vm1 --gc
`,
	"--reboot": `Usage: devopsy @<server> --reboot [--yes]

Reboots the server, as its deploy user, through systemd as root in
devopsy's util image, then waits up to 10 minutes for it to answer on a
new boot. It first says how many containers stop and what waits for a
reboot (/run/reboot-required), and asks for the server's hostname.

It is refused while a release, or another change that holds an
environment's lock, runs in one of the deploy user's environments, or a
setup of the server runs: nothing waits for them. Project users'
releases are not waited for, and one under way is cut. It is refused
too when Docker does not answer or is not this host's, or systemd is
not its init: reboot it as root then.

Containers with a restart policy come back once Docker starts.
--server-info shows the server once it is back.

Options:
  --yes   reboot without asking

Examples:
  devopsy @vm1 --reboot
`,
	"--server-setup": `Usage: devopsy @<server> --server-setup [--yes] [--root <dir>]

Sets up the server for devopsy, as its deploy user, the server named with
its user (@devopsy@vm1:): root's steps go through devopsy's util image.
It refuses what the server lacks (tar, flock, Docker with compose and
buildx under systemd as docker.service, a release root of the deploy
user's) and says why, and warns of the other tools a server needs; a
refusal stops only what needs it, the rest applied, and the run then
exits 1. It installs none of them: devopsy ` + howto.Flag + ` prints
the steps, as root, for what it checks and does not set up.

Then it shows what is not as devopsy wants it, and asks:
  the release root      made when missing, given to the deploy user when
                        root's and empty (releases: root in the deploy
                        user's config.yaml, else its home, never /);
                        while the config has no releases: and the home
                        holds nothing of devopsy's, asked first: the
                        home or a volume mounted at boot, a volume named
                        in config.yaml
  daemon.json           rotated logs (log-driver local), live-restore,
                        and /24 address pools, merged in: every other key
                        stays. A value someone else set is asked about,
                        keep (Enter) or replace; a kept one is not asked
                        again while it stays as it is; one set outside
                        the file (docker.service's flags) is left
  kernel settings       /etc/sysctl.d/90-devopsy-net.conf, which sets
                        7.5 MB socket buffers and binding an address not
                        up yet at each boot, and the live values raised
                        when lower, never lowered
  mounts drop-in        Docker waits at boot for the release root's
                        mounts (a docker.service.d drop-in)
  metadata firewall     containers on Docker's bridges kept off the cloud's
                        metadata services, DNS there aside, loaded at boot
                        and by --server-setup, the door's chains with it
                        where door: is set; firewall: metadata: allow in
                        the deploy user's config.yaml removes it, refused
                        where door: is set or the door's firewall is
                        loaded. Its first load can cut an app off from its
                        instance's credentials there
  ordered shutdown      systemd units that stop the projects by their
                        priority (devopsy.shutdown.priority) before
                        Docker stops, and start them again once it starts

Docker takes daemon.json when it restarts: it asks to restart it now,
and does if Docker still has it to take once it holds its lock, which
cuts every docker command under way, and stops every container
when Docker does not keep them through it (live-restore). A restart
waits for no release in the deploy user's environments, and is refused
while one runs. Else /run/reboot-required is raised for the next reboot.
A second run changes nothing. What it applied is recorded in server.yaml
beside the deploy user's config.yaml, which marks the server set up.

Options:
  --yes          ask nothing: keep the release root where it is and every
                 value someone changed, restart Docker only when no
                 container runs, and load the metadata firewall (or remove
                 it, for allow)
  --root <dir>   where releases live, in place of the question: named as
                 releases: root in config.yaml; refused once the release
                 root holds something of devopsy's, on a filesystem
                 nothing mounts at boot, or in memory (tmpfs)

Examples:
  devopsy @devopsy@vm1: --server-setup
  devopsy @devopsy@vm1: --server-setup --yes
  devopsy @devopsy@vm1: --server-setup --root /mnt/vol1/releases --yes
`,
	"--ssh-config": `Usage: devopsy @<server> --ssh-config

Prints blocks for ~/.ssh/config, to go above any "Host *" there: a
setting there, or at the top before any Host line, wins over theirs. A Host
block for the server: Hostname, User and Port as the address and ssh -G
resolve them for the server without the address's login, the User the
deploy user's and never a project user's, then connection sharing,
commented out (one connection for all of a release's sessions instead of
a handshake each).

An address naming a project user (devopsy-<project>@<server>) adds a
Match block after it: that user on this server logs in with its key
files in ~/.ssh and no other, ~/.ssh/<user>@<host> for this server alone
first, then ~/.ssh/<user>. With neither there the block is commented out,
and stderr says how to make one; a key ssh offers by itself
(ssh-agent's, ~/.ssh/id_*) needs none. It never connects, writes or reads a key.

Example:
  devopsy @devopsy-shop@vm1: --ssh-config
`,
	"--vars": `Usage: devopsy @<target> --vars [--show | get <KEY> | set [--show] <KEY>... | unset <KEY>...]
       devopsy @<target> --vars-instance [...]
       devopsy @<server> --vars-project [...]

The target's variables on the server: shared/.env for an environment with
releases (it can be set before the first release), or .devopsy/.env for a
plain directory. These are the target's secrets and overrides, linked into
every release; the target's env in the project's config goes to
devopsy-target.env instead.

` + varsOptions() + `
set and unset edit their file only, and say what that means against the
others: a set over another value names the value it overrides now, with
the unset that brings it back, and one that a nearer file hides, in each
environment it reaches, names those files (when an inherited value hides
it: --vars set, where the environment's own goes, and how the inherited
one goes: the parent's inherit:, then --inherit).

Values never go in arguments: they travel on SSH's stdin, so they stay out
of ps, shell history and CI logs. Running containers keep their old values
until they are recreated, as by the next release; how to recreate them
without one depends on the project.

Examples:
  devopsy @prod --vars set REGISTRY_USER REGISTRY_PASSWORD  # from .env
  printf '%s' "$TOKEN" | devopsy @prod --vars set CF_DNS_API_TOKEN
  devopsy @prod --vars set --show LOG_LEVEL                 # visible prompt
  devopsy @vm1-traefik --vars
  devopsy @b/prod --vars-instance set SITE_ID                # the instance's
  devopsy @vm1 --vars-project set SHARED_KEY                 # the project's
`,
	"--status": `Usage: devopsy [@<target>] --status [--json | --borders | --no-borders]

What is running. In a project: its containers (state and health, as
docker compose ps sees them, a run's left out, and the services with
none), then what the project's status capability prints
(.devopsy/capabilities/status/show), its URL, say. With a target: the
current release there (id, commit, when, by whom, how many releases are
kept), the parent and the last sync for a child, what is running or cut
off on it, the server's disks, then the same from the current release on
the server, its images included.

Exits 3 when something needs attention (a container unhealthy,
restarting or exited on an error, a release none of whose services runs,
a cut operation, a disk nearly full, a warning of the status
capability's), as --server-info does.

Options:
  --json        the same as JSON on stdout, for scripts and agents
  --borders     in a box, its keys between rules, the default at a terminal
                with borders: true in the user config
  --no-borders  without boxes, whatever borders: says

Examples:
  devopsy --status
  devopsy @prod --status
  devopsy @prod --status --json
`,
	"--project-users": `Usage: devopsy @<server> --project-users [list | add <project> |
                                     remove <project> [--destroy [--yes]] |
                                     setup [<directory>] [--yes]]

A server's project users: one Unix user per project, devopsy-<project>,
with no Docker socket. What it finds as docker is devopsy, which asks the
deploy user's devopsy through sudo, and that one checks every request, so
a project user's leaked key reaches its project and not the server or
the others. Asked as the deploy user, the server named with its user
(@devopsy@vm1:). The server needs sudo and acl first: devopsy
` + howto.Flag + ` project-users prints how to install them.
Then setup sets up the rest.

  --project-users           list them: project, whether the Unix user is
                            there, how many keys
  --project-users setup [<directory>]
                            set the server up for them: the directory where
                            devopsy keeps their data (/var/lib/devopsy-door
                            unless named), bind-mounted with nosuid and
                            nodev at every boot and named as door: space:
                            in the deploy user's config, each user's
                            processes hidden from the others, and the door
                            on the host (its groups, its sudo rules, sshd's
                            part, sshd reloaded to read it). Shows what is
                            missing and asks once (--yes asks nothing); a
                            second run changes nothing. What is set up
                            another way (an fstab line) is left as it is.
  --project-users add <p>   make devopsy-<p>, its home and, with releases:
                            root elsewhere than the deploy user's home, its
                            tree there, and its entry in the deploy user's
                            config directory, once the door on the host is
                            as setup puts it. A name that extends another
                            project's, or another extends, is refused:
                            compose names are flat, so shop's admin-prod is
                            shop-admin's prod.
  --project-users remove <p>
                            drop devopsy-<p>'s keys: it logs in no more and
                            the door answers it no more. Its entry, holding
                            its names, its Unix user, home and tree stay.
  --project-users remove <p> --destroy [--yes]
                            the same, then everything devopsy-<p> holds, by
                            the deploy user's own records: its environments'
                            containers, volumes and data, its uid claims,
                            its images, its tree, its home and its Unix
                            user, listed and asked first by <p> typed (--yes
                            asks nothing). No destroy: step of <p>'s runs. A
                            run cut off finishes when run again.

Its keys are --ssh-keys --for <project>.

Examples:
  devopsy @devopsy@vm1: --project-users setup
  devopsy @devopsy@vm1: --project-users add shop
  devopsy @devopsy@vm1: --ssh-keys --for shop add ~/.ssh/id_ed25519.pub
  devopsy @devopsy@vm1: --project-users
`,
	"--ssh-keys": `Usage: devopsy @<server> --ssh-keys [--for <project>] [list | add <public key file> [--restricted] | remove <fingerprint, comment or line id>]
       devopsy --ssh-keys-generate <name> [--out <file>]
       devopsy --ssh-keys-generate --restricted [<name>] [--out <file>]
       devopsy @<server> --ssh-keys-generate <name> [--out <file>] [--for <project>] [--restricted]
       devopsy @<server> --ssh-keys-generate --for <project> [<name>] [--out <file>] [--restricted]
       devopsy @<server> --ssh-keys-generate --restricted [<name>] [--out <file>]

The keys that may log in as the deploy user on the server: its
~/.ssh/authorized_keys, edited over the usual session as that user, no
root. Any target on the server does too; the keys are the server's.

  --ssh-keys                list them: fingerprint, type, comment, options
  --ssh-keys add <file>     authorize the public key in <file> (- for stdin)
    --restricted            for a machine's key, like CI's: restrict (no
                            pty, no forwarding) after the file's own
                            options; any command they allow still runs as
                            the deploy user. A person's key is added plain.
  --ssh-keys remove <key>   remove the key with that fingerprint (a prefix
                            will do) or that exact comment, quoted whole,
                            or the line with that id, which a listing's
                            warning gives. The last key is never removed:
                            it would lock everyone out.
  --for <project>           a project user's keys instead (devopsy-<project>,
                            on a server with project users): the door's,
                            which only the deploy user edits and sshd asks
                            devopsy for. Its last key may go: that is how
                            its logins stop.

--ssh-keys-generate makes an ed25519 key with ssh-keygen, the private
key in ~/.ssh/<name> and the public key in ~/.ssh/<name>.pub (--out
names another file). For a person, ssh-keygen asks for the key's
passphrase at a terminal (with one, ssh asks for it at every session
unless ssh-agent holds the key), and the comment is the name, then the
login and host that made it. --restricted makes a machine's key, like
CI's, with no passphrase and the name alone as its comment. The private
key never leaves the machine it was made on.

Without a target nothing is sent anywhere: add the .pub to each server
with --ssh-keys add. With a server it then adds the .pub there, as
--ssh-keys add does, with --for and --restricted as add takes them, and
removes both files when the add fails.

A name is lowercase letters and digits, a dash or a dot between them,
never ending in .pub. It defaults to devopsy.ci with --restricted, to
devopsy-<project>.ci with --restricted --for <project>, and to the
project user's login, devopsy-<project>, with --for alone; otherwise it
is required. With a server, a name that is a project user's login needs
--for that project.

For CI: generate one with --restricted, add the .pub with --restricted,
store the private key as a protected file variable, and in the job run
devopsy --ssh-option IdentityFile="$DEVOPSY_SSH_KEY" @<target> --release
(or add it to ssh-agent). Rotate by generating another, adding it,
then removing the old one.

Examples:
  devopsy @prod --ssh-keys
  devopsy --ssh-keys-generate --restricted ci-prod1
  devopsy @prod --ssh-keys add ~/.ssh/ci-prod1.pub --restricted
  devopsy @prod --ssh-keys add ~/.ssh/id_ed25519.pub
  devopsy @prod --ssh-keys remove SHA256:7Hq2xP
  devopsy @devopsy@vm1: --ssh-keys --for shop add ~/.ssh/id_ed25519.pub
  devopsy @devopsy@vm1: --ssh-keys-generate --for shop --restricted
`,
	"--completion": `Usage: devopsy --completion <shell>

Prints the completion script for bash, zsh or fish, to load from the
shell's startup file:

  source <(devopsy --completion bash)   # ~/.bashrc
  source <(devopsy --completion zsh)    # ~/.zshrc, after compinit
  devopsy --completion fish | source    # fish

The script asks devopsy at every Tab, so it follows the installed version,
and never connects to a server.
`,
	"--context-hash": `Usage: devopsy --context-hash [<service>]

Prints a hash of what the service's image is built from at HEAD (the
only service with a build: when none is named): the build context as
git tracks it, minus what its dockerignore leaves out, the Dockerfile,
the build: section and each base image by the digest its registry gives
now. To reuse an image across commits that do not change it:

  tag=ctx-$(devopsy --context-hash app)
`,
	"--version": `Usage: devopsy --version [--json]

Prints the versions of devopsy, docker (and its daemon's, when it
differs), docker compose and buildx. The second line gives the version
below which --match-server-version refuses downgrading.

Options:
  --json   the same as JSON on stdout, for scripts and agents: the second
           line's version as match_server_version_oldest, the daemon's as
           docker_server even when it is docker's, and no key for a tool
           that is not available
`,
	SSHOptionFlag: `Usage: devopsy ` + SSHOptionFlag + ` <key=value> [` + SSHOptionFlag + ` <key=value>]... <command>

Before everything else, as many as needed: an ssh -o for every session
the command opens, after DEVOPSY_SSH_COMMAND's options and before
devopsy's own. devopsy sets ClearAllForwardings=yes and ForwardAgent=no
on every session; ForwardAgent=yes here asks for the agent by hand.

  devopsy ` + SSHOptionFlag + ` ForwardAgent=yes @vm1 --shell-host
`,
	"--probe": `Usage: devopsy --probe [--ip <server ip>] <host>...

For each host, from where devopsy runs: DNS through 1.1.1.1, IPv4 and IPv6
(and whether it points at --ip, either kind, or at a CDN proxy like
Cloudflare: IPv4 ranges only), the certificate the
server presents (at --ip, else where the host resolves; verified against
the system's roots) and an HTTPS request as visitors make it. Exits 1 when
a host has a problem. It knows no proxy: proxies' own commands print the
line to run, like devopsy-template-traefik's domains.
`,
	"--ai-skill": `Usage: devopsy --ai-skill [--stub] [install [--global]]

Prints the skill that teaches an agent (Claude Code, Codex, Cursor) to
work on a project that runs on devopsy: the layout of .devopsy/, the
labels, config.yaml, releases and what devopsy refuses. It is part of
this binary, so it matches this version.

install writes it to ` + skill.Dir + `/SKILL.md in the project (the
directory with .devopsy/, found from here as every command finds it;
outside a project, the current directory), or under $HOME with
--global, and links ` + skill.ClaudeDir + ` to it for Claude Code. Run
it again after an upgrade: a copy devopsy wrote is replaced while it is
as written; one you edited, or any other file there, is refused, so
nothing of yours is overwritten (remove it to take this version).

--stub is the short form: a file that tells the agent to run
devopsy --ai-skill, for a project that would rather not carry the text
(a template, say) and still get the reference that matches the devopsy
installed.
`,
	howto.Flag: "Usage: devopsy " + howto.Flag + " [<topic>|" + howto.AllFlag + "]\n\n" + howto.Help(),
}

func init() {
	// The three releases share one explanation.
	RemoteCommandHelp["--release-sync"] = RemoteCommandHelp["--release"]
	RemoteCommandHelp["--release-no-sync"] = RemoteCommandHelp["--release"]
	RemoteCommandHelp["--vars-project"] = RemoteCommandHelp["--vars"]
	RemoteCommandHelp["--ssh-keys-generate"] = RemoteCommandHelp["--ssh-keys"]
	RemoteCommandHelp["--vars-instance"] = RemoteCommandHelp["--vars"]
}

// varsOptions is --vars' help between its first paragraph and its last ones: its two lists
// of what to type, laid out as one grid (internal/layout) so both share one column as wide as
// what is typed, each description two spaces after it, and the paragraphs between them.
func varsOptions() string {
	w := layout.NewWidths()
	option := func(typed string, desc ...string) layout.Row {
		return layout.Row{Cells: layout.Cells(typed, strings.Join(desc, "\n")), Widths: w, Indent: 2}
	}
	prose := func(lines ...string) layout.Row {
		return layout.Row{Cells: []layout.Cell{{Text: strings.Join(lines, "\n"), Span: true}}, Break: true}
	}
	first := func(r layout.Row) layout.Row { r.Break = true; return r }
	g := &layout.Grid{Rows: []layout.Row{
		option("--vars-instance",
			"the instance's .env instead, shared by its",
			"environments (<root>/<project>/<instance>/.env)"),
		option("--vars-project",
			"the project's .env on the server, shared by all its",
			"environments there (<root>/<project>/.env); the",
			"project is the checkout's or an alias's, so a server",
			"alone does (@vm1)"),
		prose("The instance's and the project's are that server's: another server has",
			"its own, and a child on another server gets none of its parent's, only",
			"what the parent's inherit: names."),
		prose("Nearest wins: the caller, the environment's, a child's inherit.env, the",
			"instance's, the project's, then devopsy-target.env and what the release",
			"imported, then the env capability."),
		first(option("--vars [--show]",
			"every variable of the file, secrets (config.yaml's",
			"secrets:, the release's or your checkout's) as ***",
			"unless --show, then how many more reach the",
			"environment from elsewhere (--env lists them all)")),
		option("--vars get <KEY>",
			"the value the environment gets, whatever defines it,",
			"on stdout, and where it comes from; --vars-instance",
			"and --vars-project get their file's"),
		option("--vars set <KEY>...",
			"each value from an environment variable, else",
			".devopsy/.env (not for aliases), else a hidden",
			"prompt, else stdin (one key only). Existing keys are",
			"replaced in place, new ones appended. A key named like",
			"a secret that config.yaml's secrets: and public: do",
			"not list asks first (fails without a terminal)."),
		option("  --show",
			"echo what you type at the prompt, for values that are",
			"not secrets"),
		option("--vars unset <KEY>...",
			"remove them, saying the value left, if any"),
	}}
	return g.String()
}

// DebugHelp is `devopsy --debug --help`.
const DebugHelp = `Usage: devopsy --debug [<topic>]

What devopsy sees and computes. Without a topic: versions, the project,
environments and aliases. Topics:

  environments [<name>] [--yaml]
                 environments and aliases with where each value comes from
                 (any address resolved)
  env [--show] [<VAR>...]
                 the variables devopsy loads and computes (or the ones
                 named), with every place that defines each: the one in
                 use first, then the overridden ones. Secrets masked
                 unless --show
  capabilities   the capabilities devopsy calls and their contracts
  labels         the devopsy labels in the compose files
  imports        the imports of every project running on this host
  schema [--user]
                 every config key, commented: the project's, or with --user
                 this machine's
`

// Usage is devopsy's help. projectDir is "" outside a project.
func Usage(projectDir string) string {
	var b strings.Builder
	b.WriteString(`devopsy: docker compose for projects with a .devopsy/ directory.

Usage:
  devopsy [@<target>] <command> [<args>...]   a project command, else compose's
  devopsy [@<target>] --<flag>                devopsy's own, below
  devopsy [@<target>] -- <args>               docker compose <args>, always

Where each runs:
    @t   on a target: @[<server>:][<instance>/]<environment>, or an alias
    @s   on a server: @<server> (@<server>: when a name is ambiguous, and
         always with a port or an IPv6 address), or any target's
  [@t]   optional: without it, where devopsy runs, in the project you are in

A target's server, when the address has none, is the first of these set
(the caller's environment, then .devopsy/.env; names upper case, - as _):
    DEVOPSY_SERVER_<INSTANCE>__<ENVIRONMENT>
    DEVOPSY_SERVER_<INSTANCE>__<PATTERN>     pr-*: DEVOPSY_SERVER_<INSTANCE>__PR
    DEVOPSY_SERVER_<INSTANCE>__              at any environment
    DEVOPSY_SERVER_<ENVIRONMENT>             at any instance
    DEVOPSY_SERVER_<PATTERN>                 pr-*: DEVOPSY_SERVER_PR
    DEVOPSY_SERVER
  Its instance is DEVOPSY_INSTANCE's, and which one named the server shows
  in devopsy --debug environments <target>.

`)
	if projectDir == "" {
		b.WriteString("Not in a devopsy project: no .devopsy/ in this directory or above.\n\n")
	} else {
		cmds := CustomCommands(projectDir)
		fmt.Fprintf(&b, "Project commands (%s):\n", filepath.Join(projectDir, "commands"))
		if len(cmds) == 0 {
			helpLine(&b, "", "none", "")
		}
		for _, c := range cmds {
			path := filepath.Join(projectDir, "commands", c)
			run, _ := ReadCommandRun(path)
			typed := c
			if run.RunsLocal() {
				// The prefix is an address: say it still runs on the
				// operator's machine.
				typed += " " + RunsLocallyNote
			}
			helpLine(&b, run.Scope().prefix(), typed, CommandDescription(path))
		}
		b.WriteString(`Any other word is docker compose's, with the project's files: devopsy up -d,
devopsy logs -f <service>; anything else is an error. Compose's own help, as
devopsy's: devopsy -- --help, devopsy <command> --help.

`)
	}
	b.WriteString(flagsHelp())
	b.WriteString("Details of each: devopsy [@<target>] <flag> --help\n")
	b.WriteString("More in the README: https://github.com/hanoii/devopsy-cli\n")
	return b.String()
}
