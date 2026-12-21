# Config and targets

What a project says about itself in `.devopsy/config.yaml`, how an address
names an environment on a server, and where an environment's variables
come from.

## `.devopsy/config.yaml`

`devopsy --init` writes one. It asks for the project's name, and leaves
an existing file alone. `devopsy --debug schema` documents every key.

```yaml
project: shop                   # its name on servers: required
instances: true                 # optional: every target names an instance, with true or a map (Instances, below); default false: none does
releases: {keep: 5}             # optional: releases kept per environment (live ones)
secrets: [DB_PASSWORD, "*_TOKEN"]  # optional: variables whose values devopsy masks
public: [SORT_KEY]              # optional: secret-like names that are not secrets
defaults:                       # what every environment takes unless it sets its own (never parent:)
  mode: image                   # build (default) or image
  release: deploy               # what --release runs: required for it
  rollback: deploy              # what --rollback runs, as the restored release's config says: required there
  destroy: backup               # optional: what --destroy runs first, while everything is up
  reload: deploy                # optional: what --reload runs; default: up -d --wait --no-build --pull never
  env: {PROXY_CERTRESOLVER: le-dns01-selfhosted}  # per-environment variables, not secrets
  snapshots: {manual: {keep: 3}, release: false, mirror: false}  # optional: manual ones kept (on, 3), release snapshots (off), a mirror (off)
environments:
  prod:
    env:
      PROXY_DOMAINS: example.org www.example.org
    inherit: [DATA_DATABASE]   # variables its children get from its server
  staging: {}
  develop:
    parent: prod                # a child: its first release syncs prod's data
  "pr-*":                       # a pattern: @pr-12, @pr-feature
    releases: {keep: 1}
    snapshots: {manual: false}  # no --snapshot here
    parent: prod
```

Commit it: it holds no secret values and no servers. Unknown keys are
errors.

How the keys combine:

- Each environment takes `defaults:` and changes what it sets itself. In
  `env`, `""` sets an empty value and `~` removes a default; `inherit: ~`
  removes the list. `snapshots:` merges key by key: `true` and `false`
  only turn a kind on or off, `{keep: <n>}` only changes the count,
  `{enabled: true, keep: <n>}` does both, and `~` goes back to the
  default. A release warns when an environment's own `release: {keep:
  <n>}` sets a count for release snapshots left off (not beside its own
  `enabled: false`), and `devopsy --debug environments` shows each kind
  as it applies.
- An instance's `env`, under `instances:`, goes between `defaults:`' `env`
  and the environment's own (Instances, below).
- An environment's name, like a project's and an instance's, is lowercase
  letters and digits with single `-` between them: a compose name
  lowercases it, so two names differing only in case would be one set of
  containers, and in a server variable `-` is `_` and `__` parts an
  instance from its environment.
- An environment key with `*` is a pattern, matching one or more name
  characters (`"*"` matches any name). An exact name wins over a pattern,
  then the pattern with the most literal characters.
- `.devopsy/config.local.yaml`, never committed or uploaded, is read over
  `config.yaml` on one machine. Its `defaults:`, each of its
  environments and each instance under its `instances:` merge over the
  project's of the same name, the way `defaults:` merge into
  environments, so it changes a key and keeps the rest; `parent: ~` there
  removes a parent. `instances: true` there leaves the project's map as
  it is, and `instances: false` turns instances off on that machine.

## Targets

```
devopsy @[<server>:][<instance>/]<environment> ...

@vm1:prod                     on vm1: an SSH destination or ~/.ssh/config alias
@vm1:b/prod                   instance b of the project, on vm1
@devopsy@vm1:5369:prod        as devopsy, on port 5369
@2001:db8::1:prod             an IPv6 address
@'[2001:db8::1]:5369:prod'    an IPv6 address with a port, in brackets
@prod                         server and instance from variables
```

The server ends at the last `:`, since the instance and environment
have none. An IPv6 address with a port needs its brackets, and zsh needs
them quoted, as the commands devopsy suggests write them.

What the address leaves out comes from your environment or the project's
`.devopsy/.env`, the most specific first, names in upper case and `-` as
`_`:

```sh
DEVOPSY_SERVER_SHOP__PR_12=... # one instance's environment (shop/pr-12)
DEVOPSY_SERVER_SHOP__PR=...    # one instance's pattern: pr-* without the *
DEVOPSY_SERVER_SHOP__=...      # one instance, at any environment
DEVOPSY_SERVER_PR_12=...       # one environment's server, at any instance
DEVOPSY_SERVER_PR=...          # a pattern's, at any instance
DEVOPSY_SERVER=vm1             # any environment's
DEVOPSY_INSTANCE=b
```

The three with `__` are only for a project with instances, `__` parting
the instance from the environment. No server from any of them is an error,
and `devopsy --debug environments <target>` shows which one named it. A server in a variable takes
the same forms, a port included (`DEVOPSY_SERVER=devopsy@vm1:5369`).

## Instances

Instances are opt in. In a project whose `instances:` is `true` or a map,
every target names one, by the address, `DEVOPSY_INSTANCE` or an alias's
`to:`. Any other project refuses them, so a project's environments on a
server all have instances, or none do.

The project does not list its instances: any name works (lowercase,
digits, `-`), with `true` and with a map alike. The first release of an
instance the server lacks asks before creating it (`--release --yes` in
CI).

A map gives an instance variables of its own, in every environment of
that instance:

```yaml
instances:
  b:
    env:
      SITE_ID: "2"
      DB_BUFFER: 192M
```

- A key is an instance's name, never a pattern, and its entry takes
  `env:` alone. An instance the map leaves out takes nothing from it, and
  `true` is a map with no entries.
- An environment takes `defaults:`' `env`, then its instance's, then its
  own, each changing the keys it sets: `@b/prod` gets `DB_BUFFER` from
  `environments: prod` when prod sets it, else from `instances: b`, else
  from `defaults:`.
- `""` sets an empty value. `~` in an instance's `env` removes the key
  `defaults:` set, and in an environment's `env` the key `defaults:` or
  the instance set.
- `devopsy --debug environments <target>` shows each variable with
  where it is set.

## Where an environment lives

On the server an environment lives in
`<project>/[<instance>/]<environment>` under the server's release root
(Release settings, below). Its compose project, containers and volumes are
named `<project>[-<instance>]-<environment>`. That name is its
`COMPOSE_PROJECT_NAME`, which the templates build their URLs from.

## Parents

A child environment names its parent with `parent:`, a concrete
environment of the project other than itself. It is set on an
environment or a pattern, and not under `defaults:`. A child gets its
parent's data, including secrets and personal data, so the config
shows this where the child is defined.

The parent resolves like a target of its own, one level only: at the
child's instance, on the server its own variables name
(`DEVOPSY_SERVER_<INSTANCE>__<PARENT>`, `DEVOPSY_SERVER_<INSTANCE>__`,
`DEVOPSY_SERVER_<PARENT>`, `DEVOPSY_SERVER`), not the child's server.
A guess could copy the wrong data, so a sync without one fails and says
which variable to set. `@vm2:develop` with `DEVOPSY_SERVER_PROD=vm1` syncs
from `vm1:prod`. Set on the command line, the variable names it for one
command: `DEVOPSY_SERVER_PROD=vm1 devopsy @vm2:develop --sync`. A sync
copies from the parent alone.

Parents can chain (`pr-*` from `staging` from `prod`), but cannot form a
cycle. Two environments that were each other's parent could never be
released, since a child's first release syncs from a released parent.
`devopsy --debug environments` shows each parent resolved. What a sync
copies is in [Parent environments and syncs](syncs.md).

## Variables on a server

An environment's variables on a server come from these files, the nearest
first:

1. the environment's `shared/.env`;
2. a child's `shared/inherit.env`, what its parent's `inherit:` gave it,
   the keys its own release's config names there alone;
3. the instance's `.env` (`<project>/<instance>/.env`);
4. the project's `.env` (`<project>/.env`);
5. the release's `devopsy-target.env`, written from the config, with
   `COMPOSE_PROJECT_NAME`, `DEVOPSY_PROJECT`, `DEVOPSY_INSTANCE`,
   `DEVOPSY_ENVIRONMENT`, `DEVOPSY_TARGET` and `DEVOPSY_RELEASE_COMMIT`
   (and a child's `DEVOPSY_PARENT` and `DEVOPSY_PARENT_TARGET`). A
   comment above each of the config's variables names the key that set
   it (`# From instances: b in config.yaml`).

A rollback brings back its release's `devopsy-target.env`.

The first four files win over the config, so a variable the config sets
has no effect where one of them sets it to another value. devopsy warns
of each such variable at every release, rollback, full restore and
reload, and goes on. The warning names the key that set the variable in
the config and the files that override it, and says how to remove each
file's value, in case it is not wanted. An unset in the instance's or
the project's `.env` reaches every environment of that instance or
project on the server.

Over all of them, the server's devopsy sets the uids an environment's
containers run as, so its compose files can read them (`user:
"${DEVOPSY_UID:?}:${DEVOPSY_UID:?}"`):

- `DEVOPSY_UID`, the environment's own: no other environment's
  containers, on that server, run as it;
- `DEVOPSY_PROJECT_UID`, its project's (or its instance's), the same for
  every environment of it, for an image that builds a uid in.

Both come from the server's claims (`<release root>/.devopsy-uids/`), one
per environment and project, made the first time devopsy loads the
environment there, and stay the same for as long as it exists. Neither
can be set by hand: `--vars set` and a config's `env:` refuse them.

```sh
devopsy @vm1:prod --vars                       # KEY=value, secrets as *** (--show: all)
devopsy @vm1:prod --vars set DB_PASSWORD       # an environment variable, else .devopsy/.env, a prompt or stdin
devopsy @vm1:prod --vars set --show LOG_LEVEL  # a visible prompt
devopsy @vm1:prod --vars get DB_PASSWORD       # whatever defines it, saying where
devopsy @vm1:prod --vars unset API_KEY
devopsy @vm1:b/prod --vars-instance set SITE_ID   # the instance's .env
devopsy @vm1 --vars-project set SHARED_KEY        # the project's .env on vm1
```

`--vars set` says where each value came from (an environment variable,
`.devopsy/.env` or stdin), which values are empty, a prompt's included,
and where an environment variable won over another value in
`.devopsy/.env`.

`--vars` lists the environment's own file. `--vars get` prints on stdout
the value the environment gets, wherever it is defined (inherited, the
instance's or the project's, from `devopsy-target.env`, imported or
computed, as `--env` shows it), and says where it comes from. For a value
from the config, it also names the key that set it
(`environments: prod in config.yaml`).

An edit changes only its flag's file, and devopsy says how the other
files affect it:

- When a set overrides a value from another file (the environment's own
  over an inherited value, the instance's over the project's), devopsy
  says so and gives the `unset` that brings the other value back.
- When a nearer file hides a set (the project's, under an environment's
  own value and its inherited one), devopsy names the files that hide it,
  for each environment it reaches. When an inherited value hides it, the
  warning gives the `--vars set` that gives the environment its own value,
  and how to drop the inherited one: remove it from the parent's
  `inherit:`, release the parent, then run `--inherit`.
- An `unset` says where the key's value now comes from, if it still has
  one.

Each edit writes a line in the server's activity log
([Activity](activity.md)), naming the keys it changed and those it left
as they were, never a value; a server whose devopsy is too old to write
it refuses the edit before anything changes, its fix `--upgrade`.

Each server has its own instance and project `.env`, so two servers of one
project have separate files. `--vars-instance` and `--vars-project` edit
them through any environment on that server, or through the server alone
for the project's.

## Applying changes

Values travel over SSH's stdin, never as arguments. Running containers see
a change only once they are recreated. `--vars set` and `--vars unset`
always make the change, and say what applies it in the environment, or in
each environment with a release under the instance or the project:

- `--reload` ([Reloads](releases.md#reloads));
- a release, when the variables now give a service another image than
  the release fetched;
- nothing yet, while a variable compose requires is unset, or while data
  a sync, an import or a restore did not complete is not settled.

A change that leaves the file as it was (a value it already had, a key
that was not there) says so, and that nothing needs to apply it.

When a variable compose requires is missing after the change, the warning
says why, from what the change did and what the project's env capability
says it needs ([`# needs:` lines](capabilities.md#env)): a key you unset,
or one the capability computes a value from. Its fix sets those keys,
never the computed value itself, and compose's own message for the
variable follows:

```
devopsy: warning: ADMIN_AUTH removed from @vm1:prod, so its next reload or release will fail
devopsy: | compose needs ADMIN_AUTH_USERS, which the project's env capability computes from ADMIN_AUTH, not set
devopsy: | compose says: required variable ADMIN_AUTH_USERS is missing a value: set ADMIN_AUTH
devopsy: | to fix it:
devopsy: | set ADMIN_AUTH again:
devopsy: | $ devopsy @vm1:prod --vars set ADMIN_AUTH
```

A variable a file sets empty is named with that file: when a nearer file's
line wins over the one you edited, the fix is to remove that line.

An environment whose lock something holds (a release, a reload, a sync)
is not waited for: the instance's or the project's change names it as not
checked, and its next reload checks it.

## Release settings

Release settings belong to the server, in its deploy user's
`~/.config/devopsy/config.yaml`, so every operator, a laptop or CI, agrees:

```yaml
releases:
  root: /srv     # where releases live, never /; default: the deploy user's home
  keep: 2        # default for its projects (5)
  max_keep: 5    # no project keeps more (5)
snapshots:
  root: /mnt/backups   # where snapshots (and mirrors) go; default: each environment's snapshots/
  max_keep: 5          # no environment keeps more manual snapshots (5)
  mirror: false        # no environment keeps a mirror here, whatever it asks (default: each decides)
firewall:
  metadata: block      # containers kept off the cloud's metadata services (block, the default), or not (allow)
gc:
  containers: 1d       # exited one-off containers older than this go (1d)
  build_cache: 30d     # build cache unused this long goes, on every builder (30d)
activity:
  max_size: 10M        # the activity log and a project's file are rotated past this size, the log monthly too (10M)
  max_age: 366d        # rotated files older than this are removed, and a project's files not written for as long (366d)
  syslog: true         # each line is also copied to syslog through /dev/log; false stops the copy (true)
```

`activity:` is the rotation of the server's activity log
([Activity](activity.md)), written by its next `--server-setup` (or by
`--upgrade`, which applies the setup once per devopsy version) into
`/etc/logrotate.d/devopsy`: `max_size` in bytes or with
`K`, `M` or `G`, `max_age` a duration or a number of days, rounded up to
whole days, logrotate's unit. The door reads both for the projects'
files ([Behind the door](activity.md#behind-the-door)), where a change
applies at once, with no `--server-setup`: a project's file past
`max_size` is rotated and one older file kept, so the server keeps about
twice `max_size` of a project's lines; a project's files not written
for `max_age` are removed. A change to `syslog`, the lines' copy to
syslog, applies from the next line written, the door's included, with
no `--server-setup` ([The syslog copy](activity.md#the-syslog-copy)).

`gc:` is the ages `devopsy @<server> --gc` goes by: `containers` for
the exited containers of `compose run` and the like, `build_cache` for
the build cache of the server's Docker and of each project user's
builder. Each is a duration (`36h`, `90m`) or a number of days (`7d`).

`firewall: metadata:` is the server's, applied by its next
`--server-setup` ([Servers](servers.md#--server-setup)): `block` keeps
containers on Docker's bridges (`docker0`, `br-*`) off the cloud's
metadata services, never one on the host's network, on macvlan or
ipvlan, or on a bridge named otherwise; `allow` lets them reach them,
and is refused where `door:` is set or the door's firewall is loaded,
since project users' containers never do.

The release root must be a directory of the deploy user's: a release
refuses one that is missing, or root's and empty, as `/srv` is on a new
server, until `devopsy @<server> --server-setup` makes it or gives it to
the deploy user, and one root owns that holds files, one another user
owns or one that is no directory until `root:` names another
([Servers](servers.md#--server-setup)).

To move a server's release root:

1. with no release running, stop each environment, the project users'
   too (`devopsy down` in its `current`);
2. as root, move the projects' directories and `.devopsy-uids`, which
   holds the uids containers run as, under the new root, a directory of
   the deploy user's, keeping their owners (`mv`; a copy across
   filesystems makes reflinked snapshots full size);
3. for each project user whose entry has a `tree:`, change it there
   (`~/.config/devopsy/door/users/<user>.yaml`, the deploy user's) and
   `releases: root` in the project user's own
   `~/.config/devopsy/config.yaml`;
4. change `root:`;
5. run `--server-setup` again, which makes Docker wait at boot for the
   new root's mounts instead of the old one's;
6. start each environment again (its `deploy`, or a release).

Containers keep the paths their bind mounts had, so they must be created
again; everything inside the directories is linked relatively.

Changing a server's `snapshots: root` leaves the snapshots taken before
where they are, unseen by `--snapshots`, pruning and `--destroy`. Move
each environment's snapshot directory under the new root first; their
images' bookmarks go with them.

## Aliases

Your `~/.config/devopsy/config.yaml` (or `$DEVOPSY_HOME/config.yaml`) can
name targets you use from anywhere:

```yaml
aliases:
  vm1-traefik: {source: ~/src/devopsy-template-traefik, to: "vm1:prod"}
  shop-demo:   {source: ~/src/shop, to: "vm1:demo/prod"}
```

`source:` is the project's checkout: the alias uses its config, and
releases only from that directory. Without `source:`, `project:` names
the project, and the alias works for commands only.

Inside a project, an environment of the same name wins over an alias. An
alias does not read a project's `.env`, and its instance comes from its
`to:`, not from `DEVOPSY_INSTANCE`. With `project:`, a `to:` that names an
instance marks the project as having instances.

## Boxes by default

`borders: true` in your `~/.config/devopsy/config.yaml` draws
`--status`, `--server-info`, `--releases` and `--snapshots` in boxes at a
terminal, as `--borders` does:

```yaml
borders: true
```

`--no-borders` draws one without them, and `--json` prints JSON as
always. In a pipe or a file the plain lines stay, whatever the setting
says; `--borders` still draws boxes there.
