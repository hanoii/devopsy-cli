package remote

// ProjectSchema documents every key of a project's .devopsy/config.yaml,
// as a config that parses: `devopsy --debug schema` prints it, and a test
// reads it with readConfigFile so it never drifts from what devopsy accepts.
const ProjectSchema = `# .devopsy/config.yaml: a project's devopsy config. Committed; no secrets,
# no servers. .devopsy/config.local.yaml (not committed) is read over it:
# top-level keys replace, except that defaults, an environment and an
# instance merge over the project's of the same name, the way defaults
# merge into environments (~ removes, parent: ~ too). Unknown keys are
# errors.

# Required for anything remote: the project's name on every server (its
# directory under the server's release root, and the start of its compose
# and host names). Lowercase letters, digits and -.
project: shop

# Optional. true, or a map as here: the project has instances (installs of
# the project side by side on a server, like the sites of a multi-site
# codebase), and every target names one, by its address, DEVOPSY_INSTANCE
# or an alias. false, the default: targets name none. An instance needs no
# entry in the map: any name works, as with true, a map with no entries.
# An entry takes one key, env: the instance's variables, in every
# environment of that instance. They go over defaults' env and under the
# environment's own, key by key ("" sets an empty value, ~ removes the key
# from defaults).
instances:
  site1:
    env:
      SITE_ID: "1"

# Optional. The variables whose values are secret, wherever they are set
# (.env, shared/.env, the caller's environment): names, * for any
# characters. devopsy prints their values as *** in --env, --vars, --debug
# env and its own messages (--show shows them). Nothing else is masked.
secrets: [DB_PASSWORD, DATABASE_URL, "*_TOKEN"]

# Optional. Variables named like secrets (PASSWORD, TOKEN, KEY...) that are
# not: --release and --vars set ask before going on with a variable named
# like one that secrets: does not list, and fail without a terminal or
# with --yes. Same format.
public: [SORT_KEY]

# Optional. How many releases each environment keeps on a server (default:
# the server's keep, else 5), never more than the server's max_keep.
releases:
  keep: 5

# What every environment takes unless it sets its own: mode, release,
# rollback, destroy, reload, releases, snapshots, inherit and env (env and
# snapshots merge key by key). Never parent: a child is named as one where
# it is defined, since it gets its parent's data.
defaults:
  # build (default): uploads the project as git sees it and builds on the
  # server. image: uploads .devopsy/ only; images come from a registry.
  mode: build
  # What --release runs (required for it), in phases. Each step is a
  # devopsy command line. The remote ones share one SSH session, under the
  # release lock.
  release:
    # Before anything changes: local steps, then remote ones (on the
    # server, in the current release). A failure stops there.
    before:
      - local: image
      - remote: maintenance on
    # Then the upload. prepare: remote steps in the new release, before it
    # goes live (generate secrets...); then devopsy checks every variable
    # compose requires (${VAR:?}) is set. A failure leaves current alone.
    prepare: [secrets]
    # Once current: the release itself. A failure switches back and runs
    # the previous release's own run step (the rollback's, else this).
    run: deploy
    # Once live: remote steps, then local ones. A failure is reported.
    after:
      - remote: maintenance off
      - local: notify
  # What --rollback runs (required for it): the same phases, in the release
  # before current (no upload, imports kept), as that release's own config
  # says. A plain command is run alone.
  rollback: deploy
  # What --destroy runs first (optional): one devopsy command in the
  # current release, under the lock, while everything still runs (a last
  # dump). devopsy then takes the containers, volumes and built images
  # down, empties shared/mnt and removes the directory. A failure removes
  # nothing.
  destroy: backup
  # What --reload runs (optional): one devopsy command in the current
  # release, under the lock, once its variables and imports are read again
  # and devopsy has checked they need no other image (a build argument or
  # an image: name changed needs a release). Without one, devopsy's own
  # up -d --wait --no-build --pull never: what changed is recreated, with
  # the release's images. Never the run step on its own: it may do more
  # than apply variables (a schema update).
  reload: deploy
  # Per-environment settings, written into each release's devopsy-target.env.
  # "" sets an empty value; ~ (null) removes a default.
  env:
    PROXY_CERTRESOLVER: le-dns01-selfhosted
  # Snapshots of the environment's data, code and the images that ran on
  # them (devopsy @prod --snapshot, --snapshots). manual: on by default,
  # 3 kept, never more than the server's snapshots: max_keep. true and
  # false only turn a kind on or off; {keep: <n>} only counts; ~ goes back
  # to the default. mirror: true keeps a copy of the data beside the
  # snapshots, so a take is down only for what changed since its first
  # pass (files that rarely change); off by default, each take down
  # while its tars are written, and nothing kept but them. Where the
  # data clones by reflinks, takes clone it instead, whatever this says,
  # and a mirror goes. release: a
  # snapshot of the data each release replaces, taken right before its
  # switch, belonging to the release before (off by default; keep 1,
  # or all: every one whose release is kept; never with releases: keep:
  # 1).
  snapshots:
    manual: {keep: 3}
    release: {enabled: false, keep: 1}
    mirror: false

# The environments: prod, staging... Names are lowercase letters and
# digits, - between them. A name with * is a pattern (one or
# more name characters): "pr-*" matches pr-12; an exact name wins, then the
# pattern with the most literal characters; "*" allows any name.
environments:
  prod:
    env:
      PROXY_DOMAINS: example.org www.example.org
    # Variables its children get: read from prod's .env files on its
    # server (shared/.env, the instance's, the project's) and written as
    # the child's shared/inherit.env, below its own shared/.env, on a
    # child's first release, every --sync and --inherit. Each side's
    # release decides by its own config: prod passes on what its release
    # names here, a child takes what its release names here. Variable
    # names, never one a tool on the host reads itself (DOCKER_*,
    # COMPOSE_*, DEVOPSY_*, PATH and others: docs/syncs.md).
    inherit: [SYNC_DATABASE, SITE_BASIC_AUTH]
  staging:
    # A child of prod (an environment of this project, not a pattern): its
    # first release copies prod's data (shared/mnt) once current, before
    # its run step; devopsy @staging --sync copies it again. Resolved at
    # the child's instance, on the server its variables name
    # (DEVOPSY_SERVER_<INSTANCE>__PROD, DEVOPSY_SERVER_<INSTANCE>__,
    # DEVOPSY_SERVER_PROD, DEVOPSY_SERVER), never the child's. Per environment only (a pattern
    # too), never in defaults:, and never itself.
    parent: prod
  "pr-*":
    parent: prod
    releases:
      keep: 1
    snapshots:
      manual: false

# Targets: devopsy @[<server>:][<instance>/]<environment> ...
#   @vm1:prod  @vm1:shop-demo/prod  @prod
# What the target leaves out comes from variables, in the environment or
# .devopsy/.env, names upper case and - as _: the server from
# DEVOPSY_SERVER_<INSTANCE>__<ENVIRONMENT>, the instance's pattern's
# (pr-*: DEVOPSY_SERVER_<INSTANCE>__PR), DEVOPSY_SERVER_<INSTANCE>__ at any
# environment, DEVOPSY_SERVER_<ENVIRONMENT> at any instance, the pattern's
# (DEVOPSY_SERVER_PR), then DEVOPSY_SERVER; the instance from
# DEVOPSY_INSTANCE.
#
# On a server, an environment lives in <project>/[<instance>/]<environment>
# under the release root, named <project>[-<instance>]-<environment>.
# Variables there, nearest first: shared/.env, the instance's .env, the
# project's .env, then devopsy-target.env. devopsy --debug environments shows any
# target as resolved.
`

// UserSchema documents the user-level ~/.config/devopsy/config.yaml, as a
// config that parses.
const UserSchema = `# ~/.config/devopsy/config.yaml (or $DEVOPSY_HOME/config.yaml): this
# machine's devopsy config. Unknown keys are errors.

# The reports and lists (--status, --server-info, --releases, --snapshots)
# in boxes at a terminal, as with --borders; --no-borders draws one plain.
borders: true

# Shortcuts for targets, usable from any directory: devopsy @vm1-traefik ...
# to: a target, @[<server>:][<instance>/]<environment> without the @.
# source: the project's local checkout: its config gives the project, its
# environments and release steps, and releases only run from there.
# project: instead of source, the project's name, for commands only.
aliases:
  vm1-traefik:
    source: ~/src/devopsy-template-traefik
    to: devopsy@203.0.113.10:prod
  shop-demo:
    project: shop
    to: vm1:demo/prod

# On a server, its deploy user's: project users with no Docker socket, whose
# compose goes through devopsy's checks. Never from a project.
door:
  # The deploy user's directory for it, on a mount of its own with nosuid and nodev.
  space: /srv/devopsy-door
  # Asked about the labels that match label, a key or a namespace (a trailing
  # *): its stdin the rendered file, exit 0 allows.
  vets:
    - label: proxy.*
      command: /usr/local/bin/vet-labels
  # These labels need no vet, keys or namespaces: at a start any other label
  # that no vet matches is refused, but image metadata.
  labels: [com.example.*, vendor-key]
  users:
    devopsy-shop:
      project: shop
      # Default: its home, then the project.
      tree: /srv/shop
      # Shared networks it may join.
      joinable: [tunnel]
      # Roles it was given.
      roles: []
      # The shutdown priority it was given (devopsy.shutdown.priority):
      # the only one its labels may say. Default: none, its projects
      # stopping with those at 0 and never waited for.
      shutdown-priority: 100
      # How many lines an hour its project's activity file takes of what
      # the door does for it. Default: 200.
      activity-lines: 400

# Settings for releases landing on this machine: on a server, its own
# file. Never from a project.
releases:
  # Where releases live. Default: home.
  root: /srv
  # Releases each environment keeps unless its project says otherwise.
  keep: 5
  # No project keeps more than this.
  max_keep: 5

# Snapshots of the environments on this machine (devopsy @<target>
# --snapshot). Never from a project.
snapshots:
  # Where they go: <root>/<project>/[<instance>/]<environment>/. Default:
  # each environment's own snapshots/, beside its shared/. A network
  # volume keeps them off the data's disk.
  root: /mnt/backups
  # No environment keeps more manual snapshots than this. Default: 5.
  max_keep: 5
  # false: no environment keeps a mirror here, whatever it asks (a take
  # goes on without one, said). Unset or true: each environment decides.
  mirror: true

# This server's firewall, which devopsy @<server> --server-setup loads.
# Never from a project.
firewall:
  # Packets from containers on Docker's bridges to the cloud's metadata
  # services (169.254.0.0/16 and the like), DNS there aside: block drops
  # them; allow lets them through, the firewall removed by the next
  # --server-setup, and is refused where door: is set or the door's
  # firewall is loaded. Default: block.
  metadata: block

# This server's activity log, /var/lib/devopsy/activity.log, rotated by
# the system's logrotate as devopsy @<server> --server-setup sets it.
# The door reads these keys itself, at once, for the project users'
# files under /var/lib/devopsy/projects/. Never from a project.
activity:
  # The log is rotated past this size, at logrotate's daily run, and
  # monthly anyway. A project's file is rotated past it too, one older
  # file kept, so the server keeps about twice this size of a project's
  # lines. Bytes, or with K, M or G. Default: 10M.
  max_size: 10M
  # Rotated files older than this are removed, and a project's files
  # not written for as long. A duration (36h), rounded up to whole days,
  # or days (7d). Default: 366d.
  max_age: 366d
  # Each line is copied to syslog (/dev/log) as it is written to the log
  # or a project's file, and a deploy user's line the log does not take
  # is copied too; false stops the copy. Default: true.
  syslog: true

# The ages devopsy @<server> --gc goes by, each a duration (36h, 90m) or
# days (7d). Never from a project.
gc:
  # Exited one-off containers (compose run) older than this go. Default: 1d.
  containers: 1d
  # Build cache unused this long goes, on every builder. Default: 30d.
  build_cache: 30d
`
