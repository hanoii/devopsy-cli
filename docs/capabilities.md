# Capabilities

A capability is an interface devopsy defines and a project implements, as
executables in `.devopsy/capabilities/<name>/<action>`. Only devopsy runs
them, in the project's directory and with its environment. `devopsy
--debug capabilities` lists them with their contracts.

## status

`show` prints the project's own facts under `devopsy --status`, after the
containers: its URL, a maintenance mode, a version. It runs with the
project's environment loaded, with or without a target: `devopsy @prod
--status` runs it in the current release there, after the release's
record, the parent, the last sync and the server's disks.

Each line is one fact, its fields separated by tabs:

```
<level>	<key>	<value>[	<fix>]
```

The level is `info`, `highlight` or `warning`. A highlight is shown in
bold, for the one or two facts people look for (the site's URL, its
login). A warning is shown in color and makes `--status` exit 3
([exit codes](local.md#exit-codes)), as anything else that needs
attention does. The fix, when there is one, is
a command to copy, shown under the fact after `$ `: a warning's under
`to fix it:`, any other line's as a hint, a command worth knowing. With
a target, a command that starts with `devopsy ` and names no address
gets the target's, as typed (`devopsy gc` shows as `devopsy @prod gc`),
since it is copied on the operator's machine. One that takes no address
(`devopsy --version`) stays as written.
Lines in a row with the same key are one fact of several lines (several
URLs, a message on more than one line), at the highest of their levels,
each command once. devopsy aligns the keys with its own,
and `--status --json` prints each fact as fields (`level`, `key`,
`lines`, `remedies`, each with its `text`, `commands`, and `hint` when
it is one). Empty lines are skipped; any other line is shown as a
warning that names it.

`DEVOPSY_STATUS_RUNNING` holds the services running, separated by
spaces, so `show` can skip what needs a stopped one.

```sh
#!/bin/sh
printf 'info\turl\t%s\n' "$SITE_URL"
case " $DEVOPSY_STATUS_RUNNING " in
  *" app "*) printf 'info\tversion\t%s\n' "$(devopsy exec -T app cat VERSION)" ;;
esac
if [ -f "$DEVOPSY_PROJECT_DIR/mnt/maintenance/on" ]; then
  printf 'warning\tmaintenance\ton\tdevopsy maintenance off\n'
fi
```

The drupal11 and registry templates have fuller ones.

## env

`compute` prints `.env` lines. It runs before every devopsy command in the
project except help and completion, with or without a target. devopsy sets
the variables it prints that are not set yet, at the lowest precedence,
and `--env` shows them.

It is for values a project derives from others. The site templates, for
example, derive their hosts and Traefik rule from `COMPOSE_PROJECT_NAME`,
the imported `PROXY_BASE_DOMAIN` and their own `PROXY_DOMAINS`. It runs
every time, so keep it fast; a devopsy it calls skips it. A failure stops
the command.

Where it computes nothing for a variable, it can say what that variable
needs, on a comment line of its own:

```sh
if [ -n "${SITE_BASIC_AUTH:-}" ]; then
  echo "SITE_BASIC_AUTH_USERS='...'"
else
  echo "# needs: SITE_BASIC_AUTH_USERS SITE_BASIC_AUTH"
fi
```

The first name is the variable it did not compute, the rest the variables
that would make it, all of them needed; several lines for one variable add
up. When compose requires that variable and it is missing, devopsy names
what it needs and offers to set those, never the variable itself, which
would bypass the capability. A `.env` parser takes the line for a comment,
so it never becomes a variable. A line devopsy cannot read is ignored,
said by its line number at `-v`.

## shell

`open [<service>] [<exec options>...] [-- <command>...]` replaces devopsy's own
`--shell`, with or without a target.

## data

The data capability carries the data of services copied as
`devopsy.data.copy=custom`, in syncs, `--export` and `--import`. It also
has hooks into syncs ([Parent environments and syncs](syncs.md)).

Which operation runs which action:

| operation | actions |
| --- | --- |
| `--export` | `export` |
| `--import` | `import` |
| `--import --resolved` | none |
| a sync | `prepare`, `export`, `import`, `finish` |

`prepare` and `finish` run only when their file exists, in addition to
devopsy's own handling of the labels. `export` and `import` are required
on any side where a service is `custom`, and devopsy checks for them
before anything stops. Hooks run in the foreground. Anything a hook
leaves running in the background, in its process group, gets `SIGTERM`
when the hook returns, and `SIGKILL` if it still runs 10 seconds later.
A hook cut short (Ctrl-C, a session gone) gets `SIGTERM` the same way,
and what is left of its process group `SIGKILL` 10 seconds after.

### `prepare parent|child`

Runs on each side, in its current release, before anything is stopped
there. The child's runs under the child's release lock, before the
parent's side starts. The parent's runs under a shared hold of the
parent's release lock, and only when there is something to copy. If
either fails, the sync is aborted and `finish abort` runs.

### `export <service>`

Writes a `custom` service's data to stdout, with stdin empty. It runs:

- in a sync, on the parent's server, once for each `custom` service in
  `depends_on` order, while what the sync stops there is stopped. Where
  the data clones by reflinks and none of the stopped services is
  `custom` or `always`, it runs after the services have started again
  from the clone, and `DEVOPSY_DATA_STOP` is then empty.
- in `devopsy --export`.

In a sync, devopsy spools what the exports write. It imports nothing
until every export has exited 0, and it starts the parent's services
again before it imports. A service listed in `DEVOPSY_DATA_STOP` is
stopped ([Variables](#variables)).

### `import <service>`

Reads that data from stdin, complete: on the child's server in a sync,
and in `devopsy --import`. Unless the service is in `DEVOPSY_DATA_STOP`,
it is up when the import runs: devopsy first brings it up alone.

A hook that runs `devopsy --import` itself in a sync imports as part of
that sync, whatever mark the child has: the import writes no mark of its
own, starts again only what it stopped itself, and leaves what the sync
stopped down; the sync's end decides whether the child's data is
complete. Any other import into an environment whose data is from a sync
that did not complete is refused.

### `finish parent|child go|abort|partial`

Runs on each side once the sync has ended.

The parent's gets `go` or `abort`, like the child's, depending on what the
copy did. It gets `go` once the copy completed, even when one of the
parent's services did not come back, which fails the command with a
message. A sync never writes the parent's data, and the parent's stopped
services are started again.

The child's says what the copy did to the child's data:

- `go`: the copy is complete;
- `abort`: nothing of the parent's was written, and the data was complete
  before;
- `partial`: the data was written in part, or nothing was written onto
  data that an earlier sync, an import or a restore had left incomplete
  ([When a sync fails](syncs.md#when-a-sync-fails)).

By `go` and `abort`, devopsy has already started its stopped services
and waited for them to be healthy. After `partial` they stay down, and
the hook must not start them.

On the child, `finish child go` is where a copy of production is
sanitized: emails and passwords scrubbed, a login set for a child that
had none (devopsy-template-drupal11 does both). The release's `run` step
runs after it.

- If `finish child go` fails, the sync fails, and nothing runs on the
  child's data until a sync completes. The hook decides what stays up
  (drupal11's stops the app).
- devopsy starts again only what a sync stopped. Whatever the hook stopped
  is still down when the next sync's `finish child go` runs, so the hook
  starts what it needs.
- On a child's first release nothing exists yet, so devopsy first creates
  the services with data and the child side's stop set (`up -d --wait`),
  as the run step's `up` would a moment later. The hook finds them
  running on a first release too.
- `finish child partial` also runs outside a sync, when a child's side was
  killed before it could decide. It runs in the next operation that takes
  the lock, a sync, a release or a rollback (the last two then refuse).

### Variables

Every action gets its side's services, space separated, grouped by how a
copy carries them:

- `DEVOPSY_DATA_VOLUMES`;
- `DEVOPSY_DATA_CUSTOM`, in `depends_on` order;
- `DEVOPSY_DATA_STOP`: what the operation stops on that side by the
  labels. They are up again by `finish ... go|abort`, and at `finish
  child partial` they are what stays down. A stopped `custom` service is
  in both `DEVOPSY_DATA_CUSTOM` and `DEVOPSY_DATA_STOP`. A script
  reaches a stopped service with `devopsy run --rm --no-deps -T
  <service> ...` instead of `exec`, and a script whose service must be
  running should refuse.

In a sync, the actions also get `DEVOPSY_SYNC_FROM_TARGET` and
`DEVOPSY_SYNC_TO_TARGET`, the parent's and the child's addresses. The
other `DEVOPSY_SYNC_*` variables a push sets are for devopsy's own use.

### A database copied as `custom`

```sh
# capabilities/data/export: $1 is the service
exec devopsy exec -T "$1" sh -c 'mariadb-dump --single-transaction ...' </dev/null
# capabilities/data/import: the dump on stdin, complete
exec devopsy exec -T "$1" sh -c 'mariadb ...'
```

Each side's database credentials stay its own: the dump runs with the
parent's, the import with the child's. devopsy checks that the export
exited 0, so the scripts need not.
